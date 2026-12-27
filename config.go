package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// Config is what the owner chose. Commands write it and the running Bridge reads it.
type Config struct {
	Server    string            `json:"server"`
	Name      string            `json:"name"`
	CodexPath string            `json:"codex_path,omitempty"`
	Agents    map[string]*Agent `json:"agents"`
}

// Agent is one agent and the one place where it is woken.
type Agent struct {
	Name        string   `json:"name"`
	Codex       *Codex   `json:"codex,omitempty"`
	Webhook     *Webhook `json:"webhook,omitempty"`
	Instruction string   `json:"instruction,omitempty"`
	MaxPerHour  int      `json:"max_per_hour,omitempty"`
	Paused      bool     `json:"paused,omitempty"`
	// Resumed clears an error that stopped this agent before that time.
	Resumed time.Time `json:"resumed,omitzero"`
}

type Codex struct {
	Session string `json:"session"`
	Title   string `json:"title,omitempty"`
	// KeepClosed stops Bridge from opening the session when it isn't open.
	KeepClosed bool `json:"keep_closed,omitempty"`
}

type Webhook struct {
	URL string `json:"url"`
}

const (
	defaultServer      = "https://api.meshimize.com"
	defaultMaxPerHour  = 30
	defaultInstruction = "Read the new messages and summarize them for me. Don't reply to them."
)

// State is what the running Bridge knows. Only the running Bridge writes it.
type State struct {
	// Listening is when the current stream opened, or zero.
	Listening time.Time              `json:"listening,omitzero"`
	Problem   string                 `json:"problem,omitempty"`
	Agents    map[string]*AgentState `json:"agents"`
}

type AgentState struct {
	Name string `json:"name"`
	// Position is the last message named in an accepted hint.
	Position *Position `json:"position,omitempty"`
	// CaughtUp is when Bridge last knew that nothing was waiting.
	CaughtUp time.Time `json:"caught_up,omitzero"`
	// Gap is a possible gap that no hint has reported yet.
	Gap  bool        `json:"gap,omitempty"`
	Runs []time.Time `json:"runs,omitempty"`
	Hint *HintState  `json:"hint,omitempty"`
	// Problem is why the next hint isn't out yet.
	Problem string `json:"problem,omitempty"`
	// Stopped is when an error stopped this agent until the owner resumes it.
	Stopped time.Time `json:"stopped,omitzero"`
}

type HintState struct {
	At       time.Time `json:"at"`
	Messages int       `json:"messages"`
	LastID   string    `json:"last_id"`
	// Accepted is false when Bridge can't know whether the app has the hint.
	Accepted bool   `json:"accepted"`
	Run      string `json:"run"`
	// Session is set while Bridge follows the hint's Codex run.
	Session string `json:"session,omitempty"`
	Opened  bool   `json:"opened,omitempty"`
}

// Position orders messages by accepted time, then ID.
type Position struct {
	AcceptedAt string `json:"accepted_at"`
	MessageID  string `json:"message_id"`
}

// home is the folder for Bridge's own files.
func home() (string, error) {
	if dir := os.Getenv("MESHIMIZE_BRIDGE_HOME"); dir != "" {
		return dir, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "meshimize-bridge"), nil
}

func configPath(dir string) string { return filepath.Join(dir, "config.json") }
func statePath(dir string) string  { return filepath.Join(dir, "state.json") }

func loadConfig(dir string) (*Config, error) {
	c := &Config{}
	if err := readJSON(configPath(dir), c); err != nil {
		return nil, err
	}
	if c.Agents == nil {
		c.Agents = map[string]*Agent{}
	}
	return c, nil
}

func loadState(dir string) (*State, error) {
	s := &State{}
	err := readJSON(statePath(dir), s)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if s.Agents == nil {
		s.Agents = map[string]*AgentState{}
	}
	return s, nil
}

func readJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	// Windows refuses to read a file at the moment it is replaced.
	for try := 0; err != nil && !errors.Is(err, fs.ErrNotExist) && try < 20; try++ {
		time.Sleep(25 * time.Millisecond)
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

// writeJSON replaces a private file in one step, so a crash leaves the old or the new one.
func writeJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(append(data, '\n'))
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	// Another program, such as a virus scanner, can hold the file for a moment.
	for try := 0; ; try++ {
		if err = os.Rename(tmp.Name(), path); err == nil || try == 20 {
			return err
		}
		time.Sleep(25 * time.Millisecond)
	}
}
