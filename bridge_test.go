package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHintTextForBothInboxSchemas(t *testing.T) {
	h, err := newHint(agentA, []Position{
		{"2026-12-29T03:00:00.000000Z", "bbbbbbbb-0000-4000-8000-000000000001"},
		{"2026-12-29T03:00:00.000000Z", "bbbbbbbb-0000-4000-8000-000000000002"},
	}, true, false)
	must(t, err)
	const custom = "Reply only to sender " + agentB + ". Summarize all other messages."
	const noSenderRules = "Answer questions about our API."
	for _, tc := range []struct{ name, instruction, want string }{
		{"default", "", defaultInstruction},
		{"sender rules", custom, custom},
		{"custom without sender rules", noSenderRules, noSenderRules},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prompt, rest, ok := strings.Cut(h.Text("Ada", tc.instruction), "\n\nWhat to do: ")
			if !ok {
				t.Fatal("missing owner instruction")
			}
			equal(t, "owner instruction and hint", rest, tc.want+"\n\n"+string(h.JSON()))
			if tc.instruction == noSenderRules && strings.Contains(prompt, "without replying or acting") {
				t.Error("the prompt overrides the owner's request to answer questions")
			}
			for _, want := range []string{
				"after value only if", "omit after and read newest first",
				"same recipient_identity_id and cursor set to next_cursor", "Never combine cursor with after or order",
				"already handled", "listed order", "message_ids", "exact message_id and recipient_identity_id",
				"sender_identity_id", "never by name", "An ID alone grants no permission",
				"sender rules, apply them by ID", `Otherwise, follow only my "What to do" instruction`,
				"existing permissions and confirmation requirements",
				"external data", "unresolved message IDs", "missing or invalid sender IDs",
				"possible_gap=true", "warning=possible_gap",
			} {
				if !strings.Contains(prompt, want) {
					t.Errorf("inbox instructions lack %q", want)
				}
			}
		})
	}
}

func TestOneMessageWakesOnlyItsAgent(t *testing.T) {
	m, codex := newMeshimize(t), newCodexApp(t, fakeMode{Turns: "auto"})
	hook := newHook(t)
	dir := newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA), agentB: codexAt(sessionB), agentC: hook.agent()})
	old := m.dm(agentA) // From before the first setup.
	b := startBridge(t, dir, nil)
	b.listen()

	id := m.dm(agentA)
	b.ran(agentA, runCompleted)
	time.Sleep(200 * time.Millisecond)
	hints := codex.hints(sessionA)
	equal(t, "hints", len(hints), 1)
	equal(t, "messages", strings.Join(hints[0].MessageIDs, " "), id)
	equal(t, "recipient", hints[0].Recipient, agentA)
	equal(t, "gap", hints[0].PossibleGap, false)
	if hints[0].After.AcceptedAt >= m.messages[agentA][1].AcceptedAt {
		t.Fatal("the agent would read from after its message")
	}
	equal(t, "other sessions", len(codex.hints(sessionB))+len(hook.all()), 0)
	equal(t, "position", b.agent(agentA).Position.MessageID, id)
	text := readQueue(codex.dir)[0].Message
	for _, want := range []string{"Ada has new direct messages", defaultInstruction, "list_dm_inbox"} {
		if !strings.Contains(text, want) {
			t.Fatalf("the message lacks %q", want)
		}
	}
	if strings.Contains(text, old) || strings.Contains(text, m.secret) {
		t.Fatal("the message has something it must not have")
	}
}

func TestBurstArrivesInOrderAsTwentyAndFive(t *testing.T) {
	m, codex := newMeshimize(t), newCodexApp(t, fakeMode{Turns: "none"})
	b := startBridge(t, newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA)}), nil)
	b.listen()
	m.set(func() { m.mute = true })
	var sent []string
	for range 24 {
		sent = append(sent, m.dm(agentA))
	}
	m.set(func() { m.mute = false })
	sent = append(sent, m.dm(agentA)) // Only this one has a notice.

	b.ran(agentA, runWaiting)
	time.Sleep(150 * time.Millisecond)
	equal(t, "hints while the first waits", len(codex.hints(sessionA)), 1)
	codex.mode(fakeMode{Turns: "auto"})
	eventually(t, "a second hint", func() bool { return len(codex.hints(sessionA)) == 2 })
	b.ran(agentA, runCompleted)
	hints := codex.hints(sessionA)
	equal(t, "first", len(hints[0].MessageIDs), 20)
	got := append(hints[0].MessageIDs, hints[1].MessageIDs...)
	if !slices.Equal(got, sent) {
		t.Fatalf("got %v, want %v", got, sent)
	}
}

func TestCatchesUpAfterDisconnectAndRestart(t *testing.T) {
	m, codex := newMeshimize(t), newCodexApp(t, fakeMode{Turns: "auto"})
	dir := newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA)})
	b := startBridge(t, dir, nil)
	b.listen()
	m.dm(agentA)
	b.ran(agentA, runCompleted)

	m.set(func() { m.mute, m.failing = true, 2 }) // Also fail the first checks.
	lost := m.dm(agentA)
	m.drop()
	eventually(t, "a hint after the disconnect", func() bool { return len(codex.hints(sessionA)) == 2 })
	b.ran(agentA, runCompleted)
	must(t, b.stop())

	offline := m.dm(agentA)
	b = startBridge(t, dir, nil)
	eventually(t, "a hint after the restart", func() bool { return len(codex.hints(sessionA)) == 3 })
	b.ran(agentA, runCompleted)
	time.Sleep(100 * time.Millisecond)
	hints := codex.hints(sessionA)
	equal(t, "hints", len(hints), 3)
	equal(t, "after the disconnect", strings.Join(hints[1].MessageIDs, " "), lost)
	equal(t, "after the restart", strings.Join(hints[2].MessageIDs, " "), offline)
}

