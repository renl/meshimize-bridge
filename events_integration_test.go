package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zalando/go-keyring"
)

func disposableSource(endpoint string) *EventSource {
	return &EventSource{Label: "Issues", Endpoint: endpoint, Type: issueType(), Arguments: issueArgs(), Fields: []string{"title"},
		Agent: Agent{Instruction: "Summarize only.", Codex: &Codex{Session: sessionB, KeepClosed: true}}}
}

func eventsHome(t *testing.T, source *EventSource) (string, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("MESHIMIZE_BRIDGE_HOME", dir)
	exe, err := os.Executable()
	must(t, err)
	id := rand.Text()
	must(t, writeJSON(configPath(dir), Config{Sources: map[string]*EventSource{id: source}, CodexPath: exe}))
	return dir, id
}

func startProviders(t *testing.T, dir string) func() {
	t.Helper()
	saved := normalTiming
	normalTiming = fast
	ctx, cancel := context.WithCancel(t.Context())
	finished := make(chan error, 1)
	go func() { finished <- run(ctx, dir) }()
	stop := sync.OnceFunc(func() {
		cancel()
		select {
		case err := <-finished:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("stop: %v", err)
			}
		case <-time.After(7 * time.Second):
			t.Error("provider did not stop")
		}
		normalTiming = saved
	})
	t.Cleanup(stop)
	return stop
}

// A legacy tool exposes only recipient and cursor. Bridge sends hints and
// never reads the inbox. Model the receiver here to check whether both
// batches supply enough information, even with a newer item on page one.
func TestEventsPreserveTwentyOneQueuedDMs(t *testing.T) {
	m, c := newMeshimize(t), newCodexApp(t, fakeMode{Turns: "auto"})
	dir := newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA)})
	stop := startProviders(t, dir)
	defer stop()
	eventually(t, "DM listener", func() bool { return m.count(func() int { return m.opened }) > 0 })
	m.set(func() { m.mute = true })
	var sent []string
	for range 20 {
		sent = append(sent, m.dm(agentA))
	}
	m.set(func() { m.mute = false })
	sent = append(sent, m.dm(agentA))
	eventually(t, "second hint", func() bool { return len(c.hints(sessionA)) == 2 })
	hints := c.hints(sessionA)
	if !slices.Equal(hints[0].MessageIDs, sent[:20]) || !slices.Equal(hints[1].MessageIDs, sent[20:]) {
		t.Fatal("wrong batch order")
	}
	type row struct{ id, recipient, sender string }
	var inbox []row
	for i := len(sent) - 1; i >= 0; i-- {
		inbox = append(inbox, row{sent[i], agentA, agentB})
	}
	read := func(recipient, cursor string) ([]row, string) {
		equal(t, "recipient", recipient, agentA)
		switch cursor {
		case "":
			return inbox[:20], "older"
		case "older":
			return inbox[20:], ""
		default:
			t.Fatal("invalid cursor")
			return nil, ""
		}
	}
	handled := map[string]bool{}
	var got []string
	for i, h := range []Hint{hints[0], hints[0], hints[1]} {
		equal(t, "recipient", h.Recipient, agentA)
		if h.After.MessageID != zeroID || h.After.AcceptedAt == "" || h.PossibleGap {
			t.Fatal("unexpected checkpoint or gap")
		}
		needed := map[string]bool{}
		for _, id := range h.MessageIDs {
			if !handled[id] {
				needed[id] = true
			}
		}
		pages := 0
		for cur := ""; len(needed) > 0; {
			rows, next := read(h.Recipient, cur)
			pages++
			for _, item := range rows {
				if needed[item.id] && item.recipient == h.Recipient && item.sender == agentB {
					delete(needed, item.id)
				}
			}
			if next == "" {
				break
			}
			cur = next
		}
		if len(needed) > 0 {
			t.Fatal("listed messages unresolved")
		}
		equal(t, "only necessary reads", pages, []int{2, 0, 1}[i])
		for _, id := range h.MessageIDs {
			if !handled[id] {
				got = append(got, id)
				handled[id] = true
			}
		}
		if i < 2 && handled[sent[20]] {
			t.Fatal("consumed unlisted message")
		}
	}
	if !slices.Equal(got, sent) {
		t.Fatal("wrong order or duplicate")
	}
}

