package main

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// desktopCodex finds the copy inside the installed desktop app.
func desktopCodex() string {
	roots := []string{"/Applications"}
	if home, err := os.UserHomeDir(); err == nil {
		roots = append(roots, filepath.Join(home, "Applications"))
	}
	for _, root := range roots {
		path := filepath.Join(root, "Codex.app", "Contents", "Resources", "codex")
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	return ""
}

func openURL(url string) error { return exec.Command("open", url).Run() }

const label = "com.meshimize.bridge"

func startupFile() (string, error) {
	home, err := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", label+".plist"), err
}

func domain() string { return "gui/" + strconv.Itoa(os.Getuid()) }

// addStartup starts Bridge at each sign-in of this user, and again if it crashes.
func addStartup(program string) error {
	path, err := startupFile()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(launchAgent(program, os.Getenv("PATH"))), 0o644)
}

// moveStartup makes the entry start this program.
func moveStartup(program string) error { return addStartup(program) }

func launchAgent(program, path string) string {
	escape := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>` + label + `</string>
  <key>ProgramArguments</key>
  <array><string>` + escape.Replace(program) + `</string><string>run</string></array>
  <key>EnvironmentVariables</key>
  <dict><key>PATH</key><string>` + escape.Replace(path) + `</string></dict>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key>
  <dict><key>SuccessfulExit</key><false/></dict>
</dict>
</plist>
`
}

func hasStartup() bool {
	path, err := startupFile()
	if err != nil {
		return false
	}
	_, err = os.Stat(path)
	return err == nil
}

func removeStartup() error {
	path, err := startupFile()
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	exec.Command("launchctl", "bootout", domain()+"/"+label).Run()
	return nil
}

func startNow(program string) error {
	path, err := startupFile()
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); err != nil {
		return startDetached(program)
	}
	exec.Command("launchctl", "bootout", domain()+"/"+label).Run()
	return exec.Command("launchctl", "bootstrap", domain(), path).Run()
}
