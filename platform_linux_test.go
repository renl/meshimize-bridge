package main

import (
	"os"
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
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("PATH", "") // Without systemctl, only the file changes.
	equal(t, "before", hasStartup(), false)
	addStartup("/old/meshimize-bridge")
	addStartup("/new/meshimize-bridge")
	equal(t, "added", hasStartup(), true)
	path, err := startupFile()
	must(t, err)
	text, err := os.ReadFile(path)
	must(t, err)
	equal(t, "program", strings.Contains(string(text), `ExecStart="/new/meshimize-bridge" run`), true)
}
