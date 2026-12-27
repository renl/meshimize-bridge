package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// These tests run the commands as an owner would. The background program is a
// real second process.
func newOwner(t *testing.T, m *meshimize) string {
	dir := filepath.Join(t.TempDir(), "bridge")
	t.Setenv("MESHIMIZE_BRIDGE_HOME", dir)
	t.Setenv("REAL_BRIDGE", "1")
	t.Cleanup(func() {
		// The background program ends when its settings are gone.
		os.Remove(configPath(dir))
		eventually(t, "the background program ends", func() bool { return !isRunning(dir) })
	})
	return dir
}

func answer(t *testing.T, dir string, m *meshimize, args []string, lines ...string) (string, error) {
	t.Helper()
	var out strings.Builder
	c := newConsole(strings.NewReader(strings.Join(lines, "\n")+"\n"), &out)
	c.open = func(url string) error {
		equal(t, "link", url, m.URL+"/bridge?code=ABCD-EFGH")
		m.set(func() { m.approved = true })
		return nil
	}
	err := setup(t.Context(), dir, args, c)
	return out.String(), err
}

func TestSetupThenWakeThenRemove(t *testing.T) {
	m, codex, h := newMeshimize(t), newCodexApp(t, fakeMode{Turns: "auto"}), newHook(t)
	dir := newOwner(t, m)
	program, err := os.Executable()
	must(t, err)
	out, err := answer(t, dir, m, []string{"--server", m.URL, "--codex", program, "--max-per-hour", "5"},
		"1", "9", "1", "", "", // Ada: Codex, a wrong number, then the first session and the defaults.
		"2", "ftp://x", h.URL, "", // Ben: a webhook, after a wrong address.
		"3", // Cy: nowhere.
	)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{"ABCD-EFGH", "1. Inbox", "2. Fix [31m the build", "limited permissions", "whsec_", "Bridge is listening"} {
		if !strings.Contains(out, want) {
			t.Fatalf("setup lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, m.secret) {
		t.Fatal("setup shows the login")
	}

	id := m.dm(agentA)
	m.dm(agentB)
	eventually(t, "Ada's run in status", func() bool {
		s := statusText(t, dir)
		return strings.Contains(s, id) && strings.Contains(s, "Agent ran:     Yes")
	})
	eventually(t, "Ben's hint", func() bool { return len(h.all()) == 1 })
	s := statusText(t, dir)
	for _, want := range []string{"on Desk", "Listening: Yes", "Codex session Inbox", "Not set up", "Not reported"} {
		if !strings.Contains(s, want) {
			t.Fatalf("status lacks %q:\n%s", want, s)
		}
	}

	// Only the secrets file has secrets, and only this user can read it.
	secret, err := loadSecret(dir, webhookKey(agentB))
	must(t, err)
	for _, path := range []string{configPath(dir), statePath(dir)} {
		var data json.RawMessage
		must(t, readJSON(path, &data))
		if strings.Contains(string(data), m.secret) || strings.Contains(string(data), secret) {
			t.Fatalf("%s has a secret", path)
		}
	}
	if info, err := os.Stat(secretsPath(dir)); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", info, err)
	}
	for _, q := range readQueue(codex.dir) {
		if strings.Contains(q.Message, m.secret) || strings.Contains(q.Message, secret) {
			t.Fatal("a hint has a secret")
		}
	}

	// Setup again keeps everything on Enter, without a new approval.
	out, err = answer(t, dir, m, nil, "", "", "3")
	if err != nil || !strings.Contains(out, "Already connected as Desk") || strings.Contains(out, "ABCD") {
		t.Fatalf("%v\n%s", err, out)
	}
	config, err := loadConfig(dir)
	must(t, err)
	equal(t, "limit", config.Agents[agentA].MaxPerHour, 5)
	equal(t, "agents", len(config.Agents), 2)

	// Ben moves off his webhook, so its secret goes.
	out, err = answer(t, dir, m, nil, "", "3", "3")
	must(t, err)
	if _, err := loadSecret(dir, webhookKey(agentB)); !errors.Is(err, errNoSecret) {
		t.Fatal("an unused secret is still stored")
	}

	var said strings.Builder
	must(t, remove(t.Context(), dir, &said))
	equal(t, "login on the server", m.secret, "")
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		left, _ := filepath.Glob(filepath.Join(dir, "*"))
		t.Fatalf("left over: %v", left)
	}
	if err := status(dir, &said); !errors.Is(err, errNotSetUp) {
		t.Fatal(err)
	}
}

