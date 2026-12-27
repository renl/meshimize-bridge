package main

import (
	"testing"

	"golang.org/x/sys/windows/registry"
)

func TestStartupEntry(t *testing.T) {
	const path = `Software\Meshimize Bridge test`
	t.Cleanup(func() { registry.DeleteKey(registry.CURRENT_USER, path) })
	equal(t, "before", hasRunValue(path), false)
	must(t, addRunValue(path, `C:\old\bridge.exe`))
	must(t, addRunValue(path, `C:\Program Files\bridge.exe`)) // A copy in another folder replaces it.
	equal(t, "added", hasRunValue(path), true)
	key, err := registry.OpenKey(registry.CURRENT_USER, path, registry.QUERY_VALUE)
	must(t, err)
	value, _, err := key.GetStringValue(runValue)
	key.Close()
	must(t, err)
	equal(t, "entry", value, `"C:\Program Files\bridge.exe" start`)
	must(t, removeRunValue(path))
	must(t, removeRunValue(path)) // Removing it twice is fine.
	equal(t, "removed", hasRunValue(path), false)
}
