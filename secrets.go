package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/zalando/go-keyring"
)

// Secrets live in the system's credential store. Without one, as on many
// servers, they go in a file that only this user can read.
const keyringService = "meshimize-bridge"

func loginKey() string               { return "login" }
func webhookKey(agent string) string { return "webhook " + agent }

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

// saveSecret reports whether it had to use the file.
func saveSecret(dir, key, value string) (inFile bool, err error) {
	if !ownStore() && keyring.Set(keyringService, key, value) == nil {
		return false, nil
	}
	all, err := readSecretFile(dir)
	if err != nil {
		return true, err
	}
	all[key] = value
	return true, writeJSON(secretsPath(dir), all)
}

var errNoSecret = errors.New("not found in the credential store")

func loadSecret(dir, key string) (string, error) {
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