func TestEventsMixedProviders(t *testing.T) {
	m, c := newMeshimize(t), newCodexApp(t, fakeMode{Turns: "auto"})
	dir := newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA)})
	id := rand.Text()
	goAhead := make(chan struct{})
	srv := httptest.NewServer(eventsFixture(t, "", func(w http.ResponseWriter, r *http.Request, q eventRequest) {
		sendReady(w, q.ID, "a", false)
		select {
		case <-goAhead:
		case <-r.Context().Done():
			return
		}
		sendFrame(w, q.ID, "event", issue("bad", false, "b"))
		for range 2 {
			sendFrame(w, q.ID, "event", issue("never-forward-id", "Title\nOne", "c"))
		}
		sendFrame(w, q.ID, "heartbeat", map[string]any{"cursor": "d"})
		<-r.Context().Done()
	}))
	defer srv.Close()
	change(t, dir, func(c *Config) { c.Sources[id] = disposableSource(srv.URL + "/mcp") })
	stop := startProviders(t, dir)
	defer stop()
	eventually(t, "both providers", func() bool {
		return eventListening(dir, id, time.Time{}) && m.count(func() int { return m.opened }) > 0
	})
	mid := m.dm(agentA)
	eventually(t, "DM wake", func() bool { return len(c.hints(sessionA)) == 1 })
	equal(t, "original DM", c.hints(sessionA)[0].MessageIDs[0], mid)
	m.set(func() { m.approved = false; m.send("closed", map[string]any{"reason": "removed"}) })
	eventually(t, "DM disconnect", func() bool { return m.count(func() int { return len(m.streams) }) == 0 })
	close(goAhead)
	eventually(t, "one accepted event after removal", func() bool {
		st, err := loadEventState(dir, id)
		return err == nil && st.Invalid == 1 && st.Cursor != nil && *st.Cursor == "d" && st.Hint != nil && st.Hint.Run == runCompleted
	})
	calls := readQueue(c.dir)
	equal(t, "queued", len(calls), 2)
	equal(t, "target session", calls[1].Thread, sessionB)
	text := calls[1].Message
	if !strings.Contains(text, "Title") || !strings.Contains(text, "Summarize only.") || strings.Contains(text, "never-forward-id") || strings.Contains(text, "unapproved") || strings.Contains(text, m.secret) {
		t.Fatal("wrong projection, instruction or sensitive contents")
	}
}

func TestEventsAuthFailureLeavesDMsRunning(t *testing.T) {
	m, c := newMeshimize(t), newCodexApp(t, fakeMode{Turns: "auto"})
	dir := newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA)})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	defer srv.Close()
	id := rand.Text()
	change(t, dir, func(c *Config) { c.Sources[id] = disposableSource(srv.URL + "/mcp") })
	stop := startProviders(t, dir)
	defer stop()
	eventually(t, "only Events failed", func() bool {
		state, err := loadEventState(dir, id)
		return err == nil && state.Problem != "" && m.count(func() int { return m.opened }) > 0
	})
	m.dm(agentA)
	eventually(t, "native DM still works", func() bool { return len(c.hints(sessionA)) == 1 })
	equal(t, "no event wake", len(readQueue(c.dir)), 1)
}

