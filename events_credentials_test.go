package main

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/zalando/go-keyring"
)

// No test opens a real OS credential store. Model its API including absence,
// removal and storage failure, and trust only this server's temporary cert.
func syntheticStore(t *testing.T) {
	t.Helper()
	old := eventStoreSupported
	eventStoreSupported = true
	keyring.MockInit()
	t.Cleanup(func() { keyring.MockInit(); eventStoreSupported = old })
	t.Setenv("MESHIMIZE_BRIDGE_SECRETS", "")
}

func TestEventsStaleSetupDoesNotOverwriteOwnerChoice(t *testing.T) {
	syntheticStore(t)
	token := rand.Text()
	srv := httptest.NewTLSServer(eventsFixture(t, token, func(w http.ResponseWriter, r *http.Request, q eventRequest) {
		t.Error("stale setup started a listener")
	}))
	defer srv.Close()
	old := eventTransport
	eventTransport = srv.Client().Transport.(*http.Transport)
	defer func() { eventTransport = old }()
	dir, id := eventsHome(t, disposableSource(srv.URL+"/mcp"))
	con := newConsole(t.Context(), strings.NewReader("Name\n"+srv.URL+"/mcp\n2\nyes\n1\n{\"project\":\"blue\"}\ntitle\nn\n\nyes\n"), io.Discard)
	con.readToken = func() (string, error) { must(t, controlSource(dir, "pause", id, false, io.Discard)); return token, nil }
	err := setup(t.Context(), dir, []string{"events", "--session", sessionB}, con)
	if err == nil || !strings.Contains(err.Error(), "settings changed") {
		t.Fatalf("stale setup was not rejected: %v", err)
	}
	cfg, err := loadConfig(dir)
	must(t, err)
	if len(cfg.Sources) != 1 || !cfg.Sources[id].Agent.Paused {
		t.Fatal("lost owner's pause")
	}
}

func TestEventsCredentialStoreLockedAtSignIn(t *testing.T) {
	syntheticStore(t)
	token := rand.Text()
	var requests, reads atomic.Int32
	handler := eventsFixture(t, token, func(w http.ResponseWriter, r *http.Request, q eventRequest) {
		if q.Params.Cursor == nil || *q.Params.Cursor != "saved" {
			t.Error("lost cursor while waiting for credentials")
		}
		sendReady(w, q.ID, "saved", false)
		<-r.Context().Done()
	})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1); handler(w, r) }))
	defer srv.Close()
	old, get := eventTransport, eventKeyringGet
	eventTransport = srv.Client().Transport.(*http.Transport)
	defer func() { eventTransport = old; eventKeyringGet = get }()
	source := disposableSource(srv.URL + "/mcp")
	source.Key = rand.Text()
	dir, id := eventsHome(t, source)
	pos := "saved"
	must(t, writeJSON(eventStatePath(dir, id), eventState{Cursor: &pos}))
	must(t, keyring.Set(eventService, eventAccount(source), token))
	defer deleteEventToken(source)
	var unlocked atomic.Bool
	eventKeyringGet = func(service, account string) (string, error) {
		reads.Add(1)
		if !unlocked.Load() {
			return "", errors.New("store locked")
		}
		return keyring.Get(service, account)
	}
	stop := startProviders(t, dir)
	defer stop()
	eventually(t, "temporary store problem shown without exposing it", func() bool {
		st, err := loadEventState(dir, id)
		return err == nil && !st.Blocked && !st.Paused && strings.Contains(st.Problem, "Waiting") && !strings.Contains(st.Problem, "store locked")
	})
	equal(t, "no anonymous requests", requests.Load(), int32(0))
	unlocked.Store(true)
	eventually(t, "automatic retry after unlock", func() bool {
		st, err := loadEventState(dir, id)
		return err == nil && !st.Listening.IsZero() && st.Problem == ""
	})
	if reads.Load() < 2 {
		t.Fatal("missing credential retry")
	}
	if exists(secretsPath(dir)) {
		t.Fatal("fell back to file")
	}
}

