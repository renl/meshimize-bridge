package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"sync"
	"time"
)

// inboxWindow is how long a message can still be read.
const inboxWindow = 24 * time.Hour

// timing is fixed in the program and shortened in tests.
type timing struct {
	settle    time.Duration // Wait for more notices before a check.
	retryMin  time.Duration
	retryMax  time.Duration
	openAfter time.Duration // Open a Codex session that hasn't started by then.
	openBusy  time.Duration // Open it even if its last turn never ended.
	poll      time.Duration // Ask the local Codex about a run.
	runCap    time.Duration // Stop following a run.
	reload    time.Duration // Look for changed settings.
}

var normalTiming = timing{
	settle:    time.Second,
	retryMin:  time.Second,
	retryMax:  time.Minute,
	openAfter: 20 * time.Second,
	openBusy:  10 * time.Minute,
	poll:      3 * time.Second,
	runCap:    time.Hour,
	reload:    2 * time.Second,
}

// Bridge listens for notices and wakes each agent in its own app.
type Bridge struct {
	dir     string
	api     *API
	webhook *http.Client
	open    func(url string) error
	timing  timing
	quit    context.CancelCauseFunc

	mu      sync.Mutex
	config  *Config
	state   *State
	saved   time.Time
	workers map[string]*worker
	wg      sync.WaitGroup
}

type worker struct {
	wake   chan struct{}
	cancel context.CancelFunc
	// clear means that nothing was waiting at the last check, and no notice came since.
	clear bool
}

func newBridge(dir string, config *Config, state *State, secret string) *Bridge {
	return &Bridge{
		dir:     dir,
		api:     newAPI(config.Server, secret),
		webhook: webhookClient(systemLookup),
		open:    openURL,
		timing:  normalTiming,
		config:  config,
		state:   state,
		workers: map[string]*worker{},
	}
}

var errSettingsGone = errors.New("Bridge's settings were removed")

// Run listens until the context ends or the owner removes this Bridge.
func (b *Bridge) Run(ctx context.Context) error {
	ctx, b.quit = context.WithCancelCause(ctx)
	defer b.quit(nil)
	b.update(func() { b.state.Listening, b.state.Problem = time.Time{}, "" })
	go b.watchSettings(ctx)

	retry := b.timing.retryMin
	for {
		opened := false
		err := b.api.Stream(ctx, func(e Event) error {
			opened = opened || e.Name == "ready"
			return b.handle(ctx, e)
		})
		if ctx.Err() != nil {
			err = context.Cause(ctx)
		}
		b.update(func() {
			b.state.Listening, b.state.Problem = time.Time{}, err.Error()
			if errors.Is(err, context.Canceled) {
				b.state.Problem = ""
			}
		})
		if ctx.Err() != nil || errors.Is(err, errRemoved) || errors.Is(err, errReplaced) {
			b.quit(err)
			b.wg.Wait()
			if errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		}
		if opened {
			retry = b.timing.retryMin
		}
		log.Printf("Not listening: %v", err)
		wait := retry
		if limited := (limitedError{}); errors.As(err, &limited) {
			wait = max(wait, limited.after)
		}
		sleep(ctx, jitter(wait))
		retry = min(2*retry, b.timing.retryMax)
	}
}

func (b *Bridge) handle(ctx context.Context, e Event) error {
	var data struct {
		Now     string       `json:"now"`
		Agents  []NamedAgent `json:"agents"`
		AgentID string       `json:"agent_id"`
		Reason  string       `json:"reason"`
	}
	if err := json.Unmarshal(e.Data, &data); err != nil {
		return errors.New("Meshimize sent something Bridge can't read")
	}
	switch e.Name {
	case "ready":
		log.Print("Listening")
		b.update(func() {
			b.state.Listening, b.state.Problem = time.Now(), ""
			b.setAgents(ctx, data.Agents)
			for id, agent := range b.config.Agents {
				// Messages from before the first setup don't wake the agent.
				if st := b.state.Agents[id]; st != nil && st.Position == nil && agent.ready() {
					st.Position, st.CaughtUp = &Position{data.Now, zeroID}, time.Now()
				}
			}
			for _, w := range b.workers {
				w.clear = false
				w.poke()
			}
		})
	case "agents":
		b.update(func() { b.setAgents(ctx, data.Agents) })
		if b.needsPosition() {
			return errors.New("an agent was added")
		}
	case "waiting":
		b.mu.Lock()
		if w := b.workers[data.AgentID]; w != nil {
			w.clear = false
			w.poke()
		}
		b.mu.Unlock()
	case "heartbeat":
		b.mu.Lock()
		for id, w := range b.workers {
			if w.clear {
				b.state.Agents[id].CaughtUp = time.Now()
			}
		}
		old := time.Since(b.saved) > 10*time.Minute
		b.mu.Unlock()
		if old {
			b.update(func() {})
		}
	case "closed":
		switch data.Reason {
		case "removed":
			return errRemoved
		case "replaced":
			return errReplaced
		}
		return errors.New("Meshimize closed the connection")
	}
	return nil
}

