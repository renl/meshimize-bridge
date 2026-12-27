package main

import (
	"crypto/rand"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/zalando/go-keyring"
)

// Secrets live in the system's credential store. Without one, as on many
// servers, they go in a file that only this user can read.
//
// Each secret gets a new key, which the settings name. A stored secret never
// changes, so the store and the file can't disagree, and an old secret works
// until the settings name the new one.
const keyringService = "meshimize-bridge"

func secretsPath(dir string) string { return filepath.Join(dir, "secrets.json") }

// ownStore reports whether this folder must not share the user's credential store.
func ownStore() bool {
	return os.Getenv("MESHIMIZE_BRIDGE_SECRETS") == "file" || os.Getenv("MESHIMIZE_BRIDGE_HOME") != ""
}

func readSecretFile(dir string) (map[string]string, error) {
	all := map[string]string{}
	err := readJSON(secretsPath(dir), &all)
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	return all, err
}

// saveSecret returns the new key and whether it had to use the file.
func saveSecret(dir, kind, value string) (key string, inFile bool, err error) {
	key = kind + " " + rand.Text()
	if !ownStore() && keyring.Set(keyringService, key, value) == nil {
		return key, false, nil
	}
	all, err := readSecretFile(dir)
	if err != nil {
		return key, true, err
	}
	all[key] = value
	return key, true, writeJSON(secretsPath(dir), all)
}

var errNoSecret = errors.New("not found in the credential store")

func loadSecret(dir, key string) (string, error) {
	if key == "" {
		return "", errNoSecret
	}
	all, err := readSecretFile(dir)
	if err != nil {
		return "", err
	}
	if value := all[key]; value != "" {
		return value, nil
	}
	if ownStore() {
		return "", errNoSecret
	}
	value, err := keyring.Get(keyringService, key)
	if errors.Is(err, keyring.ErrNotFound) {
		return "", errNoSecret
	}
	return value, err
}

// deleteSecrets reports a failure only for a secret that may still be stored.
func deleteSecrets(dir string, keys ...string) error {
	all, err := readSecretFile(dir)
	if err != nil {
		return err
	}
	var failed error
	for _, key := range keys {
		if key == "" {
			continue
		}
		_, inFile := all[key]
		delete(all, key)
		if ownStore() {
			continue
		}
		if err := keyring.Delete(keyringService, key); err != nil && !errors.Is(err, keyring.ErrNotFound) && !inFile {
			failed = err
		}
	}
	if len(all) > 0 {
		err = writeJSON(secretsPath(dir), all)
	} else if err = os.Remove(secretsPath(dir)); errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	return errors.Join(err, failed)
}
