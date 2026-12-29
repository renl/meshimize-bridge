package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/zalando/go-keyring"
	"golang.org/x/term"
)

// Events tokens never use the login's file fallback, even in a custom home.
// Only the native Windows credential-store backend is supported here.
const eventService = keyringService + "-events"

var (
	eventStoreSupported = runtime.GOOS == "windows"
	eventKeyringGet     = keyring.Get
	errEventStore       = errors.New("MCP Events tokens require the Windows credential store. No file fallback is available")
	errEventStoreBusy   = errors.New("Waiting for the Windows credential store.")
	errEventToken       = errors.New("the MCP Events token is missing or invalid")
	errCancelledSetup   = errors.New("setup cancelled. Existing settings are unchanged")
)

func maskedToken(in io.Reader, c *console) (string, error) {
	file, ok := in.(*os.File)
	if !ok || !term.IsTerminal(int(file.Fd())) || c.in.Buffered() != 0 {
		return "", errors.New("a bearer token requires an interactive terminal with hidden input")
	}
	fmt.Fprint(c.out, "Bearer token (hidden): ")
	b, err := term.ReadPassword(int(file.Fd()))
	fmt.Fprintln(c.out)
	defer clear(b)
	if err != nil {
		return "", errors.New("couldn't read a hidden bearer token. Check the terminal and try again")
	}
	return string(b), nil
}

// Bind the random key to the exact approved endpoint as well. Editing the URL
// cannot direct a previously saved token to a different address.
func eventAccount(s *EventSource) string {
	return fmt.Sprintf("%s-%x", s.Key, sha256.Sum256([]byte(s.Endpoint)))
}

func eventToken(source *EventSource) (string, error) {
	if source.Key == "" {
		return "", nil
	}
	if !eventStoreSupported || os.Getenv("MESHIMIZE_BRIDGE_SECRETS") == "file" {
		return "", errEventStore
	}
	if validateEndpoint(source.Endpoint, true) != nil {
		return "", errEventToken
	}
	token, err := eventKeyringGet(eventService, eventAccount(source))
	if err != nil && !errors.Is(err, keyring.ErrNotFound) {
		return "", errEventStoreBusy
	}
	if err != nil || !eventBearer.MatchString(token) {
		return "", errEventToken
	}
	return token, nil
}

func deleteEventToken(source *EventSource) error {
	if source.Key == "" {
		return nil
	}
	if eventStoreSupported {
		err := keyring.Delete(eventService, eventAccount(source))
		if err == nil || errors.Is(err, keyring.ErrNotFound) {
			return nil
		}
	}
	return errors.New("couldn't delete the token from the Windows credential store")
}

// A missing file has no digest, including when setup starts in a new home.
func eventSettingsDigest(dir string) ([32]byte, error) {
	data, err := os.ReadFile(configPath(dir))
	if errors.Is(err, fs.ErrNotExist) {
		return [32]byte{}, nil
	}
	return sha256.Sum256(data), err
}