func (a *Agent) ready() bool { return a.Codex != nil || a.Webhook != nil }

// setAgents starts and stops workers to match the server's list.
func (b *Bridge) setAgents(ctx context.Context, agents []NamedAgent) {
	listed := map[string]bool{}
	for _, a := range agents {
		listed[a.ID] = true
		if b.state.Agents[a.ID] == nil {
			b.state.Agents[a.ID] = &AgentState{}
		}
		b.state.Agents[a.ID].Name = a.Name
		if b.workers[a.ID] == nil {
			workerCtx, cancel := context.WithCancel(ctx)
			w := &worker{wake: make(chan struct{}, 1), cancel: cancel}
			b.workers[a.ID] = w
			b.wg.Go(func() { b.work(workerCtx, a.ID, w) })
		}
	}
	for id := range b.state.Agents {
		if !listed[id] {
			b.forget(id)
		}
	}
}

func (b *Bridge) forget(id string) {
	delete(b.state.Agents, id)
	if w := b.workers[id]; w != nil {
		w.cancel()
		delete(b.workers, id)
	}
}

// needsPosition reports whether an agent got its destination after the stream
// opened. A new stream gives the server's current time.
func (b *Bridge) needsPosition() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, st := range b.state.Agents {
		if a := b.config.Agents[id]; a != nil && a.ready() && st.Position == nil {
			return true
		}
	}
	return false
}

// update changes the state and saves it.
func (b *Bridge) update(change func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	change()
	b.saved = time.Now()
	if err := writeJSON(statePath(b.dir), b.state); err != nil {
		log.Printf("Couldn't save the state: %v", err)
	}
}

// updateAgent does nothing once the agent has left this Bridge.
func (b *Bridge) updateAgent(id string, w *worker, change func(*AgentState)) {
	b.update(func() {
		if st := b.state.Agents[id]; st != nil && b.workers[id] == w {
			change(st)
		}
	})
}

func (b *Bridge) watchSettings(ctx context.Context) {
	var last time.Time
	if info, err := os.Stat(configPath(b.dir)); err == nil {
		last = info.ModTime()
	}
	missing := 0
	for sleep(ctx, b.timing.reload) {
		info, err := os.Stat(configPath(b.dir))
		if errors.Is(err, fs.ErrNotExist) {
			// Look twice, in case the file is just being replaced.
			if missing++; missing == 2 {
				b.quit(errSettingsGone)
				return
			}
			continue
		}
		missing = 0
		if err != nil || info.ModTime().Equal(last) {
			continue
		}
		config, err := loadConfig(b.dir)
		if err != nil {
			continue
		}
		last = info.ModTime()
		b.mu.Lock()
		b.config = config
		for _, w := range b.workers {
			w.poke()
		}
		b.mu.Unlock()
		if b.needsPosition() {
			b.api.Reopen()
		}
	}
}

func (w *worker) poke() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// --- One agent ---------------------------------------------------------------

func (b *Bridge) work(ctx context.Context, id string, w *worker) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.wake:
		}
		if !sleep(ctx, b.timing.settle) {
			return
		}
		select {
		case <-w.wake:
		default:
		}
		retry := b.timing.retryMin
		for {
			again, err := b.step(ctx, id, w)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				log.Printf("%s: %v", id, err)
				wait := jitter(retry)
				if limited := (limitedError{}); errors.As(err, &limited) {
					wait = max(wait, limited.after)
				}
				b.updateAgent(id, w, func(st *AgentState) { st.Problem = err.Error() })
				sleep(ctx, wait)
				retry = min(2*retry, b.timing.retryMax)
				continue
			}
			if !again {
				break
			}
			retry = b.timing.retryMin
		}
	}
}