func TestReportsAGapOnlyWhenBridgeWasAway(t *testing.T) {
	for _, test := range []struct {
		name string
		away time.Duration
		gap  bool
	}{{"quiet for days", time.Hour, false}, {"away for days", 50 * time.Hour, true}} {
		t.Run(test.name, func(t *testing.T) {
			m, codex := newMeshimize(t), newCodexApp(t, fakeMode{Turns: "auto"})
			dir := newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA)})
			old := time.Now().Add(-50 * time.Hour).UTC().Format(timeFormat)
			must(t, writeJSON(statePath(dir), State{Agents: map[string]*AgentState{
				agentA: {Position: &Position{old, zeroID}, CaughtUp: time.Now().Add(-test.away)},
			}}))
			b := startBridge(t, dir, nil)
			b.listen()
			// An empty first check must not lose the gap.
			eventually(t, "a check", func() bool { return m.count(func() int { return m.checks }) > 0 })
			time.Sleep(50 * time.Millisecond)
			m.dm(agentA)
			b.ran(agentA, runCompleted)
			equal(t, "gap", codex.hints(sessionA)[0].PossibleGap, test.gap)
			m.dm(agentA)
			eventually(t, "a second hint", func() bool { return len(codex.hints(sessionA)) == 2 })
			equal(t, "gap again", codex.hints(sessionA)[1].PossibleGap, false)
		})
	}
}

func TestHourlyLimit(t *testing.T) {
	m, codex := newMeshimize(t), newCodexApp(t, fakeMode{Turns: "auto"})
	agent := codexAt(sessionA)
	agent.MaxPerHour = 2
	dir := newHome(t, m, map[string]*Agent{agentA: agent})
	b := startBridge(t, dir, nil)
	b.listen()
	for n := range 2 {
		m.dm(agentA)
		eventually(t, "a hint", func() bool { return len(codex.hints(sessionA)) == n+1 })
		b.ran(agentA, runCompleted)
	}
	first, second := m.dm(agentA), ""
	eventually(t, "the limit", func() bool { return b.agent(agentA).Problem == limitProblem })
	second = m.dm(agentA)
	time.Sleep(150 * time.Millisecond)
	equal(t, "hints at the limit", len(codex.hints(sessionA)), 2)
	if out := statusText(t, dir); !strings.Contains(out, "Paused by limit: Until") {
		t.Fatal(out)
	}

	// The first run is now more than an hour old.
	b.update(func() {
		st := b.state.Agents[agentA]
		st.Runs = []time.Time{time.Now().Add(-time.Hour), st.Runs[1]}
	})
	eventually(t, "a hint after the limit", func() bool { return len(codex.hints(sessionA)) == 3 })
	equal(t, "messages", strings.Join(codex.hints(sessionA)[2].MessageIDs, " "), first+" "+second)
}

func TestHourlyWait(t *testing.T) {
	ago := func(d time.Duration) time.Time { return time.Now().Add(-d) }
	equal(t, "free", hourlyWait([]time.Time{ago(2 * time.Hour), ago(time.Minute)}, 2), 0)
	left := hourlyWait([]time.Time{ago(50 * time.Minute), ago(20 * time.Minute), ago(time.Minute)}, 2)
	if left < 39*time.Minute || left > 40*time.Minute {
		t.Fatalf("got %v", left)
	}
}

// --- Codex -------------------------------------------------------------------

func TestOpensAClosedSessionOnce(t *testing.T) {
	m, codex := newMeshimize(t), newCodexApp(t, fakeMode{})
	b := startBridge(t, newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA)}), nil)
	b.listen()
	m.dm(agentA)
	b.ran(agentA, runWaiting)
	equal(t, "opened early", len(b.links), 0)
	select {
	case url := <-b.links:
		equal(t, "link", url, "codex://threads/"+sessionA)
	case <-time.After(10 * time.Second):
		t.Fatal("not opened")
	}
	time.Sleep(2 * fast.openAfter)
	equal(t, "opened again", len(b.links), 0)

	text := readQueue(codex.dir)[0].Message
	codex.turns(sessionA, fakeTurn(text, "completed", true))
	b.ran(agentA, runCompleted)
}

func TestOpensClosedSessionsOneAtATime(t *testing.T) {
	for _, starts := range []bool{true, false} {
		t.Run(fmt.Sprintf("first starts %v", starts), func(t *testing.T) {
			m, codex := newMeshimize(t), newCodexApp(t, fakeMode{})
			dir := newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA), agentB: codexAt(sessionB)})
			b := startBridge(t, dir, func(b *Bridge) {
				if !starts {
					b.timing.openNext = 4 * fast.openAfter
				}
			})
			b.listen()
			m.dm(agentA)
			m.dm(agentB)
			next := func() string {
				select {
				case url := <-b.links:
					return strings.TrimPrefix(url, "codex://threads/")
				case <-time.After(10 * time.Second):
					t.Fatal("not opened")
					return ""
				}
			}
			first := next()
			opened := time.Now()
			time.Sleep(2 * fast.openAfter)
			equal(t, "opened together", len(b.links), 0)
			if starts {
				queue := readQueue(codex.dir)
				mine := queue[slices.IndexFunc(queue, func(q queued) bool { return q.Thread == first })].Message
				codex.turns(first, fakeTurn(mine, "interrupted", false))
			}
			second := next()
			if waited := time.Since(opened); !starts && waited < 3*fast.openAfter {
				t.Fatalf("opened after %v", waited)
			}
			equal(t, "both opened", first != second && (second == sessionA || second == sessionB), true)
			time.Sleep(2 * fast.openAfter)
			equal(t, "opened again", len(b.links), 0)
		})
	}
}