func TestEventsNativeResumeLeavesStreamAlone(t *testing.T) {
	m, c := newMeshimize(t), newCodexApp(t, fakeMode{Turns: "auto"})
	dir := newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA)})
	id := rand.Text()
	var opened atomic.Int32
	srv := httptest.NewServer(eventsFixture(t, "", func(w http.ResponseWriter, r *http.Request, q eventRequest) {
		opened.Add(1)
		sendReady(w, q.ID, nil, false)
		<-r.Context().Done()
	}))
	defer srv.Close()
	change(t, dir, func(cfg *Config) { cfg.Sources[id] = disposableSource(srv.URL + "/mcp") })
	stop := startProviders(t, dir)
	defer stop()
	eventually(t, "both active", func() bool {
		return eventListening(dir, id, time.Time{}) && m.count(func() int { return m.opened }) == 1
	})
	m.set(func() { m.send("closed", map[string]any{"reason": "replaced"}) })
	eventually(t, "replaced native stream", func() bool { st, e := loadState(dir); return e == nil && st.Problem == errReplaced.Error() })
	var out strings.Builder
	must(t, status(dir, &out))
	if !strings.Contains(out.String(), "Listening: No.") || !strings.Contains(out.String(), "meshimize-bridge resume") {
		t.Fatal("misleading native status")
	}
	equal(t, "no implicit restart", m.count(func() int { return m.opened }), 1)
	must(t, pause(dir, "", false, io.Discard))
	eventually(t, "explicit resume", func() bool { return m.count(func() int { return m.opened }) == 2 })
	m.dm(agentA)
	eventually(t, "native DM", func() bool { return len(c.hints(sessionA)) == 1 })
	equal(t, "Events connections", opened.Load(), int32(1))
}

func TestEventsIdleQueueDoesNotPreventNativeOpen(t *testing.T) {
	checkNativeOpenAfterEvent(t, "none")
}

func TestEventsUnreportedRunDoesNotPreventNativeOpen(t *testing.T) {
	checkNativeOpenAfterEvent(t, "unsupported")
}

func checkNativeOpenAfterEvent(t *testing.T, turns string) {
	t.Helper()
	m, c := newMeshimize(t), newCodexApp(t, fakeMode{Turns: turns})
	dir := newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA)})
	srv := httptest.NewServer(eventsFixture(t, "", func(w http.ResponseWriter, r *http.Request, q eventRequest) {
		sendReady(w, q.ID, nil, false)
		sendFrame(w, q.ID, "event", issue("first", "closed session", nil))
		<-r.Context().Done()
	}))
	defer srv.Close()
	id := rand.Text()
	source := disposableSource(srv.URL + "/mcp")
	source.Agent.Codex.Session = sessionA // Only the native DM owner allows opening it.
	change(t, dir, func(cfg *Config) { cfg.Sources[id] = source })
	saved := providerOpen
	var launches atomic.Int32
	providerOpen = func(url string) error {
		if url != "codex://threads/"+sessionA || len(readQueue(c.dir)) != 2 {
			t.Error("opened before the authorized native wake or wrong session")
		}
		launches.Add(1)
		return nil
	}
	defer func() { providerOpen = saved }()
	stop := startProviders(t, dir)
	defer stop()
	eventually(t, "event queued first and native stream active", func() bool {
		st, err := loadEventState(dir, id)
		return err == nil && st.Hint != nil && st.Hint.Accepted && m.count(func() int { return m.opened }) == 1
	})
	mid := m.dm(agentA)
	eventually(t, "authorized DM can open the shared session", func() bool { return launches.Load() > 0 })
	calls := readQueue(c.dir)
	equal(t, "both queued", len(calls), 2)
	equal(t, "DM queued second", hintIn(t, calls[1].Message).LastID(), mid)
	if turns == "unsupported" {
		st, err := loadEventState(dir, id)
		must(t, err)
		equal(t, "status unavailable", st.Hint.Run, runNotReported)
		equal(t, "still tracking the event", st.Hint.Session, sessionA)
	}
	c.mode(fakeMode{Turns: "auto"})
	eventually(t, "both results tracked", func() bool {
		generic, err := loadEventState(dir, id)
		native, err2 := loadState(dir)
		if err != nil || err2 != nil || native.Agents[agentA] == nil {
			return false
		}
		h := native.Agents[agentA].Hint
		return generic.Hint != nil && !generic.Hint.Opened && generic.Hint.Run == runCompleted && h != nil && h.Opened && h.Run == runCompleted
	})
	equal(t, "native open only", launches.Load(), int32(1))
	equal(t, "no repeats", len(readQueue(c.dir)), 2)
}