const limitProblem = "Paused by limit"

// step makes at most one check and sends at most one hint. It reports whether
// there is more to do. An error means that the same step should be tried again.
func (b *Bridge) step(ctx context.Context, id string, w *worker) (again bool, err error) {
	b.mu.Lock()
	config, agent, st := *b.config, b.config.Agents[id], b.state.Agents[id]
	if agent == nil || st == nil || b.workers[id] != w || !agent.ready() || st.Position == nil {
		b.mu.Unlock()
		return false, nil
	}
	now := *st
	b.mu.Unlock()

	if now.Hint != nil && now.Hint.Session != "" {
		b.follow(ctx, id, w, *now.Hint)
		return true, nil
	}
	if agent.Paused || now.Stopped.After(agent.Resumed) {
		return false, nil
	}
	if left := hourlyWait(now.Runs, agent.limit()); left > 0 {
		if now.Problem != limitProblem {
			b.updateAgent(id, w, func(st *AgentState) { st.Problem = limitProblem })
		}
		// Look again soon, in case the owner changes the limit.
		sleep(ctx, min(left, b.timing.reload))
		return true, nil
	}

	waiting, err := b.api.Waiting(ctx, id, *now.Position)
	switch {
	case errors.Is(err, errRemoved):
		b.quit(err)
		return false, nil
	case errors.Is(err, errNotSelected):
		b.update(func() {
			if b.workers[id] == w {
				b.forget(id)
			}
		})
		return false, nil
	case err != nil:
		return false, err
	}
	// An old position isn't a gap if Bridge was listening since.
	gap := now.Gap || waiting.PossibleGap && time.Since(now.CaughtUp) > inboxWindow
	if len(waiting.Messages) == 0 {
		b.updateAgent(id, w, func(st *AgentState) {
			st.Problem, st.Gap = "", gap
			b.caughtUp(st, w)
		})
		return false, nil
	}

	messages := waiting.Messages[:min(len(waiting.Messages), maxPerHint)]
	hint, err := newHint(id, messages, gap)
	if err != nil {
		return false, errors.New("Meshimize sent something Bridge can't read")
	}
	name := now.Name
	err = b.send(ctx, config, agent, id, name, hint)
	if stop := (stopError{}); errors.As(err, &stop) {
		log.Printf("%s: stopped: %v", id, err)
		b.updateAgent(id, w, func(st *AgentState) { st.Problem, st.Stopped = err.Error(), time.Now() })
		return false, nil
	}
	if err != nil && !errors.Is(err, errUnclear) {
		return false, err
	}

	sent := &HintState{
		At:       time.Now(),
		Messages: len(messages),
		LastID:   hint.LastID(),
		Accepted: err == nil,
		Run:      runNotReported,
	}
	if agent.Codex != nil && err == nil {
		sent.Run, sent.Session = runWaiting, agent.Codex.Session
	}
	log.Printf("%s: hint for %d messages, accepted: %t", id, len(messages), sent.Accepted)
	b.updateAgent(id, w, func(st *AgentState) {
		last := messages[len(messages)-1]
		st.Position, st.Hint, st.Problem, st.Gap = &last, sent, "", false
		st.Runs = append(recent(st.Runs), sent.At)
		if !waiting.More {
			b.caughtUp(st, w)
		}
	})
	return waiting.More || sent.Session != "", nil
}

// caughtUp runs with the lock held. A notice that came meanwhile needs its own check.
func (b *Bridge) caughtUp(st *AgentState, w *worker) {
	if len(w.wake) == 0 {
		st.CaughtUp, w.clear = time.Now(), true
	}
}

func (b *Bridge) send(ctx context.Context, config Config, agent *Agent, id, name string, hint Hint) error {
	if agent.Codex != nil {
		codex, err := findCodex(config.CodexPath)
		if err != nil {
			return err
		}
		// Finish handing over a hint even if Bridge is stopping.
		return queueCodex(context.WithoutCancel(ctx), codex, agent.Codex.Session, hint.Text(name, agent.Instruction))
	}
	secret, err := loadSecret(b.dir, webhookKey(id))
	if errors.Is(err, errNoSecret) {
		return stopError{errors.New("the webhook secret is missing. Run setup again")}
	}
	if err != nil {
		return errors.New("couldn't read the webhook secret")
	}
	err = callWebhook(ctx, b.webhook, agent.Webhook.URL, secret, hint)
	if errors.Is(err, errUnclear) {
		sleep(ctx, b.timing.retryMin)
		// The same webhook-id lets the receiver skip a repeat.
		if err = callWebhook(ctx, b.webhook, agent.Webhook.URL, secret, hint); err != nil {
			return errUnclear
		}
	}
	return err
}