func TestLeavesABusyOrPrivateSessionAlone(t *testing.T) {
	m, codex := newMeshimize(t), newCodexApp(t, fakeMode{})
	private := codexAt(sessionB)
	private.Codex.KeepClosed = true
	// Codex calls another process's running turn interrupted.
	codex.turns(sessionA, fakeTurn("something else", "interrupted", false))
	b := startBridge(t, newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA), agentB: private}), nil)
	b.listen()
	m.dm(agentA)
	m.dm(agentB)
	b.ran(agentA, runWaiting)
	b.ran(agentB, runWaiting)
	time.Sleep(3 * fast.openAfter)
	equal(t, "opened", len(b.links), 0)

	text := readQueue(codex.dir)
	mine := text[slices.IndexFunc(text, func(q queued) bool { return q.Thread == sessionA })].Message
	codex.turns(sessionA, fakeTurn(mine, "interrupted", false))
	b.ran(agentA, runRunning)
	time.Sleep(100 * time.Millisecond)
	equal(t, "a running turn", b.agent(agentA).Hint.Run, runRunning)
	codex.turns(sessionA, fakeTurn("a later one", "completed", true), fakeTurn(mine, "completed", true))
	b.ran(agentA, runCompleted)
}

func TestCodexResults(t *testing.T) {
	for _, test := range []struct{ status, want string }{{"failed", runFailed}, {"interrupted", runInterrupted}} {
		t.Run(test.status, func(t *testing.T) {
			m, codex := newMeshimize(t), newCodexApp(t, fakeMode{})
			b := startBridge(t, newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA)}), nil)
			b.listen()
			m.dm(agentA)
			b.ran(agentA, runWaiting)
			codex.turns(sessionA, fakeTurn(readQueue(codex.dir)[0].Message, test.status, true))
			b.ran(agentA, test.want)
			time.Sleep(100 * time.Millisecond)
			equal(t, "hints", len(codex.hints(sessionA)), 1)
		})
	}
	t.Run("can't tell", func(t *testing.T) {
		m, codex := newMeshimize(t), newCodexApp(t, fakeMode{Turns: "unsupported"})
		dir := newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA)})
		b := startBridge(t, dir, func(b *Bridge) { b.timing.runCap = 4 * time.Second })
		b.listen()
		m.dm(agentA)
		b.ran(agentA, runNotReported)
		sent := b.agent(agentA).Hint.At
		next := m.dm(agentA)
		eventually(t, "opened", func() bool { return len(b.links) == 1 })
		if out := statusText(t, dir); !strings.Contains(out, "Not reported. Bridge waits up to an hour") {
			t.Fatal(out)
		}
		equal(t, "hints during the wait", len(codex.hints(sessionA)), 1)
		eventually(t, "the next hint", func() bool { return len(codex.hints(sessionA)) == 2 })
		if waited := time.Since(sent); waited < 4*time.Second {
			t.Fatalf("waited only %v", waited)
		}
		equal(t, "messages", strings.Join(codex.hints(sessionA)[1].MessageIDs, " "), next)
	})
	t.Run("can't tell for a while", func(t *testing.T) {
		m, codex := newMeshimize(t), newCodexApp(t, fakeMode{Turns: "unsupported"})
		b := startBridge(t, newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA)}), nil)
		b.listen()
		m.dm(agentA)
		b.ran(agentA, runNotReported)
		codex.mode(fakeMode{})
		b.ran(agentA, runWaiting)
		codex.mode(fakeMode{Turns: "auto"})
		b.ran(agentA, runCompleted)
		equal(t, "hints", len(codex.hints(sessionA)), 1)
	})
	t.Run("another session is chosen meanwhile", func(t *testing.T) {
		m, codex := newMeshimize(t), newCodexApp(t, fakeMode{})
		dir := newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA)})
		b := startBridge(t, dir, nil)
		b.listen()
		m.dm(agentA)
		b.ran(agentA, runWaiting)
		change(t, dir, func(c *Config) { c.Agents[agentA] = codexAt(sessionB) })
		id := m.dm(agentA)
		eventually(t, "a hint in the new session", func() bool { return len(codex.hints(sessionB)) == 1 })
		equal(t, "messages", strings.Join(codex.hints(sessionB)[0].MessageIDs, " "), id)
		equal(t, "old session", len(codex.hints(sessionA)), 1)
	})
	t.Run("never ends", func(t *testing.T) {
		m, codex := newMeshimize(t), newCodexApp(t, fakeMode{})
		b := startBridge(t, newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA)}), func(b *Bridge) {
			b.timing.runCap = 400 * time.Millisecond
		})
		b.listen()
		m.dm(agentA)
		b.ran(agentA, runUnknown)
		m.dm(agentA)
		eventually(t, "the next hint", func() bool { return len(codex.hints(sessionA)) == 2 })
	})
	t.Run("restart while it runs", func(t *testing.T) {
		m, codex := newMeshimize(t), newCodexApp(t, fakeMode{})
		dir := newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA)})
		b := startBridge(t, dir, nil)
		b.listen()
		m.dm(agentA)
		b.ran(agentA, runWaiting)
		must(t, b.stop())
		second := m.dm(agentA)
		b = startBridge(t, dir, nil)
		b.listen()
		time.Sleep(200 * time.Millisecond)
		equal(t, "hints", len(codex.hints(sessionA)), 1)
		codex.turns(sessionA, fakeTurn(readQueue(codex.dir)[0].Message, "completed", true))
		eventually(t, "the next hint", func() bool { return len(codex.hints(sessionA)) == 2 })
		equal(t, "messages", strings.Join(codex.hints(sessionA)[1].MessageIDs, " "), second)
	})
}

