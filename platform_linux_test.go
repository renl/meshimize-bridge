package main

import (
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
