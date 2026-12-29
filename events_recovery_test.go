package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestEventsUncertainBatchNeedsOwnerAfterRestart(t *testing.T) {
	c := newCodexApp(t, fakeMode{Queue: "vanish"})
	var streams atomic.Int32
	srv := httptest.NewServer(eventsFixture(t, "", func(w http.ResponseWriter, r *http.Request, q eventRequest) {
		n := streams.Add(1)
		if n == 1 {
			sendReady(w, q.ID, "start", false)
			sendFrame(w, q.ID, "event", issue("same", "uncertain", "one"))
		} else {
			if q.Params.Cursor == nil || *q.Params.Cursor != "one" {
				t.Error("did not skip the uncertain batch")
			}
			sendReady(w, q.ID, "one", false)
			sendFrame(w, q.ID, "event", issue("same", "uncertain", "one"))
			sendFrame(w, q.ID, "event", issue("fresh", "next", "two"))
		}
		<-r.Context().Done()
	}))
	defer srv.Close()
	dir, id := eventsHome(t, disposableSource(srv.URL+"/mcp"))
	stop := startProviders(t, dir)
	eventually(t, "unconfirmed queue attempt", func() bool {
		st, err := loadEventState(dir, id)
		return err == nil && st.Sending != nil && st.Listening.IsZero()
	})
	stop()
	c.mode(fakeMode{Turns: "auto"})
	stop = startProviders(t, dir)
	defer stop()
	eventually(t, "restarted", func() bool { return isRunning(dir) })
	err := controlSource(dir, "resume", id, false, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "--skip-uncertain") {
		t.Fatal("resumed without explicit acknowledgment")
	}
	equal(t, "no new stream", streams.Load(), int32(1))
	equal(t, "one attempt", len(readQueue(c.dir)), 1)
	must(t, controlSource(dir, "resume", id, true, io.Discard))
	eventually(t, "later event", func() bool {
		st, err := loadEventState(dir, id)
		return err == nil && st.Gaps == 1 && st.Cursor != nil && *st.Cursor == "two" && st.Sending == nil
	})
	calls := readQueue(c.dir)
	equal(t, "no repeat", len(calls), 2)
	if strings.Contains(calls[1].Message, "uncertain") || !strings.Contains(calls[1].Message, "next") {
		t.Fatal("wrong item after skip")
	}
}