func setupEvents(ctx context.Context, dir string, args []string, c *console) error {
	flags := flag.NewFlagSet("setup events", flag.ContinueOnError)
	flags.SetOutput(io.Discard) // Never repeat unknown options or their values.
	codex := flags.String("codex", "", "path to Codex")
	session := flags.String("session", "", "Codex session ID")
	limit := flags.Int("max-per-hour", defaultMaxPerHour, "wake limit")
	replace := flags.String("replace", "", "source ID")
	err := flags.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		c.say("meshimize-bridge setup events [--codex PATH] [--session UUID] [--max-per-hour N] [--replace ID]")
		return nil
	}
	if err != nil || flags.NArg() != 0 || *limit < 1 || (*session != "" && !sessionID.MatchString(*session)) {
		return errors.New("invalid setup options. Run meshimize-bridge setup events --help")
	}
	original, err := eventSettingsDigest(dir)
	if err != nil {
		return err
	}
	config, err := loadConfig(dir)
	if errors.Is(err, fs.ErrNotExist) {
		config = &Config{Sources: map[string]*EventSource{}, Agents: map[string]*Agent{}}
	} else if err != nil {
		return err
	}
	before := config.Sources[*replace]
	if *replace != "" && before == nil {
		return errors.New("unknown source ID. Run meshimize-bridge status")
	}
	if *codex != "" {
		path, err := filepath.Abs(*codex)
		if err != nil {
			return errors.New("invalid path to Codex")
		}
		if (config.Login != "" || len(config.Sources) > 0) && config.CodexPath != path {
			return errors.New("this Bridge already has a Codex location. Omit --codex to keep it")
		}
		config.CodexPath = path
	}

	source := &EventSource{Agent: Agent{MaxPerHour: *limit}}
	token, err := confirmEndpoint(c, source)
	if err != nil {
		return err
	}
	types, err := listEventTypes(ctx, source.Endpoint, token)
	if err != nil {
		return err
	}
	if len(types) == 0 {
		return errors.New("the server offers no supported push events")
	}
	c.say("Choose one event type. Server-provided names are external data.")
	for i, t := range types {
		c.say("  %d. %q", i+1, t.Name)
	}
	choice, err := c.choose(len(types), 1)
	if err != nil {
		return err
	}
	source.Type = types[choice-1]
	if err := chooseEventData(c, source, token); err != nil {
		return err
	}
	if err := chooseEventDestination(ctx, config, c, source, token, *session); err != nil {
		return err
	}
	if *replace != "" {
		c.say("This replaces source %s, drops its pending events and starts from now.", *replace)
	}
	if err := confirmSource(c, source); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	id := rand.Text()
	delete(config.Sources, *replace)
	config.Sources[id] = source
	// Another command could have changed settings during the prompts.
	current, err := eventSettingsDigest(dir)
	if err != nil {
		return err
	}
	if current != original {
		return errors.New("Bridge settings changed during setup. Run setup events again to review the current settings")
	}
	if err := saveSource(ctx, dir, config, source, token); err != nil {
		return err
	}
	c.say("Saved source ID %s. Check it with meshimize-bridge status.", id)
	if before != nil {
		if err := cleanupSource(dir, *replace, before, c.out); err != nil {
			return err
		}
	}
	if err := startSetup(dir, c); err != nil {
		return err
	}
	for range 80 {
		if !sleep(ctx, 250*time.Millisecond) {
			break
		}
		if eventListening(dir, id, c.connected) && isRunning(dir) {
			c.say("Listening for the approved MCP event.")
			return nil
		}
	}
	return errors.New("the source is saved but isn't listening yet. Run meshimize-bridge status")
}

