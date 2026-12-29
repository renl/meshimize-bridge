package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"time"
)

// runProviders owns the one process lock. A stopped subscription stays
// stopped until its owner changes it; it never takes its neighbours down.
func runProviders(ctx context.Context, dir string, config *Config, state *State) error {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	sessions := &codexSessions{}
	type subscription struct {
		source *EventSource
		codex  string
		stop   context.CancelFunc
		done   chan struct{}
	}
	started := map[string]subscription{}
	restarted := config.Restarted
	var login string
	var mesh chan meshExit
	var stopMesh context.CancelFunc
	var ended meshExit
	missing := 0
	for {
		for id, job := range started {
			if reflect.DeepEqual(job.source, config.Sources[id]) && job.codex == config.CodexPath {
				continue
			}
			job.stop()
			select {
			case <-job.done:
				delete(started, id)
				if config.Sources[id] == nil {
					if err := deleteEventState(dir, id); err != nil {
						log.Print("Couldn't remove the source's progress")
					}
				}
			default: // Let an already submitted queue command finish.
			}
		}
		for id, source := range config.Sources {
			if _, running := started[id]; running || source == nil || source.Agent.Paused {
				continue
			}
			child, stop := context.WithCancel(ctx)
			done := make(chan struct{})
			started[id] = subscription{source, config.CodexPath, stop, done}
			tracker := &Bridge{dir: dir, config: &Config{CodexPath: config.CodexPath}, sessions: sessions, open: providerOpen, timing: normalTiming}
			wg.Go(func() {
				defer close(done)
				defer stop()
				runEventSource(child, tracker, id, source)
			})
		}

		if config.Login != login || ended.resumed(config) {
			if config.Login != login && stopMesh != nil {
				stopMesh()
				if len(config.Sources) == 0 {
					return errSettingsGone
				}
			}
			if mesh == nil {
				login, ended = config.Login, meshExit{}
				if login != "" {
					child, stop := context.WithCancel(ctx)
					stopMesh = stop
					snapshot := config
					result := make(chan meshExit, 1)
					mesh = result
					wg.Go(func() {
						defer stop()
						result <- runMesh(child, dir, snapshot, state, sessions)
					})
				}
			}
		}
		if len(config.Sources) == 0 && mesh == nil {
			return ended.err
		}
		select {
		case <-ctx.Done():
			return nil
		case ended = <-mesh:
			mesh = nil
			if ended.err != nil && ctx.Err() == nil {
				log.Print(sentence(ended.err))
			}
		case <-time.After(normalTiming.reload):
		}
		next, err := loadConfig(dir)
		if errors.Is(err, fs.ErrNotExist) {
			if missing++; missing >= 2 {
				return errSettingsGone
			}
			continue
		}
		missing = 0
		if err != nil {
			continue
		}
		if !next.Restarted.Equal(restarted) {
			return errRestart
		}
		config = next
	}
}

type meshExit struct {
	err        error
	replacedAt time.Time
}

// Never compete with a replacement listener unless the owner explicitly
// resumed a Meshimize agent after this particular replacement.
func (end meshExit) resumed(config *Config) bool {
	if !end.replacedAt.IsZero() {
		for _, a := range config.Agents {
			if a != nil && !a.Paused && a.Resumed.After(end.replacedAt) {
				return true
			}
		}
	}
	return false
}

func runMesh(ctx context.Context, dir string, config *Config, state *State, sessions *codexSessions) meshExit {
	if state == nil {
		var err error
		if state, err = loadState(dir); err != nil {
			return meshExit{err: errors.New("couldn't read Meshimize progress")}
		}
	}
	secret, err := loadLogin(ctx, dir, config.Login)
	if errors.Is(err, errNoSecret) {
		return meshExit{err: errors.New("the login is missing. Run meshimize-bridge setup")}
	}
	if err != nil {
		return meshExit{err: err}
	}
	b := newBridge(dir, config, state, secret)
	b.sessions = sessions
	err = b.Run(ctx)
	return meshExit{err: err, replacedAt: b.replacedAt}
}

// Progress contains no event data. Sending is written before queueing, so
// even a crash after submission cannot silently cause a repeat.
type eventState struct {
	Scope     string
	Listening time.Time
	LiveOnly  bool
	Cursor    *string
	Seen      []string
	// A replayable service can omit an event's end cursor. Keep uncertain
	// IDs outside the rolling window until the owner replaces the source.
	Unpositioned                            []string `json:",omitempty"`
	Pending, Invalid, Dropped, Gaps, Errors int
	Sending                                 *eventBatch
	Hint                                    *HintState
	Runs                                    []time.Time
	Problem                                 string
	Blocked                                 bool
	Paused                                  bool
	Resumed                                 time.Time // Last explicit resume already used by this worker.
}