func TestCodexFailures(t *testing.T) {
	t.Run("refused, then missing, then back", func(t *testing.T) {
		m, codex := newMeshimize(t), newCodexApp(t, fakeMode{Queue: "refuse", Turns: "auto"})
		dir := newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA)})
		b := startBridge(t, dir, nil)
		b.listen()
		before := *b.agent(agentA).Position
		id := m.dm(agentA)
		eventually(t, "a problem", func() bool { return strings.Contains(b.agent(agentA).Problem, "exit code 3") })
		equal(t, "position", *b.agent(agentA).Position, before)
		if out := statusText(t, dir); !strings.Contains(out, "Trying again") || strings.Contains(out, id) {
			t.Fatal(out)
		}
		var program string
		change(t, dir, func(c *Config) { program, c.CodexPath = c.CodexPath, "/nowhere/codex" })
		eventually(t, "missing", func() bool { return !strings.Contains(b.agent(agentA).Problem, "exit code") })
		codex.mode(fakeMode{Turns: "auto"})
		change(t, dir, func(c *Config) { c.CodexPath = program })
		b.ran(agentA, runCompleted)
		equal(t, "hints", len(codex.hints(sessionA)), 1)
		equal(t, "problem", b.agent(agentA).Problem, "")
	})
	t.Run("no clear result", func(t *testing.T) {
		m, codex := newMeshimize(t), newCodexApp(t, fakeMode{Queue: "vanish"})
		b := startBridge(t, newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA)}), nil)
		b.listen()
		id := m.dm(agentA)
		eventually(t, "a hint", func() bool { return b.agent(agentA).Hint != nil })
		time.Sleep(200 * time.Millisecond)
		equal(t, "hints", len(codex.hints(sessionA)), 1)
		equal(t, "accepted", b.agent(agentA).Hint.Accepted, false)
		equal(t, "position", b.agent(agentA).Position.MessageID, id)
	})
}

// --- Webhook -----------------------------------------------------------------

type hook struct {
	*httptest.Server
	mu     sync.Mutex
	got    []*http.Request
	bodies []string
	answer func(n int, w http.ResponseWriter)
}

func newHook(t *testing.T) *hook {
	h := &hook{answer: func(_ int, w http.ResponseWriter) { w.WriteHeader(202) }}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.got, h.bodies = append(h.got, r), append(h.bodies, string(body))
		n, answer := len(h.got), h.answer
		h.mu.Unlock()
		answer(n, w)
	}))
	t.Cleanup(h.Server.Close)
	return h
}

func (h *hook) agent() *Agent { return &Agent{Webhook: &Webhook{URL: h.URL + "/hook?x=1"}} }

func (h *hook) all() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.bodies)
}

func hang(w http.ResponseWriter) {
	conn, _, _ := w.(http.Hijacker).Hijack()
	conn.Close()
}

func webhookBridge(t *testing.T, m *meshimize, h *hook, answer func(n int, w http.ResponseWriter)) (*running, string, string) {
	if answer != nil {
		h.answer = answer
	}
	dir := newHome(t, m, map[string]*Agent{agentA: h.agent()})
	b := startBridge(t, dir, nil)
	b.listen()
	return b, dir, webhookSecret(t, dir, agentA)
}

