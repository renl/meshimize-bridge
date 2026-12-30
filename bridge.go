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
	"slices"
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
	openNext  time.Duration // Open another session if the one before it still hasn't started.
	poll      time.Duration // Ask the local Codex about a run.
	runCap    time.Duration // Stop waiting for a run.
	reload    time.Duration // Look for changed settings.
}

var normalTiming = timing{
	settle:    time.Second,
	retryMin:  time.Second,
	retryMax:  time.Minute,
	openAfter: 20 * time.Second,
	openBusy:  10 * time.Minute,
	openNext:  30 * time.Second,
	poll:      3 * time.Second,
	runCap:    time.Hour,
	reload:    2 * time.Second,
}

// Bridge listens for notices and wakes each agent in its own app.
type Bridge struct {
	replacedAt time.Time
	dir        string
	login      string
	api        *API
	webhook    *http.Client
	open       func(url string) error
	timing     timing
	quit       context.CancelCauseFunc

	mu       sync.Mutex
	config   *Config
	state    *State
	saved    time.Time
	workers  map[string]*worker
	wg       sync.WaitGroup
	sessions *codexSessions
}

// Native and standalone subscriptions can target the same thread. Share only
// destination coordination, never provider settings, progress or credentials.
type codexSessions struct {
	mu   sync.Mutex
	busy map[string]chan struct{}
	// opening is the agent whose session was opened last and hasn't started yet.
	opening  string
	openedAt time.Time
}

