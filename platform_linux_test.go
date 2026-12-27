package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSystemdUnit(t *testing.T) {
	text := systemdUnit(`/opt/my $dir/50% "bridge"`, `/usr/bin:/home/a b/$x`)
	for _, want := range []string{
		`ExecStart="/opt/my $$dir/50%% \"bridge\"" run`,
		`Environment="PATH=/usr/bin:/home/a b/$x"`,
	} {
		if !strings.Contains(text, want+"\n") {
			t.Fatalf("lacks %s:\n%s", want, text)
		}
	}
}

func TestStartupEntryMovesToThisCopy(t *testing.T) {
	bin, calls := t.TempDir(), filepath.Join(t.TempDir(), "calls")
	must(t, os.WriteFile(filepath.Join(bin, "systemctl"), []byte("#!/bin/sh\necho \"$*\" >> '"+calls+"'\n"), 0o755))
	t.Setenv("PATH", bin)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	equal(t, "before", hasStartup(), false)
	must(t, addStartup("/old/meshimize-bridge"))
	equal(t, "added", hasStartup(), true)
	text, err := os.ReadFile(calls)
	must(t, err)
	equal(t, "setup", string(text), "--user daemon-reload\n--user enable meshimize-bridge.service\n")

	// A restart must not turn on an entry that the owner turned off.
	must(t, os.Remove(calls))
	must(t, moveStartup("/new/meshimize-bridge"))
	text, err = os.ReadFile(calls)
	must(t, err)
	equal(t, "restart", string(text), "--user daemon-reload\n")
	path, err := startupFile()
	must(t, err)
	text, err = os.ReadFile(path)
	must(t, err)
	equal(t, "program", strings.Contains(string(text), `ExecStart="/new/meshimize-bridge" run`), true)
}