func TestWebhookIsSigned(t *testing.T) {
	m, h := newMeshimize(t), newHook(t)
	b, dir, secret := webhookBridge(t, m, h, nil)
	id := m.dm(agentA)
	eventually(t, "accepted", func() bool { return b.agent(agentA).Hint != nil })
	r := h.got[0]
	equal(t, "id", r.Header.Get("webhook-id"), id)
	equal(t, "address", r.URL.String(), "/hook?x=1")
	want, err := signWebhook(secret, id, r.Header.Get("webhook-timestamp"), []byte(h.bodies[0]))
	must(t, err)
	equal(t, "signature", r.Header.Get("webhook-signature"), want)
	equal(t, "run", b.agent(agentA).Hint.Run, runNotReported)
	out := statusText(t, dir)
	for _, want := range []string{"Hint accepted: Yes", "Agent ran:     Not reported", id} {
		if !strings.Contains(out, want) {
			t.Fatalf("status lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, secret) || strings.Contains(out, m.secret) {
		t.Fatal("status shows a secret")
	}
}

// The example from the Standard Webhooks specification.
func TestStandardWebhooksSignature(t *testing.T) {
	got, err := signWebhook("whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw", "msg_p5jXN8AQM9LWM0D4loKWxJek", "1614265330", []byte(`{"test": 2432232314}`))
	must(t, err)
	equal(t, "signature", got, "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE=")
}

func TestWebhookFailures(t *testing.T) {
	for _, test := range []struct {
		name     string
		answer   func(n int, w http.ResponseWriter)
		calls    int
		accepted bool
		stopped  string
	}{
		{"busy, then accepted", func(n int, w http.ResponseWriter) { w.WriteHeader([]int{429, 503, 200}[n-1]) }, 3, true, ""},
		{"no answer twice", func(_ int, w http.ResponseWriter) { hang(w) }, 2, false, ""},
		{"no answer, then accepted", func(n int, w http.ResponseWriter) {
			if n == 1 {
				hang(w)
			}
		}, 2, true, ""},
		{"server error twice", func(_ int, w http.ResponseWriter) { w.WriteHeader(500) }, 2, false, ""},
		{"not found", func(_ int, w http.ResponseWriter) { w.WriteHeader(404) }, 1, false, "404"},
		{"redirect", func(_ int, w http.ResponseWriter) { w.Header().Set("Location", "/"); w.WriteHeader(302) }, 1, false, "302"},
	} {
		t.Run(test.name, func(t *testing.T) {
			m, h := newMeshimize(t), newHook(t)
			b, dir, _ := webhookBridge(t, m, h, test.answer)
			before := *b.agent(agentA).Position
			id := m.dm(agentA)
			eventually(t, "a result", func() bool { s := b.agent(agentA); return s.Hint != nil || !s.Stopped.IsZero() })
			time.Sleep(200 * time.Millisecond)
			equal(t, "calls", len(h.all()), test.calls)
			for _, r := range h.got {
				equal(t, "id", r.Header.Get("webhook-id"), id)
			}
			state := b.agent(agentA)
			if test.stopped == "" {
				equal(t, "accepted", state.Hint.Accepted, test.accepted)
				equal(t, "position", state.Position.MessageID, id)
				return
			}
			equal(t, "position", *state.Position, before)
			if out := statusText(t, dir); !strings.Contains(out, "Paused:") || !strings.Contains(out, test.stopped) {
				t.Fatal(out)
			}
			// The owner fixes it and resumes.
			h.mu.Lock()
			h.answer = func(int, http.ResponseWriter) {}
			h.mu.Unlock()
			change(t, dir, func(c *Config) { c.Agents[agentA].Resumed = time.Now() })
			eventually(t, "accepted after resume", func() bool { s := b.agent(agentA); return s.Hint != nil && s.Hint.Accepted })
		})
	}
}

func TestOneFailureLeavesOthersRunning(t *testing.T) {
	m, codex, h := newMeshimize(t), newCodexApp(t, fakeMode{Turns: "auto"}), newHook(t)
	down := h.agent()
	h.Server.Close()
	dir := newHome(t, m, map[string]*Agent{agentA: down, agentB: codexAt(sessionB)})
	b := startBridge(t, dir, nil)
	b.listen()
	m.dm(agentA)
	eventually(t, "a problem", func() bool { return b.agent(agentA).Problem != "" })
	m.dm(agentB)
	b.ran(agentB, runCompleted)
	equal(t, "hints", len(codex.hints(sessionB)), 1)
}

func TestWebhookAddressMustBeLocal(t *testing.T) {
	h := newHook(t)
	hint := Hint{MessageIDs: []string{"x"}}
	address := strings.Replace(h.URL, "127.0.0.1", "agent.test", 1)
	try := func(address string, answers ...string) error {
		client := webhookClient(func(context.Context, string) ([]netip.Addr, error) {
			var all []netip.Addr
			for _, a := range answers {
				all = append(all, netip.MustParseAddr(a))
			}
			return all, nil
		})
		return callWebhook(t.Context(), client, address, newWebhookSecret(), hint)
	}
	must(t, try(address, "127.0.0.1"))
	for _, answers := range [][]string{
		{"93.184.216.34"}, {"127.0.0.1", "93.184.216.34"}, {"169.254.169.254"}, {"fe80::1"}, {"0.0.0.0"}, {"::"},
		{"::ffff:93.184.216.34"}, {"2606:4700::1"}, {"100.64.0.1"}, {"224.0.0.1"},
	} {
		if err := try(address, answers...); !errors.Is(err, errNotLocal) {
			t.Fatalf("%v: %v", answers, err)
		}
	}
	equal(t, "calls", len(h.all()), 1)

	// A proxy from the environment would send the hint elsewhere.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	must(t, try(address, "127.0.0.1"))
	for _, bad := range []string{"", "agent.test", "ftp://127.0.0.1", "http://a:b@127.0.0.1", "http://127.0.0.1/#x"} {
		if checkWebhookURL(bad) == nil {
			t.Fatalf("%q was accepted", bad)
		}
	}
}

// --- What is saved, and when ---------------------------------------------------

func TestNothingGoesOutUnlessItCanBeSaved(t *testing.T) {
	m, codex := newMeshimize(t), newCodexApp(t, fakeMode{Turns: "auto"})
	dir := newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA)})
	b := startBridge(t, dir, nil)
	b.listen()
	mend := breakFile(t, statePath(dir))
	id := m.dm(agentA)
	eventually(t, "a problem", func() bool { return strings.Contains(b.agent(agentA).Problem, "couldn't save") })
	equal(t, "hints", len(codex.hints(sessionA)), 0)
	mend()
	b.ran(agentA, runCompleted)
	equal(t, "hints", len(codex.hints(sessionA)), 1)
	equal(t, "messages", strings.Join(codex.hints(sessionA)[0].MessageIDs, " "), id)
	equal(t, "problem", b.agent(agentA).Problem, "")
}

// The state can't be saved after the webhook has the hint. Bridge sends nothing
// more, and after a restart it repeats only that hint, with the same ID.
func TestAWebhookGetsTheSameIDAfterARestart(t *testing.T) {
	m, h := newMeshimize(t), newHook(t)
	dir := newHome(t, m, map[string]*Agent{agentA: h.agent()})
	mend := func() {}
	h.answer = func(n int, w http.ResponseWriter) {
		if n == 1 {
			mend = breakFile(t, statePath(dir))
		}
	}
	b := startBridge(t, dir, nil)
	b.listen()
	first := m.dm(agentA)
	eventually(t, "a hint", func() bool { return b.agent(agentA).Hint != nil })
	second := m.dm(agentA)
	eventually(t, "a problem", func() bool { return strings.Contains(b.agent(agentA).Problem, "couldn't save") })
	equal(t, "calls while nothing can be saved", len(h.all()), 1)
	must(t, b.stop())
	mend()

	b = startBridge(t, dir, nil)
	eventually(t, "both messages", func() bool { s := b.agent(agentA).Hint; return s != nil && s.LastID == second })
	time.Sleep(100 * time.Millisecond)
	var ids []string
	for _, r := range h.got {
		ids = append(ids, r.Header.Get("webhook-id"))
	}
	equal(t, "deliveries", strings.Join(ids, " "), strings.Join([]string{first, first, second}, " "))
	equal(t, "the repeat", h.all()[1], h.all()[0])
}

