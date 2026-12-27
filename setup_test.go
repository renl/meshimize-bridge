package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/zalando/go-keyring"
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
	c := newConsole(t.Context(), strings.NewReader(strings.Join(lines, "\n")+"\n"), &out)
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
	for _, want := range []string{"ABCD-EFGH", "1. In [31mbox", "2. Unnamed, ID ends in " + sessionB[28:], "/work", "limited permissions", "whsec_", "Bridge is listening"} {
		if !strings.Contains(out, want) {
			t.Fatalf("setup lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, m.secret) || strings.Contains(out, privateText) {
		t.Fatal("setup shows the login or text from a session")
	}

	id := m.dm(agentA)
	m.dm(agentB)
	eventually(t, "Ada's run in status", func() bool {
		s := statusText(t, dir)
		return strings.Contains(s, id) && strings.Contains(s, "Agent ran:     Yes")
	})
	eventually(t, "Ben's hint", func() bool { return len(h.all()) == 1 })
	s := statusText(t, dir)
	for _, want := range []string{"on Desk", "Listening: Yes", "Codex session " + sessionA, "Not set up", "Not reported"} {
		if !strings.Contains(s, want) {
			t.Fatalf("status lacks %q:\n%s", want, s)
		}
	}

	// Only the secrets file has secrets, and only this user can read it.
	secret := webhookSecret(t, dir, agentB)
	for _, path := range []string{configPath(dir), statePath(dir)} {
		var data json.RawMessage
		must(t, readJSON(path, &data))
		if strings.Contains(string(data), m.secret) || strings.Contains(string(data), secret) {
			t.Fatalf("%s has a secret", path)
		}
		if strings.Contains(string(data), "box") || strings.Contains(string(data), privateText) {
			t.Fatalf("%s has a session's name or text", path)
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
	unused := config.Agents[agentB].webhookKey()
	out, err = answer(t, dir, m, nil, "", "3", "3")
	must(t, err)
	if _, err := loadSecret(dir, unused); !errors.Is(err, errNoSecret) {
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
	login, _, err := saveSecret(dir, "login", m.secret)
	must(t, err)
	must(t, writeJSON(configPath(dir), Config{Server: m.URL, Login: login, CodexPath: program, Agents: map[string]*Agent{agentA: codexAt(sessionA)}}))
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

func TestRestartKeepsTheSetupAndCatchesUp(t *testing.T) {
	m, codex := newMeshimize(t), newCodexApp(t, fakeMode{Turns: "auto"})
	program, err := os.Executable()
	must(t, err)
	dir := newOwner(t, m)
	out, err := answer(t, dir, m, []string{"--server", m.URL, "--codex", program}, "1", "1", "", "", "3", "3")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	first := m.dm(agentA)
	hints := func(n int) func() bool { return func() bool { return len(codex.hints(sessionA)) == n } }
	eventually(t, "the first hint", hints(1))
	before, err := loadConfig(dir)
	must(t, err)

	for n := 2; n < 4; n++ {
		// This message arrives after the old copy left and before the new one listens.
		missed := make(chan string, 1)
		m.set(func() { m.gone = func() { missed <- m.dm(agentA) } })
		var said strings.Builder
		must(t, restart(t.Context(), dir, &said))
		equal(t, "says so", strings.Contains(said.String(), "Bridge is listening"), true)
		equal(t, "running", isRunning(dir), true)
		eventually(t, "a hint after the restart", hints(n))
		equal(t, "messages", strings.Join(codex.hints(sessionA)[n-1].MessageIDs, " "), <-missed)
	}
	id := m.dm(agentA)
	eventually(t, "a hint for a later message", hints(4))
	equal(t, "messages", strings.Join(codex.hints(sessionA)[3].MessageIDs, " "), id)
	equal(t, "the first message came once", codex.hints(sessionA)[0].MessageIDs[0], first)
	equal(t, "approvals", len(m.asked) > 0, true)

	after, err := loadConfig(dir)
	must(t, err)
	equal(t, "login", after.Login, before.Login)
	equal(t, "session", after.Agents[agentA].sameDestination(before.Agents[agentA]), true)
	equal(t, "a Bridge that isn't set up", restart(t.Context(), t.TempDir(), io.Discard), errNotSetUp)

	// The copy that starts isn't the version that the owner just installed.
	mine := version
	defer func() { version = mine }()
	version = "2.0.0"
	err = restart(t.Context(), dir, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "another copy of Bridge started") {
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
	c := newConsole(t.Context(), strings.NewReader(""), &out)
	c.open = func(string) error { m.set(func() { m.secret = "" }); return nil }
	err := setup(t.Context(), dir, []string{"--server", m.URL}, c)
	if err == nil || !strings.Contains(err.Error(), "denied or expired") {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("a denied setup left something behind")
	}
}

func TestSetupStopsWhenTheCodeExpires(t *testing.T) {
	m := newMeshimize(t)
	m.silent, m.valid = true, 1
	dir := filepath.Join(t.TempDir(), "bridge")
	t.Setenv("MESHIMIZE_BRIDGE_HOME", dir)
	c := newConsole(t.Context(), strings.NewReader(""), &strings.Builder{})
	c.open = func(string) error { return nil }
	began := time.Now()
	err := setup(t.Context(), dir, []string{"--server", m.URL}, c)
	if err == nil || !strings.Contains(err.Error(), "denied or expired") || time.Since(began) > 10*time.Second {
		t.Fatal(err, time.Since(began))
	}
}

func TestSetupWaitsAsLongAsMeshimizeAsks(t *testing.T) {
	m := newMeshimize(t)
	m.busy = 4
	dir := t.TempDir()
	t.Setenv("MESHIMIZE_BRIDGE_HOME", dir)
	c := newConsole(t.Context(), strings.NewReader(""), io.Discard)
	c.open = func(string) error { m.set(func() { m.approved = true }); return nil }
	_, err := connect(t.Context(), dir, &Config{Server: m.URL}, true, c)
	must(t, err)
	equal(t, "questions", len(m.asked), 2)
	if waited := m.asked[1].Sub(m.asked[0]); waited < 4*time.Second {
		t.Fatalf("waited only %v", waited)
	}
}

func TestSetupSaysWhenAWebhookSecretIsInAFile(t *testing.T) {
	t.Setenv("MESHIMIZE_BRIDGE_HOME", "")
	t.Setenv("MESHIMIZE_BRIDGE_SECRETS", "")
	t.Cleanup(keyring.MockInit)
	for _, broken := range []bool{true, false} {
		keyring.MockInit()
		if broken {
			keyring.MockInitWithError(errors.New("no store"))
		}
		dir := t.TempDir()
		var out strings.Builder
		done, err := chooseWebhook(dir, &Agent{}, newConsole(t.Context(), strings.NewReader("http://127.0.0.1:2/x\n\n"), &out))
		must(t, err)
		equal(t, "done", done, true)
		equal(t, "says so", strings.Contains(out.String(), "The signing secret is in a file") && strings.Contains(out.String(), secretsPath(dir)), broken)
	}
}

func TestSetupStopsOnCtrlC(t *testing.T) {
	in, _, err := os.Pipe()
	must(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(50*time.Millisecond, cancel)
	if _, err := newConsole(ctx, in, io.Discard).ask("?", ""); err == nil {
		t.Fatal("no error")
	}
}

func TestBackingOutOfAChoice(t *testing.T) {
	m := newMeshimize(t)
	newCodexApp(t, fakeMode{Turns: "unsupported"})
	h := newHook(t)
	dir := newHome(t, m, map[string]*Agent{agentA: codexAt(sessionA), agentB: h.agent()})
	t.Setenv("REAL_BRIDGE", "1")
	t.Cleanup(func() {
		os.Remove(configPath(dir))
		eventually(t, "the background program ends", func() bool { return !isRunning(dir) })
	})
	before, err := loadConfig(dir)
	must(t, err)
	// Codex can't list its sessions. Enter goes back, and Enter again keeps what was there.
	out, err := answer(t, dir, m, nil, "1", "", "", "2", "", "", "1", "", "3")
	if err != nil || strings.Count(out, "couldn't list your sessions") != 2 {
		t.Fatalf("%v\n%s", err, out)
	}
	after, err := loadConfig(dir)
	must(t, err)
	for _, id := range []string{agentA, agentB} {
		if !after.Agents[id].sameDestination(before.Agents[id]) {
			t.Fatalf("%s changed", id)
		}
	}
	equal(t, "agents", len(after.Agents), 2)
}

func TestTheOldWebhookWorksUntilTheNewOneIsSaved(t *testing.T) {
	m, h := newMeshimize(t), newHook(t)
	newCodexApp(t, fakeMode{})
	dir := newHome(t, m, map[string]*Agent{agentA: h.agent()})
	secret := webhookSecret(t, dir, agentA)
	files := func() string {
		config, err := os.ReadFile(configPath(dir))
		must(t, err)
		secrets, err := os.ReadFile(secretsPath(dir))
		must(t, err)
		return string(config) + string(secrets)
	}
	before := files()

	// Stopped after the new secret was shown, before it was confirmed.
	var out strings.Builder
	c := newConsole(t.Context(), strings.NewReader("2\nhttp://127.0.0.1:2/new\n"), &out)
	if err := setup(t.Context(), dir, nil, c); err == nil || !strings.Contains(out.String(), "whsec_") {
		t.Fatalf("%v\n%s", err, out.String())
	}
	equal(t, "files after stopping", files() == before, true)

	// Confirmed, but the settings can't be saved.
	mend := func() {}
	c = newConsole(t.Context(), io.MultiReader(strings.NewReader("2\nhttp://127.0.0.1:2/new\n"), readerFunc(func(p []byte) (int, error) {
		mend = breakFile(t, configPath(dir))
		return copy(p, "\n"), io.EOF
	})), &out)
	if err := setup(t.Context(), dir, nil, c); err == nil || !strings.Contains(err.Error(), "couldn't save the settings") {
		t.Fatalf("%v\n%s", err, out.String())
	}
	mend()
	equal(t, "files after a failed save", files() == before, true)
	equal(t, "the saved webhook's secret", webhookSecret(t, dir, agentA), secret)
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func TestSecretsMoveBetweenTheStoreAndTheFile(t *testing.T) {
	t.Setenv("MESHIMIZE_BRIDGE_HOME", "")
	t.Setenv("MESHIMIZE_BRIDGE_SECRETS", "")
	t.Cleanup(keyring.MockInit)
	dir := t.TempDir()
	save := func(value string, wantFile bool) string {
		t.Helper()
		key, inFile, err := saveSecret(dir, "login", value)
		must(t, err)
		equal(t, "in the file", inFile, wantFile)
		got, err := loadSecret(dir, key)
		must(t, err)
		equal(t, "secret", got, value)
		return key
	}
	broken := errors.New("no store")

	// The store fails, then works again.
	keyring.MockInitWithError(broken)
	first := save("one", true)
	keyring.MockInit()
	second := save("two", false)
	got, err := loadSecret(dir, first)
	must(t, err)
	equal(t, "the first secret", got, "one")
	must(t, deleteSecrets(dir, first))
	if _, err := loadSecret(dir, first); !errors.Is(err, errNoSecret) {
		t.Fatal(err)
	}

	// It works, then fails.
	keyring.MockInitWithError(broken)
	third := save("three", true)
	if err := deleteSecrets(dir, second); !errors.Is(err, broken) {
		t.Fatalf("a secret that is still in the store: %v", err)
	}
	must(t, deleteSecrets(dir, third, ""))
	if _, err := os.Stat(secretsPath(dir)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("the empty file is still here")
	}
}

func TestSetupRefusesUnsafeServers(t *testing.T) {
	t.Setenv("MESHIMIZE_BRIDGE_HOME", t.TempDir())
	for _, server := range []string{"http://api.example.com", "api.example.com", "file:///x", "http://localhost.example.com"} {
		c := newConsole(t.Context(), strings.NewReader(""), &strings.Builder{})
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