// Store a credential only after final approval. A failed save must leave the
// previous approval usable and must not strand an unreferenced token.
func saveSource(ctx context.Context, dir string, config *Config, source *EventSource, token string) (err error) {
	if source.Key != "" {
		defer func() {
			if err != nil {
				err = errors.Join(err, deleteEventToken(source))
			}
		}()
		if keyring.Set(eventService, eventAccount(source), token) != nil {
			return errEventStore
		}
		if saved, err := eventToken(source); err != nil || saved != token {
			return errEventStore
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return writeJSON(configPath(dir), config)
}

func confirmed(c *console, question string) error {
	answer, err := c.ask(question+" [y/N]", "")
	if err != nil {
		return err
	}
	if strings.EqualFold(answer, "yes") || strings.EqualFold(answer, "y") {
		return nil
	}
	return errCancelledSetup
}

func confirmEndpoint(c *console, source *EventSource) (string, error) {
	c.say("Use non-sensitive labels, URLs, filters and instructions. Enter a token only at the hidden prompt.")
	label, err := c.ask("Source label:", "")
	if err != nil {
		return "", err
	}
	source.Label = printable(label, 80)
	if source.Label == "" {
		return "", errors.New("a source label is required")
	}
	address, err := c.ask("Exact MCP endpoint (HTTPS, or anonymous HTTP on a loopback IP):", "")
	if err != nil {
		return "", err
	}
	c.say("  1. Anonymous\n  2. Fixed bearer token (HTTPS only)")
	mode, err := c.choose(2, 1)
	if err != nil {
		return "", err
	}
	if err := validateEndpoint(address, mode == 2); err != nil {
		return "", err
	}
	source.Endpoint = address
	auth := "anonymous access"
	if mode == 2 {
		if !eventStoreSupported || os.Getenv("MESHIMIZE_BRIDGE_SECRETS") == "file" {
			return "", errEventStore
		}
		source.Key = rand.Text()
		if _, err := keyring.Get(eventService, eventAccount(source)); !errors.Is(err, keyring.ErrNotFound) {
			return "", errEventStore
		}
		auth = "a fixed bearer token"
	}
	if err := confirmed(c, fmt.Sprintf("Discover events at %q using %s?", address, auth)); err != nil {
		return "", err
	}
	if mode == 1 {
		return "", nil
	}
	token, err := c.readToken()
	if err != nil {
		return "", err
	}
	if !eventBearer.MatchString(token) || strings.Contains(source.Label, token) || strings.Contains(address, token) {
		return "", errors.New("enter a valid bearer token only at the hidden prompt")
	}
	return token, nil
}

// Keep numeric filters exact across configuration reloads as well as setup.
func (s *EventSource) UnmarshalJSON(raw []byte) error {
	type saved EventSource
	if !decodeEventJSON(raw, (*saved)(s)) {
		return errors.New("couldn't read the saved event source")
	}
	return nil
}

func chooseEventData(c *console, s *EventSource, token string) error {
	var schema struct {
		Properties map[string]json.RawMessage
		Required   []string
	}
	if json.Unmarshal(s.Type.InputSchema, &schema) == nil && len(schema.Properties) != 0 {
		c.say("Filter names: %q. Required: %q.", slices.Sorted(maps.Keys(schema.Properties)), schema.Required)
	}
	raw, err := c.ask("Non-sensitive filters as a JSON object [{}]:", "{}")
	if err != nil {
		return err
	}
	if !decodeEventJSON([]byte(raw), &s.Arguments) || s.Arguments == nil {
		return errors.New("the filters must be a JSON object")
	}
	args, _ := json.Marshal(s.Arguments)
	if token != "" && strings.Contains(string(args), token) {
		return errors.New("the bearer token cannot be used in filters")
	}
	if err := validateEventArgs(s.Type, s.Arguments); err != nil {
		return err
	}
	fields := eventFields(s.Type)
	c.say("By default, only the source label, event type, count, times and a batch ID go to Codex.")
	c.say("Other programs can see queued text in process arguments. Codex keeps session history.")
	if len(fields) == 0 {
		return nil
	}
	c.say("Available scalar fields: %q.", fields)
	answer, err := c.ask("Optional non-sensitive field names, comma separated (Enter for none):", "")
	if err != nil || answer == "" {
		return err
	}
	for field := range strings.SplitSeq(answer, ",") {
		field = strings.TrimSpace(field)
		if field == "" || !slices.Contains(fields, field) {
			return errors.New("choose only listed scalar fields")
		}
		if !slices.Contains(s.Fields, field) {
			s.Fields = append(s.Fields, field)
		}
	}
	return nil
}

func chooseEventDestination(ctx context.Context, config *Config, c *console, source *EventSource, token, session string) error {
	c.say("Use a Codex session with limited permissions.")
	chosen := &Codex{Session: session}
	if session == "" {
		var err error
		chosen, err = chooseSession(ctx, config, c)
		if err != nil {
			return err
		}
		if chosen == nil {
			return errCancelledSetup
		}
	} else {
		if _, err := findCodex(config.CodexPath); err != nil {
			return err
		}
		c.say("Each wake is a normal Codex run. It uses your plan and keeps the session's permissions.")
	}
	answer, err := c.ask("May Bridge open the session if needed? Codex may come to the front. [y/N]", "")
	if err != nil {
		return err
	}
	chosen.KeepClosed = !(strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes"))
	source.Agent.Codex = chosen
	const summary = "Summarize these notifications for me. Don't take further action."
	c.say("What should the session do? Press Enter to keep this:")
	c.say("  %s", summary)
	answer, err = c.ask(">", summary)
	if err != nil {
		return err
	}
	if token != "" && strings.Contains(answer, token) {
		return errors.New("the bearer token cannot be used in instructions")
	}
	source.Agent.Instruction = printable(answer, 1000)
	return nil
}

func confirmSource(c *console, source *EventSource) error {
	mode := "anonymous"
	if source.Key != "" {
		mode = "fixed bearer token"
	}
	args, _ := json.Marshal(source.Arguments)
	c.say("\nSource %q at %q (%s)", source.Label, source.Endpoint, mode)
	c.say("Event %q · filters %s · extra fields %q", source.Type.Name, args, source.Fields)
	c.say("Codex session %s · up to %d wakes per hour", source.Agent.Codex.Session, source.Agent.limit())
	c.say("Your instruction: %q", source.Agent.Instruction)
	if source.Agent.Codex.KeepClosed {
		c.say("Closed sessions wait until you open them.")
	} else {
		c.say("Bridge may open Codex and bring it to the front.")
	}
	c.say("Bridge starts now. Closing, pausing or restarting it can miss live-only events.")
	if !ownFolder() {
		c.say("Bridge will also try to start when you sign in.")
	}
	return confirmed(c, "Enable this subscription?")
}

func cleanupSource(dir, id string, source *EventSource, out io.Writer) error {
	if source.Key != "" {
		fmt.Fprintln(out, "Bridge removes only its local token. Revoke it at the provider separately.")
	}
	return errors.Join(deleteEventToken(source), deleteEventState(dir, id))
}

func controlSource(dir, action, id string, skip bool, out io.Writer) error {
	config, err := settings(dir)
	if err != nil {
		return err
	}
	source := config.Sources[id]
	if source == nil {
		return errors.New("unknown source ID. Run meshimize-bridge status")
	}
	switch action {
	case "remove":
		if config.Login == "" && len(config.Sources) == 1 {
			return removeConfig(context.Background(), dir, config, out)
		}
		delete(config.Sources, id)
	case "pause":
		source.Agent.Paused = true
	case "resume":
		state, err := loadEventState(dir, id)
		if err != nil {
			return errors.New("couldn't read this source's progress")
		}
		if state.Blocked {
			return errors.New("this source needs fresh approval. Run setup events --replace ID")
		}
		if state.Sending != nil {
			if !source.Agent.Paused && !state.Listening.IsZero() && isRunning(dir) {
				return errors.New("a wake is still being submitted. Check status before resuming")
			}
			if !skip {
				return errors.New("Codex may already have a wake. Resuming skips the uncertain batch and may lose events. To accept this, use resume --source ID --skip-uncertain")
			}
		}
		source.Agent.Paused = false
		source.Agent.Resumed = time.Now()
	}
	if err := writeJSON(configPath(dir), config); err != nil {
		return err
	}
	switch action {
	case "remove":
		if err := cleanupSource(dir, id, source, out); err != nil {
			return err
		}
		fmt.Fprintln(out, "Source removed. Submitted turns can't be recalled.")
	case "pause":
		fmt.Fprintln(out, "Source paused. Submitted turns can't be recalled. Live-only events can be missed.")
	case "resume":
		if !isRunning(dir) {
			if err := launch(); err != nil {
				return fmt.Errorf("Bridge didn't start: %w", err)
			}
		}
		fmt.Fprintln(out, "Source resumed. Check meshimize-bridge status for listening and any gaps.")
	}
	return nil
}

// A restart can succeed for one provider while another is paused or offline.
func waitSources(ctx context.Context, dir string, config *Config, since time.Time, out io.Writer) error {
	for range 80 {
		if !sleep(ctx, 250*time.Millisecond) {
			break
		}
		if !isRunning(dir) {
			continue
		}
		active := config.Login != ""
		if active {
			if state, err := loadState(dir); err == nil && state.Listening.After(since) {
				fmt.Fprintln(out, "Bridge is listening for direct messages. Check meshimize-bridge status for each source.")
				return nil
			}
		}
		for id, source := range config.Sources {
			if !source.Agent.Paused {
				active = true
				if eventListening(dir, id, since) {
					fmt.Fprintln(out, "Bridge is listening for MCP events. Check meshimize-bridge status for each source.")
					return nil
				}
			}
		}
		if !active {
			fmt.Fprintln(out, "Bridge is running. All sources are paused.")
			return nil
		}
	}
	return errors.New("no provider has started listening yet. Run meshimize-bridge status")
}