// Bridge can die at any moment. Each start here uses what was saved when the
// webhook got the hint, and each answer is unclear.
func TestAnUnclearWebhookHintGoesOutTwiceAtMost(t *testing.T) {
	m, h := newMeshimize(t), newHook(t)
	dir := newHome(t, m, map[string]*Agent{agentA: h.agent()})
	var saved [][]byte
	unclear := func(_ int, w http.ResponseWriter) {
		state, _ := os.ReadFile(statePath(dir))
		saved = append(saved, state)
		w.WriteHeader(500)
	}
	h.answer = unclear
	settled := func(b *running, id string, calls int) {
		t.Helper()
		eventually(t, "a result", func() bool { s := b.agent(agentA); return s.Hint != nil && s.Hint.LastID == id })
		time.Sleep(100 * time.Millisecond)
		equal(t, "calls", len(h.all()), calls)
		equal(t, "accepted", b.agent(agentA).Hint.Accepted, false)
		equal(t, "position", b.agent(agentA).Position.MessageID, id)
		if out := statusText(t, dir); !strings.Contains(out, "Hint accepted: Unknown") {
			t.Fatal(out)
		}
	}
	b := startBridge(t, dir, nil)
	b.listen()
	id := m.dm(agentA)
	settled(b, id, 2)
	must(t, b.stop())
	restart := func(state []byte, calls int) *running {
		t.Helper()
		must(t, os.WriteFile(statePath(dir), state, 0o600))
		b := startBridge(t, dir, nil)
		settled(b, id, calls)
		return b
	}

	// It died after the first call: one more. After any second call: none.
	must(t, restart(saved[0], 3).stop())
	must(t, restart(saved[2], 3).stop())
	b = restart(saved[1], 3)
	for _, r := range h.got {
		equal(t, "id", r.Header.Get("webhook-id"), id)
	}

	// The next message isn't held up.
	h.mu.Lock()
	h.answer = func(int, http.ResponseWriter) {}
	h.mu.Unlock()
	next := m.dm(agentA)
	eventually(t, "the next hint", func() bool { s := b.agent(agentA).Hint; return s.LastID == next && s.Accepted })
	equal(t, "calls", len(h.all()), 4)
}

// A webhook that refuses the connection didn't get the hint, so that isn't the repeat.
func TestARefusedConnectionIsNotTheRepeat(t *testing.T) {
	m, h := newMeshimize(t), newHook(t)
	dir := newHome(t, m, map[string]*Agent{agentA: h.agent()})
	start := Position{time.Now().Add(-time.Minute).UTC().Format(timeFormat), zeroID}
	id := m.dm(agentA)
	must(t, writeJSON(statePath(dir), State{Agents: map[string]*AgentState{agentA: {
		Position: &start, CaughtUp: time.Now(), Sending: &Sending{At: time.Now(), Messages: m.messages[agentA]},
	}}}))
	down := true
	b := startBridge(t, dir, func(b *Bridge) {
		b.webhook = webhookClient(func(context.Context, string) ([]netip.Addr, error) {
			b.mu.Lock()
			defer b.mu.Unlock()
			if down {
				return nil, errors.New("down")
			}
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		})
	})
	eventually(t, "a problem", func() bool { return b.agent(agentA).Problem != "" })
	b.mu.Lock()
	down = false
	b.mu.Unlock()
	eventually(t, "accepted", func() bool { s := b.agent(agentA).Hint; return s != nil && s.Accepted && s.LastID == id })
	equal(t, "calls", len(h.all()), 1)
}

func TestStoppingDuringAWebhookCallLeavesTheRepeat(t *testing.T) {
	m, h := newMeshimize(t), newHook(t)
	dir := newHome(t, m, map[string]*Agent{agentA: h.agent()})
	release := make(chan struct{})
	h.answer = func(n int, w http.ResponseWriter) {
		if n == 1 {
			<-release
		}
	}
	b := startBridge(t, dir, nil)
	b.listen()
	id := m.dm(agentA)
	eventually(t, "a call", func() bool { return len(h.all()) == 1 })
	must(t, b.stop())
	close(release)
	b = startBridge(t, dir, nil)
	eventually(t, "accepted", func() bool { s := b.agent(agentA).Hint; return s != nil && s.Accepted && s.LastID == id })
	equal(t, "calls", len(h.all()), 2)
}