// A shared session can yield while idle or after repeated report failures.
// Release the same slot only once, even if tracking continues.
func (s *codexSessions) reserve(ctx context.Context, session string) (func(), error) {
	s.mu.Lock()
	if s.busy == nil {
		s.busy = make(map[string]chan struct{})
	}
	ch := s.busy[session]
	if ch == nil {
		ch = make(chan struct{}, 1)
		s.busy[session] = ch
	}
	s.mu.Unlock()
	select {
	case ch <- struct{}{}:
		return sync.OnceFunc(func() { <-ch }), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type worker struct {
	wake   chan struct{}
	cancel context.CancelFunc
	// clear means that nothing was waiting at the last check, and no notice came since.
	clear bool
}

var providerOpen = openURL

func newBridge(dir string, config *Config, state *State, secret string) *Bridge {
	return &Bridge{
		dir:      dir,
		login:    config.Login,
		api:      newAPI(config.Server, secret),
		webhook:  webhookClient(systemLookup),
		open:     providerOpen,
		timing:   normalTiming,
		config:   config,
		state:    state,
		workers:  map[string]*worker{},
		sessions: &codexSessions{},
	}
}

var (
	errSettingsGone = errors.New("Bridge's settings were removed or replaced")
	errRestart      = errors.New("Bridge is restarting")
)

// Run listens until the context ends or the owner removes this Bridge.
func (b *Bridge) Run(ctx context.Context) error {
	ctx, b.quit = context.WithCancelCause(ctx)
	defer b.quit(nil)
	b.update(func() { b.state.Listening, b.state.Problem, b.state.Version = time.Time{}, "", version })
	go b.watchSettings(ctx, b.config.Restarted)

	retry := b.timing.retryMin
	for {
		opened := false
		b.mu.Lock()
		events := b.assignments()
		b.mu.Unlock()
		err := b.api.Stream(ctx, events, func(e Event) error {
			opened = opened || e.Name == "ready"
			return b.handle(ctx, e)
		})
		if errors.Is(err, errNotSelected) {
			err = b.checkAssignments(ctx, events)
		}
		if ctx.Err() != nil {
			err = context.Cause(ctx)
		}
		// The owner can resume as soon as status reports replacement,
		// even while the old workers are still winding down.
		if errors.Is(err, errReplaced) {
			b.replacedAt = time.Now()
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
		sleep(ctx, retryWait(retry, err))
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
					start := Position{data.Now, zeroID}
					st.Position, st.Events, st.CaughtUp = &start, &start, time.Now()
				}
			}
			for _, w := range b.workers {
				w.clear = false
				w.poke()
			}
		})
	case "agents":
		b.update(func() {
			b.setAgents(ctx, data.Agents)
			// A check finds out whether a confirmed assignment ended.
			for id, w := range b.workers {
				if b.events(b.config.Agents[id]) != "" {
					w.clear = false
					w.poke()
				}
			}
		})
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

// events is the assignment for which this agent gets one-way events, or empty.
// It needs the lock.
func (b *Bridge) events(a *Agent) string {
	if a == nil || !a.ready() || slices.Contains(b.state.Ended, a.OneWayEvents) {
		return ""
	}
	return a.OneWayEvents
}

// assignments needs the lock.
func (b *Bridge) assignments() []string {
	var all []string
	for _, a := range b.config.Agents {
		if id := b.events(a); id != "" {
			all = append(all, id)
		}
	}
	slices.Sort(all)
	return all
}

// end goes back to direct messages only, until the owner confirms events again.
// It needs the lock.
func (b *Bridge) end(assignments ...string) {
	var kept []string
	for _, id := range append(b.state.Ended, assignments...) {
		for _, a := range b.config.Agents {
			if a != nil && id != "" && a.OneWayEvents == id && !slices.Contains(kept, id) {
				kept = append(kept, id)
			}
		}
	}
	b.state.Ended = kept
}

// checkAssignments finds out which of the refused assignments ended, so that one
// of them can't keep the other agents from their messages. The answer can be older
// than the settings, so it says nothing about any other assignment.
func (b *Bridge) checkAssignments(ctx context.Context, refused []string) error {
	session, err := b.api.Session(ctx)
	if err != nil {
		return err
	}
	b.update(func() {
		for _, id := range refused {
			if !slices.ContainsFunc(session.Agents, func(a NamedAgent) bool { return a.Assignment == id }) {
				b.end(id)
			}
		}
	})
	return errors.New("the agents on this Bridge changed")
}

// update changes the state and saves it.
func (b *Bridge) update(change func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	change()
	if err := b.save(); err != nil {
		// No hint goes out until a later save works. See claim.
		log.Printf("Couldn't save the state: %v", err)
	}
}

// save needs the lock.
func (b *Bridge) save() error {
	err := writeJSON(statePath(b.dir), b.state)
	if err == nil {
		b.saved = time.Now()
	}
	return err
}

// updateAgent does nothing once the agent has left this Bridge.
func (b *Bridge) updateAgent(id string, w *worker, change func(*AgentState)) {
	b.update(func() {
		if st := b.state.Agents[id]; st != nil && b.workers[id] == w {
			change(st)
		}
	})
}

func (b *Bridge) watchSettings(ctx context.Context, restarted time.Time) {
	var last time.Time
	if info, err := os.Stat(configPath(b.dir)); err == nil {
		last = info.ModTime()
	}
	b.mu.Lock()
	listed := b.assignments()
	b.mu.Unlock()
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
		if config.Login != b.login {
			b.quit(errSettingsGone)
			return
		}
		if !config.Restarted.Equal(restarted) {
			b.quit(errRestart)
			return
		}
		b.mu.Lock()
		b.config = config
		events := b.assignments()
		changed := !slices.Equal(events, listed)
		listed = events
		for _, w := range b.workers {
			w.poke()
		}
		b.mu.Unlock()
		if changed || b.needsPosition() {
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
				b.updateAgent(id, w, func(st *AgentState) { st.Problem = err.Error() })
				sleep(ctx, retryWait(retry, err))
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

const (
	limitProblem = "Paused by limit"
	// repeatWindow is how long a receiver can be expected to recognize a repeat.
	repeatWindow = time.Hour
)

// step makes at most one check and sends at most one hint. It reports whether
// there is more to do. An error means that the same step should be tried again.
func (b *Bridge) step(ctx context.Context, id string, w *worker) (again bool, err error) {
	b.mu.Lock()
	config, agent, st := *b.config, b.config.Agents[id], b.state.Agents[id]
	if agent == nil || st == nil || b.workers[id] != w || !agent.ready() || st.Position == nil {
		b.mu.Unlock()
		return false, nil
	}
	now, events := *st, b.events(agent)
	b.mu.Unlock()

	if now.Hint != nil && now.Hint.Session != "" {
		release, err := b.sessions.reserve(ctx, now.Hint.Session)
		if err != nil {
			return false, err
		}
		defer release()
		b.follow(ctx, id, w, *now.Hint, release)
		return true, nil
	}
	// Bridge stopped while it sent this hint. A webhook recognizes a repeat by its
	// ID, so it gets one. Codex would run it again.
	if s := now.Sending; s != nil && (s.Session != "" || agent.Webhook == nil || s.Repeated || time.Since(s.At) > repeatWindow) {
		b.record(id, w, *s, s.At, false, false)
		return true, nil
	}
	// The owner changed what this webhook may get. Look again instead of repeating.
	if now.Sending != nil && now.Sending.Events != events {
		b.updateAgent(id, w, func(st *AgentState) { st.Sending = nil })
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

	next, more := now.Sending, true
	if next == nil {
		waiting, through, err := b.waiting(ctx, id, now, events)
		switch {
		case errors.Is(err, errRemoved):
			b.quit(err)
			return false, nil
		case errors.Is(err, errNotSelected) && events != "":
			// The agent can still be here with a new assignment.
			log.Printf("%s: one-way events need a new confirmation", id)
			b.update(func() { b.end(events) })
			return true, nil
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
				st.checked(through)
				if !waiting.More {
					b.caughtUp(st, w)
				}
			})
			return waiting.More, nil
		}
		next = &Sending{At: time.Now(), Messages: waiting.Messages[:min(len(waiting.Messages), maxPerHint)], Gap: gap, Events: events, Through: through}
		if agent.Codex != nil {
			next.Session = agent.Codex.Session
		}
		more = waiting.More
	} else {
		next = next.repeat()
	}

	var release func()
	if next.Session != "" {
		release, err = b.sessions.reserve(ctx, next.Session)
		if err != nil {
			return false, err
		}
		defer release()
	}
	err = b.send(ctx, config, agent, id, w, next)
	if errors.Is(err, errChanged) {
		return true, nil
	}
	if errors.Is(err, errUnclear) && ctx.Err() != nil {
		return false, nil // Bridge is stopping. The next start settles the saved hint.
	}
	if err != nil && !errors.Is(err, errUnclear) {
		// This attempt didn't arrive.
		stop := errors.As(err, &stopError{})
		b.updateAgent(id, w, func(st *AgentState) {
			st.Sending = now.Sending
			if stop {
				st.Problem, st.Stopped = err.Error(), time.Now()
			}
		})
		if stop {
			log.Printf("%s: stopped: %v", id, err)
			return false, nil
		}
		return false, err
	}
	b.record(id, w, *next, time.Now(), err == nil, !more)
	if next.Session != "" {
		b.mu.Lock()
		hint := st.Hint
		b.mu.Unlock()
		if hint != nil && hint.Session == next.Session {
			b.follow(ctx, id, w, *hint, release)
		}
	}
	return more || next.Session != "", nil
}

// waiting lists what the agent hasn't been woken for. With events, it also gives
// where the check ended.
//
// Events have their own position, because a check without them can't say anything
// about them. After such checks, that position is behind, and some direct messages
// since then already had a hint. A second list without events tells which.
func (b *Bridge) waiting(ctx context.Context, id string, now AgentState, events string) (*Waiting, *Position, error) {
	if events == "" {
		found, err := b.api.Waiting(ctx, id, *now.Position, "")
		return found, nil, err
	}
	// Without a position, start before the oldest event that can still be read.
	from := Position{time.Now().Add(-2 * inboxWindow).UTC().Format(timeFormat), zeroID}
	if now.Events != nil {
		from = *now.Events
	}
	direct := &Waiting{}
	if now.Position.after(from) {
		// Get this one first, so that it also has any direct message that expires
		// before the other list.
		var err error
		if direct, err = b.api.Waiting(ctx, id, from, ""); err != nil {
			return nil, nil, err
		}
	}
	found, err := b.api.Waiting(ctx, id, from, events)
	if err != nil || len(found.Messages) == 0 {
		return found, nil, err
	}
	through := found.Messages[len(found.Messages)-1]
	if n := len(direct.Messages); direct.More && n > 0 && through.after(direct.Messages[n-1]) {
		// The first list says nothing about messages after its end. Leave them for
		// the next check.
		through, found.More = direct.Messages[n-1], true
	}
	found.Messages = slices.DeleteFunc(found.Messages, func(p Position) bool {
		return p.after(through) || !p.after(*now.Position) &&
			slices.ContainsFunc(direct.Messages, func(d Position) bool { return d.MessageID == p.MessageID })
	})
	return found, &through, nil
}

// checked saves where a check with events ended. It covers direct messages too.
func (st *AgentState) checked(through *Position) {
	if through == nil {
		return
	}
	st.Events = through
	if through.after(*st.Position) {
		st.Position = through
	}
}

// record saves how a hint went. The result is unknown if it wasn't accepted.
func (b *Bridge) record(id string, w *worker, s Sending, at time.Time, accepted, caughtUp bool) {
	last := s.Messages[len(s.Messages)-1]
	hint := &HintState{
		At:       at,
		Messages: len(s.Messages),
		LastID:   last.MessageID,
		Accepted: accepted,
		Run:      runNotReported,
		Session:  s.Session,
	}
	if s.Session != "" {
		hint.Run = hint.notStarted()
	}
	log.Printf("%s: hint for %d messages, accepted: %t", id, hint.Messages, accepted)
	b.updateAgent(id, w, func(st *AgentState) {
		if s.Events == "" {
			st.Position = &last
		}
		st.checked(s.Through)
		st.Hint, st.Sending, st.Problem, st.Gap = hint, nil, "", false
		st.Runs = append(recent(st.Runs), at)
		if caughtUp {
			b.caughtUp(st, w)
		}
	})
}

// caughtUp runs with the lock held. A notice that came meanwhile needs its own check.
func (b *Bridge) caughtUp(st *AgentState, w *worker) {
	if len(w.wake) == 0 {
		st.CaughtUp, w.clear = time.Now(), true
	}
}

// errChanged means that the owner changed, paused or removed the agent.
var errChanged = errors.New("the agent changed")

func (b *Bridge) send(ctx context.Context, config Config, agent *Agent, id string, w *worker, next *Sending) error {
	hint, err := newHint(id, next.Messages, next.Gap, next.Events != "")
	if err != nil {
		return errors.New("Meshimize sent something Bridge can't read")
	}
	// Do the slow part before the last check.
	var codex, secret string
	if agent.Codex != nil {
		if codex, err = findCodex(config.CodexPath); err != nil {
			return err
		}
	} else if secret, err = loadSecret(b.dir, agent.Webhook.Key); errors.Is(err, errNoSecret) {
		return errors.New("the webhook secret is missing. Run setup again")
	} else if err != nil {
		return errors.New("couldn't read the webhook secret")
	}

	agent, name, err := b.claim(ctx, agent, id, w, next)
	if err != nil {
		return err
	}
	if agent.Codex != nil {
		return queueCodex(ctx, codex, agent.Codex.Session, hint.Text(name, agent.Instruction))
	}
	err = callWebhook(ctx, b.webhook, agent.Webhook.URL, secret, hint)
	if !errors.Is(err, errUnclear) || next.Repeated {
		return err
	}
	sleep(ctx, b.timing.retryMin)
	if _, _, err := b.claim(ctx, agent, id, w, next.repeat()); err != nil {
		return errUnclear
	}
	if callWebhook(ctx, b.webhook, agent.Webhook.URL, secret, hint) != nil {
		return errUnclear
	}
	return nil
}

// repeat is the same hint, marked so that it can't go out a third time. The same
// webhook-id lets the receiver skip it.
func (s Sending) repeat() *Sending {
	s.Repeated = true
	return &s
}

// claim is the last check before a hint goes out. It reads the owner's settings
// again, so a change that is already saved always counts. It also saves the hint,
// so that a restart knows about it. If it can't, nothing goes out.
func (b *Bridge) claim(ctx context.Context, agent *Agent, id string, w *worker, next *Sending) (*Agent, string, error) {
	config, err := loadConfig(b.dir)
	if err != nil {
		return nil, "", errors.New("couldn't read Bridge's settings")
	}
	if config.Login != b.login {
		b.quit(errSettingsGone)
		return nil, "", errChanged
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.config = config
	current, st := config.Agents[id], b.state.Agents[id]
	if ctx.Err() != nil || st == nil || b.workers[id] != w || !current.sameDestination(agent) || current.Paused || b.events(current) != next.Events {
		return nil, "", errChanged
	}
	before := st.Sending
	st.Sending = next
	if err := b.save(); err != nil {
		st.Sending = before
		log.Printf("Couldn't save the state: %v", err)
		return nil, "", errors.New("couldn't save Bridge's progress. Check that the disk isn't full")
	}
	return current, st.Name, nil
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

// notStarted is what Bridge knows before it sees the run.
func (h *HintState) notStarted() string {
	if h.Accepted {
		return runWaiting
	}
	return runUnknown
}

// follow waits until the hint's Codex run ends, so runs don't pile up. It opens
// the session once if the hint doesn't start. If Codex can't say how the run
// goes, the wait still ends only after an hour.
func (b *Bridge) follow(ctx context.Context, id string, w *worker, hint HintState, release func()) {
	b.trackRun(ctx, id, hint, func() bool {
		return b.wakes(id, hint.Session)
	}, func() bool {
		return b.mayOpen(ctx, id, w, hint.Session)
	}, func() {
		// Preserve DM-only scheduling. An Events source sharing this
		// session may have its own permission to open it.
		b.mu.Lock()
		defer b.mu.Unlock()
		for _, source := range b.config.Sources {
			if source != nil && !source.Agent.Paused && source.Agent.sameDestination(codexAt(hint.Session)) {
				release()
				return
			}
		}
	}, func(h HintState) {
		b.updateAgent(id, w, func(st *AgentState) {
			if st.Hint != nil && st.Hint.LastID == hint.LastID {
				*st.Hint = h
			}
		})
	})
}

func (b *Bridge) trackRun(ctx context.Context, id string, hint HintState, current, mayOpen func() bool, yield func(), publish func(HintState)) {
	set := func(change func(*HintState)) {
		change(&hint)
		publish(hint)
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
	started := hint.Run == runRunning
	for {
		if !current() {
			finish(runUnknown)
			return
		}
		run, err := b.askCodex(ctx, &server, hint)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			failures++
		} else {
			failures = 0
		}
		if run.Started {
			started = true
			b.opened(id)
		}
		if run.Started && !hint.Accepted {
			set(func(h *HintState) { h.Accepted = true })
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
		seen := hint.Run
		switch {
		case run.Started:
			seen = runRunning
		case failures >= maxFailures:
			seen = runNotReported
		case failures == 0 && seen == runNotReported:
			seen = hint.notStarted()
		}
		if seen != hint.Run {
			set(func(h *HintState) { h.Run = seen })
		}
		if run.Busy {
			idleSince = time.Now()
		}
		idle := time.Since(idleSince) >= b.timing.openAfter
		if !run.Busy && (failures >= maxFailures || (idle && !started && err == nil)) {
			// Codex serializes its own queue. Keep following this hint by
			// ID, but let another source submit and check its own settings.
			yield()
		}
		late := idle || time.Since(hint.At) >= b.timing.openBusy
		if late && !run.Started && !hint.Opened && mayOpen() && b.openTurn(id) {
			set(func(h *HintState) { h.Opened = true })
			if err := b.open("codex://threads/" + hint.Session); err != nil {
				log.Printf("%s: couldn't open the session: %v", id, err)
			}
		}
		if time.Since(hint.At) >= b.timing.runCap {
			if failures < maxFailures {
				seen = runUnknown
			}
			finish(seen)
			return
		}
		// Each failed question starts Codex again, so ask less often.
		sleep(ctx, b.timing.poll<<min(max(failures-maxFailures+1, 0), 3))
	}
}

const maxFailures = 3

// wakes reports whether this session is still where the agent is woken.
func (b *Bridge) wakes(id, session string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.config.Agents[id].sameDestination(codexAt(session))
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

// mayOpen reads the owner's settings again, because they can change while Codex answers.
func (b *Bridge) mayOpen(ctx context.Context, id string, w *worker, session string) bool {
	config, err := loadConfig(b.dir)
	if err != nil || config.Login != b.login {
		return false
	}
	agent := config.Agents[id]
	b.mu.Lock()
	defer b.mu.Unlock()
	return ctx.Err() == nil && b.workers[id] == w &&
		agent.sameDestination(codexAt(session)) && !agent.Paused && !agent.Codex.KeepClosed
}

// openTurn lets one session open at a time. When two links arrive together, Codex
// opens only the last one, and the other session never starts.
func (b *Bridge) openTurn(id string) bool {
	s := b.sessions
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.opening != "" && s.opening != id && time.Since(s.openedAt) < b.timing.openNext {
		return false
	}
	s.opening, s.openedAt = id, time.Now()
	return true
}

func (b *Bridge) opened(id string) {
	s := b.sessions
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.opening == id {
		s.opening = ""
	}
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

// retryWait spreads reconnects, so that many Bridges don't return at once. It is
// never shorter than Meshimize asked for.
func retryWait(d time.Duration, err error) time.Duration {
	wait := d/2 + time.Duration(rand.Int64N(int64(d/2)+1))
	if limited := (limitedError{}); errors.As(err, &limited) {
		wait = max(wait, limited.after)
	}
	return wait
}