func TestEventsBusySessionRespectsPause(t *testing.T) {
	m, c := newMeshimize(t), newCodexApp(t, fakeMode{Turns: "none"})
	dir := newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA)})
	id := rand.Text()
	emit := make(chan struct{})
	var streams atomic.Int32
	srv := httptest.NewServer(eventsFixture(t, "", func(w http.ResponseWriter, r *http.Request, q eventRequest) {
		n := streams.Add(1)
		sendReady(w, q.ID, nil, false)
		if n == 1 {
			select {
			case <-emit:
			case <-r.Context().Done():
				return
			}
			sendFrame(w, q.ID, "event", issue("old", "live before pause", nil))
		} else {
			sendFrame(w, q.ID, "event", issue("now", "live after resume", nil))
		}
		<-r.Context().Done()
	}))
	defer srv.Close()
	source := disposableSource(srv.URL + "/mcp")
	source.Agent.Codex.Session = sessionA
	change(t, dir, func(cfg *Config) { cfg.Sources[id] = source })
	stop := startProviders(t, dir)
	defer stop()
	eventually(t, "both active", func() bool {
		return eventListening(dir, id, time.Time{}) && m.count(func() int { return m.opened }) == 1
	})
	m.dm(agentA)
	eventually(t, "native turn pending", func() bool { return len(readQueue(c.dir)) == 1 })
	close(emit)
	eventually(t, "event waiting", func() bool { st, err := loadEventState(dir, id); return err == nil && st.Pending == 1 })
	must(t, controlSource(dir, "pause", id, false, io.Discard))
	eventually(t, "worker stopped", func() bool { st, err := loadEventState(dir, id); return err == nil && st.Listening.IsZero() })
	c.mode(fakeMode{Turns: "auto"})
	eventually(t, "native turn done", func() bool {
		st, err := loadState(dir)
		return err == nil && st.Agents[agentA] != nil && st.Agents[agentA].Hint != nil && st.Agents[agentA].Hint.Run == runCompleted
	})
	equal(t, "no second submission while paused", len(readQueue(c.dir)), 1)
	must(t, controlSource(dir, "resume", id, false, io.Discard))
	eventually(t, "new live event", func() bool { return len(readQueue(c.dir)) == 2 })
	second := readQueue(c.dir)[1].Message
	if strings.Contains(second, "before pause") || !strings.Contains(second, "after resume") {
		t.Fatal("replayed a live-only event or lost new delivery")
	}
}

func TestEventsLiveOnlyOverflow(t *testing.T) {
	c := newCodexApp(t, fakeMode{Turns: "auto"})
	firstAccepted := make(chan struct{})
	srv := httptest.NewServer(eventsFixture(t, "", func(w http.ResponseWriter, r *http.Request, q eventRequest) {
		sendReady(w, q.ID, nil, false)
		sendFrame(w, q.ID, "event", issue("start", "First", nil))
		select {
		case <-firstAccepted:
		case <-r.Context().Done():
			return
		}
		for i := range 103 {
			sendFrame(w, q.ID, "event", issue(fmt.Sprint(i), "item", nil))
		}
		<-r.Context().Done()
	}))
	defer srv.Close()
	source := disposableSource(srv.URL + "/mcp")
	source.Agent.MaxPerHour = 1
	dir, id := eventsHome(t, source)
	stop := startProviders(t, dir)
	defer stop()
	eventually(t, "first run", func() bool {
		st, err := loadEventState(dir, id)
		return err == nil && len(st.Runs) == 1 && st.Pending == 0
	})
	close(firstAccepted)
	eventually(t, "bounded live-only queue with visible loss", func() bool {
		st, err := loadEventState(dir, id)
		return err == nil && st.Pending == 100 && st.Dropped == 3 && st.Cursor == nil
	})
	equal(t, "hourly limit", len(readQueue(c.dir)), 1)
}