type eventBatch struct {
	ID      string
	At      time.Time
	Digests []string
	Cursor  *string
}

func eventDigest(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }

func eventStatePath(dir, id string) string {
	return filepath.Join(dir, "events-"+eventDigest(id)+".json")
}

func loadEventState(dir, id string) (*eventState, error) {
	st := new(eventState)
	err := readJSON(eventStatePath(dir, id), st)
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	return st, err
}

func deleteEventState(dir, id string) error {
	err := os.Remove(eventStatePath(dir, id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func eventListening(dir, id string, since time.Time) bool {
	st, err := loadEventState(dir, id)
	return err == nil && !st.Blocked && !st.Paused && st.Listening.After(since) && eventEnabled(dir, id)
}

// A previous process may have stopped without clearing Listening.
func eventEnabled(dir, id string) bool {
	c, err := loadConfig(dir)
	return err == nil && c.Sources[id] != nil && !c.Sources[id].Agent.Paused
}

func readEventStatus(dir, id string) string {
	st, err := loadEventState(dir, id)
	if err != nil {
		return "Couldn't read progress"
	}
	status := "Not listening"
	if !st.Blocked && !st.Paused && !st.Listening.IsZero() && eventEnabled(dir, id) && isRunning(dir) {
		status = "Listening"
	}
	status += fmt.Sprintf(" · %d pending · %d invalid · %d dropped · %d gaps · %d stream errors",
		st.Pending, st.Invalid, st.Dropped, st.Gaps, st.Errors)
	if st.LiveOnly {
		status += " · Live only. Pauses, restarts and interruptions can lose events."
	}
	if st.Hint != nil {
		status += fmt.Sprintf(" · Last queued batch %s (%d events). Codex run: %s", st.Hint.LastID, st.Hint.Messages, st.Hint.Run)
	}
	if st.Sending != nil {
		status += " · Queue result unconfirmed. Resuming skips this batch and may lose events."
	}
	if st.Problem != "" {
		status += " · " + st.Problem
	}
	if st.Blocked {
		status += " · New approval required. Run meshimize-bridge setup events --replace " + printable(id, 80)
	} else if st.Paused || st.Sending != nil && st.Listening.IsZero() {
		status += " · Paused. Run meshimize-bridge resume --source " + printable(id, 80)
		if st.Sending != nil {
			status += " --skip-uncertain"
		}
	}
	return status
}

type eventListener struct {
	ctx     context.Context
	cancel  context.CancelFunc
	tracker *Bridge
	id      string
	source  *EventSource
	wake    chan struct{}

	mu         sync.Mutex
	state      *eventState
	pending    []queuedEvent
	ready      bool // active, or deliberately draining a full replayable stream
	saveFailed bool
}

func runEventSource(ctx context.Context, tracker *Bridge, id string, source *EventSource) {
	st, err := loadEventState(tracker.dir, id)
	if err != nil {
		log.Print("Couldn't read MCP Events progress. Check the source in status.")
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	l := &eventListener{ctx: ctx, cancel: cancel, tracker: tracker, id: id, source: source, state: st, wake: make(chan struct{}, 1)}
	scope, err := json.Marshal([]any{id, source.Endpoint, source.Key, source.Type.Name, source.Arguments})
	if err != nil {
		return
	}
	st.Listening, st.Pending = time.Time{}, 0
	switch {
	case st.Blocked:
		return
	case st.Scope != "" && st.Scope != eventDigest(string(scope)):
		st.Blocked, st.Problem = true, "Source changed. New approval required."
	case source.Agent.Codex == nil || !sessionID.MatchString(source.Agent.Codex.Session) || source.Agent.Webhook != nil:
		st.Blocked, st.Problem = true, "Choose a Codex session."
	case st.Paused && !source.Agent.Resumed.After(st.Resumed):
		return
	case st.Sending != nil:
		if !source.Agent.Resumed.After(st.Sending.At) {
			l.save()
			return
		}
		st.skipUncertain()
	}
	if st.Paused && !st.Blocked {
		st.Paused, st.Problem = false, ""
	}
	st.Resumed = source.Agent.Resumed
	st.Scope = eventDigest(string(scope))
	if !l.save() || st.Blocked {
		return
	}
	token, ok := l.loadToken()
	if !ok {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.deliver()
	}()
	l.listen(token)
	cancel()
	<-done
	st.Listening, st.Pending = time.Time{}, 0
	l.save()
}

// The system store may still be locked when Bridge starts at sign-in. Wait
// only on this source, without changing its approval or trying anonymous access.
func (l *eventListener) loadToken() (string, bool) {
	st := l.state
	for l.ctx.Err() == nil {
		token, err := eventToken(l.source)
		if err == nil {
			return token, true
		}
		if !errors.Is(err, errEventStoreBusy) {
			st.Blocked = errors.Is(err, errEventToken)
			st.Paused, st.Problem = !st.Blocked, err.Error()
			l.save()
			return "", false
		}
		if st.Problem != errEventStoreBusy.Error() {
			st.Problem = errEventStoreBusy.Error()
			if !l.save() {
				return "", false
			}
		}
		if !sleep(l.ctx, normalTiming.reload) {
			return "", false
		}
	}
	return "", false
}

// save is called with the lock held or before/after the delivery worker.
// Never submit if the intent cannot be made durable.
func (l *eventListener) save() bool {
	if l.saveFailed {
		return false
	}
	if err := writeJSON(eventStatePath(l.tracker.dir, l.id), l.state); err != nil {
		l.saveFailed = true
		log.Print("Couldn't save MCP Events progress. Check the disk and resume the subscription.")
		l.cancel()
		return false
	}
	return true
}

// Re-list on every connection. New optional properties do not invalidate
// the approval; changes to selected fields or required filters can.
func (l *eventListener) descriptor(token string) (eventType, error) {
	types, err := listEventTypes(l.ctx, l.source.Endpoint, token)
	if err != nil {
		return eventType{}, err
	}
	for _, t := range types {
		if t.Name != l.source.Type.Name || validateEventArgs(t, l.source.Arguments) != nil {
			continue
		}
		fields := eventFields(t)
		for _, name := range l.source.Fields {
			if !slices.Contains(fields, name) || eventFieldType(t, name) != eventFieldType(l.source.Type, name) {
				return eventType{}, reapproveEvents("An approved field changed.")
			}
		}
		return t, nil
	}
	return eventType{}, reapproveEvents("The event or its filters changed.")
}

func eventFieldType(t eventType, name string) string {
	var schema struct {
		Properties map[string]struct{ Type string }
	}
	_ = json.Unmarshal(t.PayloadSchema, &schema)
	return schema.Properties[name].Type
}

var errStreamFull = errors.New("draining a full replayable stream")

func (l *eventListener) listen(token string) {
	retry, refreshed := normalTiming.retryMin, false
	for l.ctx.Err() == nil {
		t, err := l.descriptor(token)
		if err == nil {
			l.mu.Lock()
			cursor := l.state.Cursor
			l.mu.Unlock()
			err = streamEvents(l.ctx, l.source.Endpoint, token, t, l.source.Arguments, cursor, l.receive)
		}
		l.mu.Lock()
		st := l.state
		if l.ctx.Err() != nil || st.Paused {
			l.mu.Unlock()
			return
		}
		if !st.Listening.IsZero() {
			retry, refreshed = normalTiming.retryMin, false
		}
		st.Listening = time.Time{}
		l.ready = errors.Is(err, errStreamFull)
		if l.ready {
			l.save()
			for len(l.pending) > 0 && l.ctx.Err() == nil {
				l.mu.Unlock()
				sleep(l.ctx, normalTiming.reload)
				l.mu.Lock()
			}
			l.ready = false
			l.mu.Unlock()
			continue
		}
		st.Problem = "Stream interrupted. Reconnecting."
		delay := retryWait(retry, nil)
		var e *eventError
		if errors.As(err, &e) {
			st.Problem = e.Reason
			switch {
			case e.Reapprove:
				st.Blocked = true
			case e.Refresh && !refreshed:
				refreshed, delay = true, 0
			case e.Stop || e.Refresh:
				st.Paused = true
			default:
				delay = max(delay, e.RetryAfter)
			}
		}
		stopped := st.Blocked || st.Paused
		l.save()
		l.mu.Unlock()
		if stopped || !sleep(l.ctx, delay) {
			return
		}
		retry = min(retry*2, normalTiming.retryMax)
	}
}
