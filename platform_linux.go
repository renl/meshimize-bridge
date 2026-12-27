package main

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// desktopCodex is empty because Bridge knows of no desktop app on Linux.
func desktopCodex() string { return "" }

func openURL(url string) error { return exec.Command("xdg-open", url).Run() }

const unit = "meshimize-bridge.service"

func startupFile() (string, error) {
	dir, err := os.UserConfigDir()
	return filepath.Join(dir, "systemd", "user", unit), err
}

// addStartup starts Bridge at each sign-in of this user, and again if it crashes.
func addStartup(program string) error {
	if err := moveStartup(program); err != nil {
		return err
	}
	return exec.Command("systemctl", "--user", "enable", unit).Run()
}

// moveStartup makes the entry start this program. If the owner turned the entry
// off, it stays off.
func moveStartup(program string) error {
	path, err := startupFile()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(systemdUnit(program, os.Getenv("PATH"))), 0o644); err != nil {
		return err
	}
	return exec.Command("systemctl", "--user", "daemon-reload").Run()
}

func systemdUnit(program, path string) string {
	// Environment= doesn't expand variables, so only the program needs $$.
	quote := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%")
	return `[Unit]
Description=Meshimize Bridge

[Service]
ExecStart="` + strings.ReplaceAll(quote.Replace(program), "$", "$$") + `" run
Environment="PATH=` + quote.Replace(path) + `"
Restart=on-failure
RestartSec=5

[Install]
WantedBy=default.target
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
	exec.Command("systemctl", "--user", "disable", unit).Run()
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func startNow(program string) error {
	if path, err := startupFile(); err == nil {
		if _, err := os.Stat(path); err == nil && exec.Command("systemctl", "--user", "restart", unit).Run() == nil {
			return nil
		}
	}
	return startDetached(program)
}