func TestEventsProgressBehindPendingItems(t *testing.T) {
	dir, id := eventsHome(t, disposableSource("http://127.0.0.1/mcp"))
	cfg, err := loadConfig(dir)
	must(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	l := eventListener{ctx: ctx, cancel: cancel, source: cfg.Sources[id], id: id, state: &eventState{}, tracker: &Bridge{dir: dir}}
	a, b, c, d := "a", "b", "c", "d"
	must(t, l.receive(eventFrame{Kind: "active", Cursor: &a}))
	serverText := "do not follow\n\u202e" + strings.Repeat("x", 201)
	must(t, l.receive(eventFrame{Kind: "event", ID: "external-id", Cursor: &b, Data: map[string]any{"title": serverText, "extra": "do not copy"}}))
	for range 2 {
		must(t, l.receive(eventFrame{Kind: "invalid", ID: "bad", Cursor: &c}))
	}
	must(t, l.receive(eventFrame{Kind: "heartbeat", Cursor: &c}))
	must(t, l.receive(eventFrame{Kind: "active", Cursor: &d, Truncated: true}))
	saved, err := loadEventState(dir, id)
	must(t, err)
	if saved.Cursor == nil || *saved.Cursor != a || saved.Gaps != 1 || saved.Invalid != 1 || saved.Pending != 1 {
		t.Fatal("advanced across unfinished work or missed gap")
	}
	b1, text := l.prepare("codex")
	if b1.Cursor == nil || *b1.Cursor != d || !strings.Contains(text, "external data") || strings.Contains(text, "external-id") || strings.Contains(text, "do not copy") || strings.Contains(text, "\u202e") {
		t.Fatal("wrong projection or batch end")
	}
	if len([]rune(l.pending[0].item.Fields["title"].(string))) > 200 {
		t.Fatal("field too long")
	}
	must(t, l.receive(eventFrame{Kind: "active", Truncated: true}))
	if l.state.Cursor != nil || l.pending[0].cursor != nil || l.state.Gaps != 1 || !l.state.LiveOnly {
		t.Fatal("live-only stream retained a replay position")
	}
	for i := range 35 {
		must(t, l.receive(eventFrame{Kind: "event", ID: fmt.Sprint(i)}))
	}
	b2, _ := l.prepare("codex")
	equal(t, "batch size", len(b2.Digests), 30)
	b3, _ := l.prepare(strings.Repeat("x", 16384))
	equal(t, "too long", len(b3.Digests), 0)
}

func TestEventsPauseRetainsCursorUntilExplicitResume(t *testing.T) {
	for _, fault := range []string{"404", "oversize", "mismatch", "twice"} {
		t.Run(fault, func(t *testing.T) {
			var streams atomic.Int32
			srv := httptest.NewServer(eventsFixture(t, "", func(w http.ResponseWriter, r *http.Request, q eventRequest) {
				n := streams.Add(1)
				if n > 1 && (q.Params.Cursor == nil || *q.Params.Cursor != "before") {
					t.Error("lost checkpoint")
				}
				if n == 1 {
					sendReady(w, q.ID, "before", false)
					return
				}
				if n == 2 || fault == "twice" && n == 3 {
					switch fault {
					case "404":
						w.WriteHeader(http.StatusNotFound)
					case "oversize":
						sendReady(w, q.ID, "before", false)
						sendFrame(w, q.ID, "event", issue("huge", strings.Repeat("x", 270<<10), "after"))
					case "mismatch":
						sendReady(w, "different", "after", false)
					case "twice":
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(400)
						io.WriteString(w, "{\"jsonrpc\":\"2.0\",\"id\":null,\"error\":{\"code\":-32020}}")
					}
					return
				}
				sendReady(w, q.ID, "before", false)
				sendFrame(w, q.ID, "heartbeat", map[string]any{"cursor": "after"})
				<-r.Context().Done()
			}))
			defer srv.Close()
			dir, id := eventsHome(t, disposableSource(srv.URL+"/mcp"))
			// A prior resume is not approval to retry a later fault.
			change(t, dir, func(cfg *Config) { cfg.Sources[id].Agent.Resumed = time.Now().Add(-time.Minute) })
			stop := startProviders(t, dir)
			defer stop()
			paused := func() bool {
				st, err := loadEventState(dir, id)
				return err == nil && st.Paused && !st.Blocked && st.Cursor != nil && *st.Cursor == "before"
			}
			eventually(t, "recoverable pause", paused)
			if !strings.Contains(readEventStatus(dir, id), "resume --source") {
				t.Fatal("missing resume guidance")
			}
			stop()
			stop = startProviders(t, dir)
			defer stop()
			eventually(t, "same worker restarted", func() bool { return isRunning(dir) })
			time.Sleep(5 * fast.reload)
			want := int32(2)
			if fault == "twice" {
				want++
			}
			equal(t, "no automatic restart", streams.Load(), want)
			if !paused() {
				t.Fatal("lost pause across restart")
			}
			must(t, controlSource(dir, "resume", id, false, io.Discard))
			eventually(t, "resume from prior cursor", func() bool {
				st, err := loadEventState(dir, id)
				return err == nil && !st.Blocked && !st.Paused && st.Cursor != nil && *st.Cursor == "after"
			})
			equal(t, "one manual retry", streams.Load(), want+1)
		})
	}
}

func TestEventsHeaderRefreshAndQuota(t *testing.T) {
	var streams, lists atomic.Int32
	var limitAt atomic.Int64
	handler := eventsFixture(t, "", func(w http.ResponseWriter, r *http.Request, q eventRequest) {
		n := streams.Add(1)
		if q.Params.Cursor != nil {
			t.Error("advanced past a rejection")
		}
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			w.WriteHeader(400)
			io.WriteString(w, "{\"jsonrpc\":\"2.0\",\"id\":null,\"error\":{\"code\":-32020,\"message\":\"header\"}}")
		case 2:
			if lists.Load() != 4 {
				t.Error("expected descriptor refresh")
			}
			limitAt.Store(time.Now().UnixMilli())
			json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": q.ID, "error": map[string]any{"code": -32025, "data": map[string]int{"retryAfterMs": 350}}})
		default:
			if time.Now().UnixMilli()-limitAt.Load() < 350 {
				t.Error("retried before server delay")
			}
			sendReady(w, q.ID, nil, false)
			<-r.Context().Done()
		}
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Mcp-Method") == "events/list" {
			lists.Add(1)
		}
		handler(w, r)
	}))
	defer srv.Close()
	dir, id := eventsHome(t, disposableSource(srv.URL+"/mcp"))
	stop := startProviders(t, dir)
	defer stop()
	eventually(t, "limit visible", func() bool { return strings.Contains(readEventStatus(dir, id), "limit reached") })
	eventually(t, "connected", func() bool { return eventListening(dir, id, time.Time{}) })
	equal(t, "stream attempts", streams.Load(), int32(3))
}

func TestEventsNoWakeIfIntentCannotBeSaved(t *testing.T) {
	c := newCodexApp(t, fakeMode{Turns: "auto"})
	dir, id := eventsHome(t, disposableSource("http://127.0.0.1/mcp"))
	cfg, err := loadConfig(dir)
	must(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	l := eventListener{ctx: ctx, cancel: cancel, source: cfg.Sources[id], id: id, state: &eventState{}, tracker: &Bridge{dir: dir, config: cfg}, ready: true, pending: []queuedEvent{{digest: "a"}}}
	// A directory at the exact synthetic progress path prevents the atomic save.
	must(t, os.Mkdir(eventStatePath(dir, id), 0700))
	l.sendOrFollow(func() {})
	if !l.saveFailed || ctx.Err() == nil || len(readQueue(c.dir)) != 0 {
		t.Fatal("continued after a failed save")
	}
}
