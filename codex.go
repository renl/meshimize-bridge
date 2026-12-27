package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

var sessionID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// findCodex looks each time, because the desktop app moves with each update.
func findCodex(configured string) (string, error) {
	name := configured
	if name == "" {
		name = desktopCodex()
	}
	if name == "" {
		name = "codex"
	}
	path, err := exec.LookPath(name)
	if err != nil {
		return "", errors.New("Codex wasn't found on this computer")
	}
	// Windows cuts a script's arguments off at the first line break.
	if ext := strings.ToLower(filepath.Ext(path)); ext == ".cmd" || ext == ".bat" {
		return "", errors.New("Bridge found only a script that starts Codex, and needs codex.exe itself")
	}
	return path, nil
}

// errUnclear means that Codex may or may not have the message.
var errUnclear = errors.New("Codex stopped without a clear result")

// queueCodex adds text to a session. Codex runs it after any work in progress.
func queueCodex(ctx context.Context, codex, session, text string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Once Codex starts, let it finish, so that the result is known.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, codex, "queue", "--thread", session, "--message", text)
	hideWindow(cmd)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("Codex didn't start: %w", err)
	}
	err := cmd.Wait()
	if err == nil {
		return nil
	}
	// Codex's own error text can repeat the message or a path, so keep only the code.
	// Windows gives a crash a large exit code.
	if exit := (*exec.ExitError)(nil); ctx.Err() == nil && errors.As(err, &exit) && exit.Exited() && uint32(exit.ExitCode()) < 256 {
		return fmt.Errorf("Codex didn't accept the message (exit code %d)", exit.ExitCode())
	}
	return errUnclear
}

// appServer is one short conversation with Codex's local app server.
type appServer struct {
	in    io.WriteCloser
	lines chan []byte
	next  int
	stop  func()
}

func openAppServer(ctx context.Context, codex string) (*appServer, error) {
	ctx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(ctx, codex, "app-server")
	hideWindow(cmd)
	in, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	s := &appServer{in: in, lines: make(chan []byte)}
	go func() {
		defer close(s.lines)
		reader := bufio.NewReader(out)
		for {
			line, err := reader.ReadBytes('\n')
			if err != nil {
				return
			}
			select {
			case s.lines <- line:
			case <-ctx.Done():
				return
			}
		}
	}()
	s.stop = sync.OnceFunc(func() {
		in.Close()
		// Closing its input ends the app server. Stop it if it stays.
		time.AfterFunc(2*time.Second, cancel)
		for range s.lines {
		}
		cmd.Wait()
		cancel()
	})
	info := map[string]string{"name": "meshimize_bridge", "title": "Meshimize Bridge", "version": version}
	if err := s.call("initialize", map[string]any{"clientInfo": info}, nil); err != nil {
		s.stop()
		return nil, err
	}
	if err := s.write(map[string]any{"method": "initialized"}); err != nil {
		s.stop()
		return nil, err
	}
	return s, nil
}

func (s *appServer) write(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = s.in.Write(append(data, '\n'))
	return err
}

func (s *appServer) call(method string, params, out any) error {
	s.next++
	if err := s.write(map[string]any{"id": s.next, "method": method, "params": params}); err != nil {
		return err
	}
	timeout := time.NewTimer(20 * time.Second)
	defer timeout.Stop()
	for {
		var line []byte
		var open bool
		select {
		case line, open = <-s.lines:
		case <-timeout.C:
		}
		if !open {
			return errors.New("Codex didn't answer")
		}
		var reply struct {
			ID     *int            `json:"id"`
			Method string          `json:"method"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		// Anything else is a notification or a question that Bridge never answers.
		if json.Unmarshal(line, &reply) != nil || reply.ID == nil || reply.Method != "" || *reply.ID != s.next {
			continue
		}
		if reply.Error != nil {
			return fmt.Errorf("Codex doesn't support %s", method)
		}
		if out == nil {
			return nil
		}
		return json.Unmarshal(reply.Result, out)
	}
}

type codexSession struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Folder    string `json:"cwd"`
	UpdatedAt int64  `json:"updatedAt"`
}

// Title is the session's name, or the end of its ID. Codex also gives the first
// message, but that is private.
func (s codexSession) Title() string {
	if name := printable(s.Name, 60); name != "" {
		return name
	}
	return "Unnamed, ID ends in " + printable(s.ID[max(0, len(s.ID)-8):], 8)
}

func listSessions(ctx context.Context, codex string) ([]codexSession, error) {
	s, err := openAppServer(ctx, codex)
	if err != nil {
		return nil, err
	}
	defer s.stop()
	var page struct {
		Data []codexSession `json:"data"`
	}
	params := map[string]any{"limit": 20, "sortKey": "updated_at", "modelProviders": []string{}}
	return page.Data, s.call("thread/list", params, &page)
}

type codexTurn struct {
	Status      string `json:"status"`
	CompletedAt *int64 `json:"completedAt"`
	Items       []struct {
		Type    string `json:"type"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	} `json:"items"`
}

// running is needed because Codex reports a turn that another process is still
// running as interrupted. Only its missing end time shows the difference.
func (t codexTurn) running() bool { return t.CompletedAt == nil }

func (t codexTurn) has(messageID string) bool {
	for _, item := range t.Items {
		if item.Type != "userMessage" {
			continue
		}
		for _, part := range item.Content {
			if strings.Contains(part.Text, `"`+messageID+`"`) {
				return true
			}
		}
	}
	return false
}

type hintRun struct {
	Started bool
	Busy    bool
	// Status is Codex's word for how the turn ended, or empty while it runs.
	Status string
}

// findRun looks for the turn with this message ID among the session's latest ones.
func (s *appServer) findRun(session, messageID string) (hintRun, error) {
	var page struct {
		Data []codexTurn `json:"data"`
	}
	params := map[string]any{"threadId": session, "limit": 20, "sortDirection": "desc", "itemsView": "summary"}
	if err := s.call("thread/turns/list", params, &page); err != nil {
		return hintRun{}, err
	}
	run := hintRun{Busy: len(page.Data) > 0 && page.Data[0].running()}
	for _, turn := range page.Data {
		if turn.has(messageID) {
			run.Started = true
			if !turn.running() {
				run.Status = turn.Status
			}
			break
		}
	}
	return run, nil
}

// printable keeps text from another program from controlling the terminal.
func printable(text string, limit int) string {
	text = strings.Join(strings.FieldsFunc(text, func(r rune) bool { return r < 32 || r == 127 || r >= 0x80 && r < 0xa0 }), " ")
	if runes := []rune(text); len(runes) > limit {
		text = strings.TrimSpace(string(runes[:limit])) + "…"
	}
	return strings.TrimSpace(text)
}