func TestRemoveWhileOffline(t *testing.T) {
	m := newMeshimize(t)
	newCodexApp(t, fakeMode{})
	dir := newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA)})
	m.Server.Close()
	var out strings.Builder
	must(t, remove(t.Context(), dir, &out))
	if !strings.Contains(out.String(), "Remove this Bridge in Connected apps") {
		t.Fatal(out.String())
	}
	if _, err := os.Stat(secretsPath(dir)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("the login is still here")
	}
}

func TestResumeStartsAStoppedBridge(t *testing.T) {
	m := newMeshimize(t)
	newCodexApp(t, fakeMode{Turns: "auto"})
	dir := newOwner(t, m)
	program, err := os.Executable()
	must(t, err)
	_, err = saveSecret(dir, loginKey(), m.secret)
	must(t, err)
	must(t, writeJSON(configPath(dir), Config{Server: m.URL, CodexPath: program, Agents: map[string]*Agent{agentA: codexAt(sessionA)}}))
	if out := statusText(t, dir); !strings.Contains(out, "Bridge isn't running") {
		t.Fatal(out)
	}
	must(t, command(t.Context(), []string{"resume"}))
	eventually(t, "listening", func() bool { return strings.Contains(statusText(t, dir), "Listening: Yes") })
	if err := run(t.Context(), dir); !errors.Is(err, errRunning) {
		t.Fatalf("a second copy: %v", err)
	}
	// Removed in the browser: it stops by itself, and setup can connect again.
	m.set(func() { m.secret = ""; m.send("closed", map[string]any{"reason": "removed"}) })
	eventually(t, "it stops", func() bool { return !isRunning(dir) })
	out, err := answer(t, dir, m, nil, "", "3", "3")
	if err != nil || !strings.Contains(out, "Connected as Desk") {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestSetupForAnotherServerReplacesTheRunningBridge(t *testing.T) {
	first, second := newMeshimize(t), newMeshimize(t)
	codex := newCodexApp(t, fakeMode{Turns: "auto"})
	dir := newOwner(t, first)
	program, err := os.Executable()
	must(t, err)
	for _, m := range []*meshimize{first, second} {
		if out, err := answer(t, dir, m, []string{"--server", m.URL, "--codex", program}, "1", "1", "", "", "3", "3"); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	}
	first.dm(agentA)
	id := second.dm(agentA)
	eventually(t, "a hint", func() bool { return len(codex.hints(sessionA)) == 1 })
	time.Sleep(200 * time.Millisecond)
	equal(t, "messages", strings.Join(codex.hints(sessionA)[0].MessageIDs, " "), id)
	equal(t, "hints", len(codex.hints(sessionA)), 1)
}

func TestScriptsAreNotCodex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codex.cmd")
	must(t, os.WriteFile(path, []byte("@echo off"), 0o700))
	if _, err := findCodex(path); err == nil || !strings.Contains(err.Error(), "script") {
		t.Fatal(err)
	}
}

func TestStatusHidesAKeyInTheAddress(t *testing.T) {
	agent := Agent{Webhook: &Webhook{URL: "http://127.0.0.1:1/hook?key=private"}}
	equal(t, "destination", agent.destination(), "Webhook http://127.0.0.1:1/hook")
}

func TestSetupStopsWhenDenied(t *testing.T) {
	m := newMeshimize(t)
	dir := filepath.Join(t.TempDir(), "bridge")
	t.Setenv("MESHIMIZE_BRIDGE_HOME", dir)
	var out strings.Builder
	c := newConsole(strings.NewReader(""), &out)
	c.open = func(string) error { m.set(func() { m.secret = "" }); return nil }
	err := setup(t.Context(), dir, []string{"--server", m.URL}, c)
	if err == nil || !strings.Contains(err.Error(), "denied or expired") {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("a denied setup left something behind")
	}
}

func TestSetupRefusesUnsafeServers(t *testing.T) {
	t.Setenv("MESHIMIZE_BRIDGE_HOME", t.TempDir())
	for _, server := range []string{"http://api.example.com", "api.example.com", "file:///x", "http://localhost.example.com"} {
		c := newConsole(strings.NewReader(""), &strings.Builder{})
		if err := setup(t.Context(), t.TempDir(), []string{"--server", server}, c); err == nil || !strings.Contains(err.Error(), "https://") {
			t.Fatalf("%s: %v", server, err)
		}
	}
}

func TestPrintable(t *testing.T) {
	equal(t, "controls", printable("a\x1b]0;x\x07b\r\nc\u009bd", 50), "a ]0;x b c d")
	equal(t, "limit", printable("abc def", 4), "abc…")
}

func TestClock(t *testing.T) {
	equal(t, "today", len(clock(time.Now())), 8)
	equal(t, "earlier", clock(time.Date(2026, 1, 2, 3, 4, 0, 0, time.Local)), "2 Jan 03:04")
}