func TestEventsMissingOrInvalidTokenRequiresApproval(t *testing.T) {
	syntheticStore(t)
	for _, mode := range []string{"missing", "malformed"} {
		t.Run(mode, func(t *testing.T) {
			source := disposableSource("https://127.0.0.1:1/mcp")
			source.Key = rand.Text()
			if mode == "malformed" {
				must(t, keyring.Set(eventService, eventAccount(source), "invalid token"))
				defer deleteEventToken(source)
			}
			dir, id := eventsHome(t, source)
			stop := startProviders(t, dir)
			defer stop()
			eventually(t, "new token needed", func() bool {
				st, err := loadEventState(dir, id)
				return err == nil && st.Blocked && strings.Contains(readEventStatus(dir, id), "setup events --replace")
			})
			if controlSource(dir, "resume", id, false, io.Discard) == nil {
				t.Fatal("missing credential treated as a temporary outage")
			}
		})
	}
}

func TestEventsTokenLifecycle(t *testing.T) {
	syntheticStore(t)
	c := newCodexApp(t, fakeMode{Turns: "auto"})
	first, second := rand.Text(), rand.Text()
	revoke := make(chan struct{})
	var connections atomic.Int32
	oldHandler := eventsFixture(t, first, func(w http.ResponseWriter, r *http.Request, q eventRequest) {
		if q.Params.Cursor != nil {
			t.Error("first source did not start from now")
		}
		sendReady(w, q.ID, "old-position", false)
		sendFrame(w, q.ID, "event", issue("old-event", "first approved field", "old-end"))
		select {
		case <-revoke:
			sendFrame(w, q.ID, "terminated", map[string]any{"error": map[string]any{"code": -32024, "message": first}})
		case <-r.Context().Done():
		}
	})
	nextHandler := eventsFixture(t, second, func(w http.ResponseWriter, r *http.Request, q eventRequest) {
		if connections.Add(1) == 1 {
			if q.Params.Cursor != nil {
				t.Error("new credential inherited a cursor")
			}
			sendReady(w, q.ID, "fresh", false)
			return
		}
		if q.Params.Cursor == nil || *q.Params.Cursor != "fresh" {
			t.Error("new credential lost its own cursor")
		}
		sendReady(w, q.ID, "fresh", false)
		sendFrame(w, q.ID, "event", issue("new-event", "second approved field", "new-end"))
		<-r.Context().Done()
	})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer "+second {
			nextHandler(w, r)
			return
		}
		oldHandler(w, r)
	}))
	defer srv.Close()
	old := eventTransport
	eventTransport = srv.Client().Transport.(*http.Transport)
	defer func() { eventTransport = old }()
	endpoint := srv.URL + "/mcp"
	paused := disposableSource(endpoint)
	paused.Agent.Paused = true
	dir, other := eventsHome(t, paused)
	stop := startProviders(t, dir)
	defer stop()
	eventually(t, "test Bridge owns its lock", func() bool { return isRunning(dir) })
	var output strings.Builder
	configure := func(token, replace string) (string, *EventSource) {
		t.Helper()
		opts := []string{"events", "--session", sessionB}
		if replace != "" {
			opts = append(opts, "--replace", replace)
		}
		con := newConsole(t.Context(), strings.NewReader(strings.Join([]string{"Issues", endpoint, "2", "yes", "1", "{\"project\":\"blue\"}", "title", "n", "", "yes", ""}, "\n")), &output)
		con.readToken = func() (string, error) { return token, nil }
		must(t, setup(t.Context(), dir, opts, con))
		cfg, err := loadConfig(dir)
		must(t, err)
		if cfg.Sources[other] == nil || !cfg.Sources[other].Agent.Paused || len(cfg.Sources) != 2 || cfg.Sources[replace] != nil {
			t.Fatal("unrelated source changed or replacement failed")
		}
		for id, s := range cfg.Sources {
			if id != other {
				return id, s
			}
		}
		t.Fatal("missing source")
		return "", nil
	}
	checkSecret := func() {
		t.Helper()
		must(t, status(dir, &output))
		all := output.String() + fmt.Sprint(readQueue(c.dir))
		files, err := os.ReadDir(dir)
		must(t, err)
		for _, file := range files {
			if !strings.HasSuffix(file.Name(), ".json") {
				continue
			}
			b, err := os.ReadFile(filepath.Join(dir, file.Name()))
			must(t, err)
			all += string(b)
			if strings.Contains(string(b), "approved field") {
				t.Fatal("event data in local settings or progress")
			}
		}
		if exists(secretsPath(dir)) || strings.Contains(all, first) || strings.Contains(all, second) {
			t.Fatal("credential exposed")
		}
	}
	id, source := configure(first, "")
	eventually(t, "first token accepted", func() bool { return len(readQueue(c.dir)) == 1 })
	checkSecret()
	cp := *source
	cp.Endpoint += "/changed"
	if _, err := eventToken(&cp); err == nil {
		t.Fatal("token was usable at another URL")
	}
	close(revoke)
	eventually(t, "revocation stops listening", func() bool {
		st, err := loadEventState(dir, id)
		return err == nil && st.Blocked && st.Listening.IsZero()
	})
	if controlSource(dir, "resume", id, true, io.Discard) == nil {
		t.Fatal("revocation bypassed")
	}
	checkSecret()
	replacement, current := configure(second, id)
	eventually(t, "replacement reconnect with same credential", func() bool { return len(readQueue(c.dir)) == 2 })
	if exists(eventStatePath(dir, id)) || source.Key == current.Key || !strings.Contains(output.String(), "starts from now") {
		t.Fatal("old state survived or no warning")
	}
	if _, err := keyring.Get(eventService, eventAccount(source)); !errors.Is(err, keyring.ErrNotFound) {
		t.Fatal("old credential retained")
	}
	checkSecret()
	must(t, controlSource(dir, "remove", replacement, false, &output))
	if _, err := keyring.Get(eventService, eventAccount(current)); !errors.Is(err, keyring.ErrNotFound) {
		t.Fatal("local credential retained")
	}
	if !strings.Contains(output.String(), "provider separately") {
		t.Fatal("owner wasn't told about provider revocation")
	}
}