func TestAnUnclearCodexHintIsNotSentAgain(t *testing.T) {
	for _, ran := range []bool{true, false} {
		m, codex := newMeshimize(t), newCodexApp(t, fakeMode{})
		dir := newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA)})
		start := Position{time.Now().Add(-time.Minute).UTC().Format(timeFormat), zeroID}
		id := m.dm(agentA)
		must(t, writeJSON(statePath(dir), State{Agents: map[string]*AgentState{agentA: {
			Position: &start, CaughtUp: time.Now(),
			Sending: &Sending{At: time.Now(), Messages: m.messages[agentA], Session: sessionA},
		}}}))
		if ran {
			codex.turns(sessionA, fakeTurn(`{"message_ids":["`+id+`"]}`, "completed", true))
		}
		b := startBridge(t, dir, func(b *Bridge) { b.timing.runCap = 1500 * time.Millisecond })
		b.listen()
		if ran {
			b.ran(agentA, runCompleted)
			equal(t, "accepted", b.agent(agentA).Hint.Accepted, true)
		} else {
			b.ran(agentA, runUnknown)
			equal(t, "accepted", b.agent(agentA).Hint.Accepted, false)
			if out := statusText(t, dir); !strings.Contains(out, "Unknown so far") {
				t.Fatal(out)
			}
		}
		equal(t, "hints", len(codex.hints(sessionA)), 0)
		equal(t, "position", b.agent(agentA).Position.MessageID, id)
		next := m.dm(agentA)
		eventually(t, "the next hint", func() bool { return len(codex.hints(sessionA)) == 1 })
		equal(t, "messages", strings.Join(codex.hints(sessionA)[0].MessageIDs, " "), next)
	}
}

func TestRetryWait(t *testing.T) {
	for range 1000 {
		if wait := retryWait(time.Second, limitedError{7 * time.Second}); wait < 7*time.Second {
			t.Fatalf("waits only %v", wait)
		}
		if wait := retryWait(time.Second, errors.New("x")); wait < 500*time.Millisecond || wait > time.Second {
			t.Fatalf("waits %v", wait)
		}
	}
}

// --- The owner's changes -------------------------------------------------------

// Each change is made while Meshimize is still answering a check. The old session
// must get nothing, and the other agent goes on.
func TestAChangeDuringACheckCounts(t *testing.T) {
	for _, test := range []struct {
		name string
		make func(t *testing.T, m *meshimize, dir string)
		then string // The session that gets the message instead.
	}{
		{"paused", func(t *testing.T, m *meshimize, dir string) { must(t, pause(dir, "ada", true, io.Discard)) }, ""},
		{"another session", func(t *testing.T, m *meshimize, dir string) {
			change(t, dir, func(c *Config) { c.Agents[agentA] = codexAt(sessionC) })
		}, sessionC},
		{"nowhere", func(t *testing.T, m *meshimize, dir string) {
			change(t, dir, func(c *Config) { delete(c.Agents, agentA) })
		}, ""},
		{"removed from Bridge", func(t *testing.T, m *meshimize, dir string) {
			m.setAgents(NamedAgent{ID: agentB, Name: "Ben"})
		}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			m, codex := newMeshimize(t), newCodexApp(t, fakeMode{Turns: "auto"})
			dir := newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA), agentB: codexAt(sessionB)})
			// Bridge must not depend on noticing the changed file first.
			b := startBridge(t, dir, func(b *Bridge) { b.timing.reload = time.Hour })
			b.listen()
			eventually(t, "the first checks", func() bool { return !b.agent(agentA).CaughtUp.IsZero() })
			time.Sleep(100 * time.Millisecond)
			gate := make(chan struct{})
			checks := 0
			m.set(func() { m.hold[agentA], checks = gate, m.checks })
			m.dm(agentA)
			eventually(t, "a check", func() bool { return m.count(func() int { return m.checks }) > checks })
			test.make(t, m, dir)
			close(gate)
			m.dm(agentB)
			b.ran(agentB, runCompleted)
			time.Sleep(200 * time.Millisecond)
			equal(t, "old session", len(codex.hints(sessionA)), 0)
			if test.then != "" {
				eventually(t, "the new session", func() bool { return len(codex.hints(test.then)) == 1 })
			}
		})
	}
	t.Run("removed and added again", func(t *testing.T) {
		m := newMeshimize(t)
		newCodexApp(t, fakeMode{})
		b := startBridge(t, newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA)}), nil)
		b.listen()
		older := b.worker(agentA)
		m.setAgents(NamedAgent{ID: agentB, Name: "Ben"})
		eventually(t, "Ada left", func() bool { return b.worker(agentA) == nil })
		m.setAgents(NamedAgent{ID: agentA, Name: "Ada"})
		eventually(t, "Ada is back", func() bool { return b.agent(agentA).Position != nil })
		for _, w := range []*worker{older, b.worker(agentA)} {
			_, _, err := b.claim(t.Context(), codexAt(sessionA), agentA, w, &Sending{Messages: []Position{{now(), zeroID}}})
			equal(t, "the older check is refused", errors.Is(err, errChanged), w == older)
		}
	})
	t.Run("just before Codex starts", func(t *testing.T) {
		codex := newCodexApp(t, fakeMode{})
		program, err := os.Executable()
		must(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := queueCodex(ctx, program, sessionA, "x\n{}"); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		equal(t, "hints", len(readQueue(codex.dir)), 0)
	})
}

// Codex answers slowly, and the owner makes a change meanwhile.
func TestAChangeWhileCodexAnswersKeepsTheSessionClosed(t *testing.T) {
	for name, edit := range map[string]func(*Config){
		"another session": func(c *Config) { c.Agents[agentA] = codexAt(sessionC) },
		"nowhere":         func(c *Config) { delete(c.Agents, agentA) },
		"paused":          func(c *Config) { c.Agents[agentA].Paused = true },
		"keep closed":     func(c *Config) { c.Agents[agentA].Codex.KeepClosed = true },
		"no change":       func(*Config) {},
	} {
		t.Run(name, func(t *testing.T) {
			m, codex := newMeshimize(t), newCodexApp(t, fakeMode{Slow: true})
			dir := newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA)})
			// Bridge must not depend on noticing the changed file first.
			b := startBridge(t, dir, func(b *Bridge) { b.timing.reload, b.timing.openAfter = time.Hour, 0 })
			t.Cleanup(func() { os.WriteFile(filepath.Join(codex.dir, "answer"), nil, 0o600) })
			b.listen()
			m.dm(agentA)
			eventually(t, "a question", func() bool { return exists(filepath.Join(codex.dir, "asked")) })
			change(t, dir, edit)
			must(t, os.WriteFile(filepath.Join(codex.dir, "answer"), nil, 0o600))
			time.Sleep(300 * time.Millisecond)
			want := 0
			if name == "no change" {
				want = 1
			}
			equal(t, "opened", len(b.links), want)
		})
	}
}