func (a *Agent) limit() int {
	if a.MaxPerHour > 0 {
		return a.MaxPerHour
	}
	return defaultMaxPerHour
}

func recent(runs []time.Time) []time.Time {
	var kept []time.Time
	for _, at := range runs {
		if time.Since(at) < time.Hour {
			kept = append(kept, at)
		}
	}
	return kept
}

// hourlyWait is how long until another run fits in the hour.
func hourlyWait(runs []time.Time, limit int) time.Duration {
	runs = recent(runs)
	if len(runs) < limit {
		return 0
	}
	return max(time.Hour-time.Since(runs[len(runs)-limit]), time.Millisecond)
}

const (
	runNotReported = "Not reported"
	runWaiting     = "Not yet"
	runRunning     = "Running now"
	runCompleted   = "Yes"
	runFailed      = "Failed"
	runInterrupted = "Interrupted"
	runUnknown     = "Unknown"
)

// follow waits until the hint's Codex run ends, so runs don't pile up. It opens
// the session once if the hint doesn't start.
func (b *Bridge) follow(ctx context.Context, id string, w *worker, hint HintState) {
	set := func(change func(*HintState)) {
		b.updateAgent(id, w, func(st *AgentState) {
			if st.Hint != nil && st.Hint.LastID == hint.LastID {
				change(st.Hint)
				hint = *st.Hint
			}
		})
	}
	finish := func(result string) {
		log.Printf("%s: agent ran: %s", id, result)
		set(func(h *HintState) { h.Run, h.Session = result, "" })
	}

	var server *appServer
	defer func() {
		if server != nil {
			server.stop()
		}
	}()
	idleSince, failures := time.Now(), 0
	for {
		run, err := b.askCodex(ctx, &server, hint)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			failures++
		} else {
			failures = 0
		}
		switch run.Status {
		case "":
		case "completed":
			finish(runCompleted)
			return
		case "interrupted":
			finish(runInterrupted)
			return
		default:
			finish(runFailed)
			return
		}
		if run.Started && hint.Run != runRunning {
			set(func(h *HintState) { h.Run = runRunning })
		}
		if run.Busy {
			idleSince = time.Now()
		}
		late := time.Since(idleSince) >= b.timing.openAfter || time.Since(hint.At) >= b.timing.openBusy
		if late && !run.Started && !hint.Opened && !b.keepClosed(id) {
			set(func(h *HintState) { h.Opened = true })
			if err := b.open("codex://threads/" + hint.Session); err != nil {
				log.Printf("%s: couldn't open the session: %v", id, err)
			}
		}
		if failures >= 3 && late {
			finish(runNotReported)
			return
		}
		if time.Since(hint.At) >= b.timing.runCap {
			finish(runUnknown)
			return
		}
		sleep(ctx, b.timing.poll)
	}
}

// askCodex keeps one app server open while a run is followed.
func (b *Bridge) askCodex(ctx context.Context, server **appServer, hint HintState) (hintRun, error) {
	if *server == nil {
		b.mu.Lock()
		configured := b.config.CodexPath
		b.mu.Unlock()
		codex, err := findCodex(configured)
		if err != nil {
			return hintRun{}, err
		}
		if *server, err = openAppServer(ctx, codex); err != nil {
			*server = nil
			return hintRun{}, err
		}
	}
	run, err := (*server).findRun(hint.Session, hint.LastID)
	if err != nil {
		(*server).stop()
		*server = nil
	}
	return run, err
}

func (b *Bridge) keepClosed(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	agent := b.config.Agents[id]
	return agent == nil || agent.Codex == nil || agent.Codex.KeepClosed
}

// sleep reports whether the whole time passed.
func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// jitter spreads reconnects, so that many Bridges don't return at once.
func jitter(d time.Duration) time.Duration {
	return d/2 + time.Duration(rand.Int64N(int64(d/2)+1))
}
