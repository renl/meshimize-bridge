package main

import (
	"encoding/xml"
	"io"
	"strings"
	"testing"
)

func TestLaunchAgent(t *testing.T) {
	text := launchAgent("/Users/a&b/<bridge>", "/usr/bin:/opt/homebrew/bin")
	for _, want := range []string{"<string>/Users/a&amp;b/&lt;bridge&gt;</string><string>run</string>", "/opt/homebrew/bin"} {
		if !strings.Contains(text, want) {
			t.Fatalf("lacks %s:\n%s", want, text)
		}
	}
	for d := xml.NewDecoder(strings.NewReader(text)); ; {
		if _, err := d.Token(); err == io.EOF {
			return
		} else if err != nil {
			t.Fatal(err)
		}
	}
}