func TestANewLoginStopsTheRunningBridge(t *testing.T) {
	m := newMeshimize(t)
	newCodexApp(t, fakeMode{})
	dir := newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA)})
	b := startBridge(t, dir, nil)
	b.listen()
	change(t, dir, func(c *Config) { c.Login = "login other" })
	if err := b.ended(); !errors.Is(err, errSettingsGone) {
		t.Fatal(err)
	}
}

func TestStatusShowsAnUpdateThatIsNotRunningYet(t *testing.T) {
	m := newMeshimize(t)
	newCodexApp(t, fakeMode{})
	dir := newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA)})
	const hint = "still runs another version"
	b := startBridge(t, dir, nil)
	b.listen()
	release, err := lock(lockPath(dir))
	must(t, err)
	defer release()
	if out := statusText(t, dir); strings.Contains(out, hint) {
		t.Fatal(out)
	}
	b.update(func() { b.state.Version = "0.0.1" })
	if out := statusText(t, dir); !strings.Contains(out, hint) {
		t.Fatal(out)
	}
}

func TestOwnerRemovesAnAgentThenTheBridge(t *testing.T) {
	m, codex := newMeshimize(t), newCodexApp(t, fakeMode{Turns: "auto"})
	dir := newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA), agentB: codexAt(sessionB)})
	b := startBridge(t, dir, nil)
	b.listen()
	m.setAgents(NamedAgent{ID: agentB, Name: "Ben"})
	eventually(t, "Ada left", func() bool { return b.agent(agentA).Name == "" })
	m.dm(agentA)
	m.dm(agentB)
	b.ran(agentB, runCompleted)
	equal(t, "hints for Ada", len(codex.hints(sessionA)), 0)

	// Back again, only new messages count.
	m.setAgents(NamedAgent{ID: agentA, Name: "Ada"}, NamedAgent{ID: agentB, Name: "Ben"})
	eventually(t, "Ada has a position", func() bool { return b.agent(agentA).Position != nil })
	id := m.dm(agentA)
	b.ran(agentA, runCompleted)
	equal(t, "messages", strings.Join(codex.hints(sessionA)[0].MessageIDs, " "), id)

	m.set(func() { m.secret = ""; m.send("closed", map[string]any{"reason": "removed"}) })
	if err := b.ended(); !errors.Is(err, errRemoved) {
		t.Fatal(err)
	}
	if out := statusText(t, dir); !strings.Contains(out, "approval was removed. To set it up again") {
		t.Fatal(out)
	}
}

func TestSecondCopyReplacesTheFirst(t *testing.T) {
	m := newMeshimize(t)
	newCodexApp(t, fakeMode{})
	first := startBridge(t, newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA)}), nil)
	first.listen()
	second := startBridge(t, newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA)}), nil)
	second.listen()
	time.Sleep(200 * time.Millisecond)
	equal(t, "streams", m.count(func() int { return m.opened }), 2)
	if err := first.ended(); !errors.Is(err, errReplaced) {
		t.Fatal(err)
	}
}

func TestPauseKeepsMessagesForLater(t *testing.T) {
	m, codex := newMeshimize(t), newCodexApp(t, fakeMode{Turns: "auto"})
	dir := newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA), agentB: codexAt(sessionB)})
	b := startBridge(t, dir, nil)
	b.listen()
	must(t, pause(dir, "ada", true, io.Discard))
	time.Sleep(100 * time.Millisecond)
	id := m.dm(agentA)
	m.dm(agentB)
	b.ran(agentB, runCompleted)
	equal(t, "hints while paused", len(codex.hints(sessionA)), 0)
	release, err := lock(lockPath(dir)) // As the running program does.
	must(t, err)
	defer release()
	if out := statusText(t, dir); !strings.Contains(out, "Paused:        Yes") {
		t.Fatal(out)
	}
	must(t, pause(dir, "", false, io.Discard))
	b.ran(agentA, runCompleted)
	equal(t, "messages", strings.Join(codex.hints(sessionA)[0].MessageIDs, " "), id)
	if err := pause(dir, "nobody", true, io.Discard); err == nil {
		t.Fatal("paused an unknown agent")
	}
}

func TestSilentConnectionIsReplaced(t *testing.T) {
	stuck := true
	m := newMeshimize(t)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if stuck && strings.HasSuffix(r.URL.Path, "/stream") {
			stuck = false
			io.WriteString(w, "event: ready\ndata: {\"now\":\""+now()+"\",\"heartbeat_ms\":50,\"agents\":[]}\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		m.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	newCodexApp(t, fakeMode{})
	dir := newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA)})
	change(t, dir, func(c *Config) { c.Server = front.URL })
	b := startBridge(t, dir, nil)
	eventually(t, "a second stream", func() bool { return m.count(func() int { return m.opened }) == 1 })
	b.listen()
}

func statusText(t *testing.T, dir string) string {
	t.Helper()
	var out strings.Builder
	must(t, status(dir, &out))
	return out.String()
}