func TestEventsRejectInsecureStorageAndReflectedSecrets(t *testing.T) {
	syntheticStore(t)
	token := rand.Text()
	srv := httptest.NewTLSServer(eventsFixture(t, token, func(w http.ResponseWriter, r *http.Request, q eventRequest) {
		sendReady(w, q.ID, nil, false)
		sendFrame(w, q.ID, "event", issue("echo", token, nil))
	}))
	defer srv.Close()
	endpoint := srv.URL + "/mcp"
	if _, err := listEventTypes(t.Context(), endpoint, token); err == nil {
		t.Fatal("trusted an unknown certificate")
	}
	old := eventTransport
	eventTransport = srv.Client().Transport.(*http.Transport)
	defer func() { eventTransport = old }()
	err := streamEvents(t.Context(), endpoint, token, issueType(), issueArgs(), nil, func(f eventFrame) error {
		if f.Kind == "event" {
			t.Fatal("token reflection reached delivery")
		}
		return nil
	})
	if err == nil || strings.Contains(err.Error(), token) {
		t.Fatal("unsafe token reflection")
	}
	dir := t.TempDir()
	for _, mode := range []string{"", "file"} {
		t.Setenv("MESHIMIZE_BRIDGE_SECRETS", mode)
		var out strings.Builder
		con := newConsole(t.Context(), strings.NewReader("Name\n"+endpoint+"\n2\nyes\n"+token+"\n"), &out)
		err = setup(t.Context(), dir, []string{"events"}, con)
		if err == nil || strings.Contains(out.String()+fmt.Sprint(err), token) || exists(configPath(dir)) || exists(secretsPath(dir)) {
			t.Fatal("accepted unmasked input or file fallback")
		}
	}
}
