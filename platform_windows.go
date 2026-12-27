package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const packagesKey = `Software\Classes\Local Settings\Software\Microsoft\Windows\CurrentVersion\AppModel\Repository\Packages`

// desktopCodex finds the copy inside the installed desktop app. Its folder
// changes with each update.
func desktopCodex() string {
	packages, err := registry.OpenKey(registry.CURRENT_USER, packagesKey, registry.ENUMERATE_SUB_KEYS)
	if err != nil {
		return ""
	}
	defer packages.Close()
	names, err := packages.ReadSubKeyNames(-1)
	if err != nil {
		return ""
	}
	for _, name := range names {
		if !strings.HasPrefix(name, "OpenAI.Codex_") {
			continue
		}
		key, err := registry.OpenKey(packages, name, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		root, _, err := key.GetStringValue("PackageRootFolder")
		key.Close()
		if err != nil {
			continue
		}
		path := filepath.Join(root, "app", "resources", "codex.exe")
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	return ""
}

func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
}

func openURL(url string) error {
	return exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", url).Run()
}

const (
	runKey   = `Software\Microsoft\Windows\CurrentVersion\Run`
	runValue = "Meshimize Bridge"
)

// addStartup starts Bridge at each sign-in of this user.
func addStartup(program string) error { return addRunValue(runKey, program) }

// moveStartup makes the entry start this program.
func moveStartup(program string) error { return addStartup(program) }

func addRunValue(path, program string) error {
	key, _, err := registry.CreateKey(registry.CURRENT_USER, path, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer key.Close()
	return key.SetStringValue(runValue, `"`+program+`" start`)
}

func hasStartup() bool { return hasRunValue(runKey) }

func hasRunValue(path string) bool {
	key, err := registry.OpenKey(registry.CURRENT_USER, path, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer key.Close()
	_, _, err = key.GetStringValue(runValue)
	return err == nil
}

func removeStartup() error { return removeRunValue(runKey) }

func removeRunValue(path string) error {
	key, err := registry.OpenKey(registry.CURRENT_USER, path, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer key.Close()
	if err := key.DeleteValue(runValue); err != nil && !errors.Is(err, registry.ErrNotExist) {
		return err
	}
	return nil
}

func startNow(program string) error { return startDetached(program) }

func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP,
	}
}

// lock is held while Bridge runs. The system releases it if Bridge is killed.
func lock(path string) (release func(), err error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	err = windows.LockFileEx(windows.Handle(file.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{})
	if err != nil {
		file.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			err = errRunning
		}
		return nil, err
	}
	return func() { file.Close() }, nil
}