func TestEventsSetupCancelAndUnavailableStore(t *testing.T) {
	syntheticStore(t)
	dir := t.TempDir()
	t.Setenv("MESHIMIZE_BRIDGE_HOME", dir)
	token := rand.Text()
	srv := httptest.NewTLSServer(eventsFixture(t, token, func(w http.ResponseWriter, r *http.Request, q eventRequest) { t.Error("stream before approval") }))
	defer srv.Close()
	old := eventTransport
	eventTransport = srv.Client().Transport.(*http.Transport)
	defer func() { eventTransport = old }()
	newCodexApp(t, fakeMode{})
	exe, err := os.Executable()
	must(t, err)
	for _, final := range []string{"no", "yes"} {
		keyring.MockInit()
		in := strings.Join([]string{"Name", srv.URL + "/mcp", "2", "yes", "1", `{"project":"blue"}`, "title", sessionB, "n", "", final, ""}, "\n")
		var out strings.Builder
		con := newConsole(t.Context(), strings.NewReader(in), &out)
		con.readToken = func() (string, error) {
			if final == "yes" {
				keyring.MockInitWithError(errors.New("unavailable"))
			}
			return token, nil
		}
		err = setup(t.Context(), dir, []string{"events", "--codex", exe}, con)
		if final == "yes" && !errors.Is(err, errEventStore) || final == "no" && !errors.Is(err, errCancelledSetup) {
			t.Fatalf("unexpected setup result %v", err)
		}
		if strings.Contains(out.String()+fmt.Sprint(err), token) || exists(configPath(dir)) || exists(secretsPath(dir)) {
			t.Fatal("credential exposure, fallback or partial setup")
		}
	}
}

func TestEventsSetupAndScopedRemoval(t *testing.T) {
	c := newCodexApp(t, fakeMode{Turns: "auto"})
	var streams atomic.Int32
	srv := httptest.NewServer(eventsFixture(t, "", func(w http.ResponseWriter, r *http.Request, q eventRequest) {
		streams.Add(1)
		sendReady(w, q.ID, nil, false)
		sendFrame(w, q.ID, "event", issue("one", "Hello", nil))
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	dir := newOwner(t, nil)
	exe, err := os.Executable()
	must(t, err)
	output, err := answer(t, dir, nil, []string{"events", "--codex", exe}, "Name", srv.URL+"/mcp", "1", "yes", "1", `{"project":"blue"}`, "", sessionB, "n", "", "yes")
	if err != nil {
		t.Fatalf("setup: %v %s", err, output)
	}
	defer func() {
		os.Remove(configPath(dir))
		eventually(t, "isolated process exits", func() bool { return !isRunning(dir) })
	}()
	cfg, err := loadConfig(dir)
	must(t, err)
	equal(t, "Mesh login", cfg.Login, "")
	equal(t, "one subscription", len(cfg.Sources), 1)
	eventually(t, "one standalone wake", func() bool { return len(readQueue(c.dir)) == 1 })
	if strings.Contains(readQueue(c.dir)[0].Message, "Hello") {
		t.Fatal("default disclosed a payload")
	}
	for id := range cfg.Sources {
		// The fixture writes the message before queue exits. Wait for the
		// actual acceptance receipt before testing a normal pause/resume.
		eventually(t, "queue acceptance recorded", func() bool {
			st, err := loadEventState(dir, id)
			return err == nil && st.Sending == nil && st.Hint != nil && st.Hint.Accepted
		})
		var out strings.Builder
		must(t, status(dir, &out))
		if !strings.Contains(out.String(), id) {
			t.Fatal("missing source in status")
		}
		must(t, controlSource(dir, "pause", id, false, io.Discard))
		eventually(t, "listener stopped", func() bool {
			st, err := loadEventState(dir, id)
			return err == nil && st.Listening.IsZero()
		})
		must(t, controlSource(dir, "resume", id, false, io.Discard))
		eventually(t, "resubscribe", func() bool { return streams.Load() >= 2 })
		must(t, controlSource(dir, "remove", id, false, io.Discard))
		if cfg, err = loadConfig(dir); err == nil && len(cfg.Sources) > 0 {
			t.Fatal("removed subscription still active")
		}
		if exists(filepath.Join(dir, "secrets.json")) {
			t.Fatal("anonymous subscription wrote credentials")
		}
	}
}
