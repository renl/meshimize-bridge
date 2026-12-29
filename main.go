// Meshimize Bridge wakes agents on this computer for messages or MCP events.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"time"
)

// version is set when a release is built.
var version = "dev"

const usage = `Meshimize Bridge wakes your agents for direct messages or MCP events.

  meshimize-bridge setup           Connect to Meshimize and choose where to wake each agent
  meshimize-bridge setup events    Add an independent MCP Events source for Codex
  meshimize-bridge setup events --replace ID   Replace one source and start from now
  meshimize-bridge status          Show what Bridge is doing
  meshimize-bridge pause [agent]   Pause one or all Meshimize agents
  meshimize-bridge resume [agent]  Resume Meshimize agents and start Bridge
  meshimize-bridge pause --source ID   Pause one MCP Events source
  meshimize-bridge resume --source ID  Resume one source and start Bridge
  meshimize-bridge remove --source ID  Remove one source and its local credential
  meshimize-bridge restart         Start Bridge again, for example after an update
  meshimize-bridge remove --all    Disconnect all providers and delete Bridge's data

Setup starts Bridge now and at each sign-in. On a server without a sign-in, use
your own service manager to run: meshimize-bridge run
`

var (
	errRunning  = errors.New("Bridge is already running")
	errNotSetUp = errors.New("Bridge isn't set up. Run meshimize-bridge setup")
)

func main() {
	if info, ok := debug.ReadBuildInfo(); ok && version == "dev" && strings.HasPrefix(info.Main.Version, "v") {
		version = strings.TrimPrefix(info.Main.Version, "v")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := command(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, sentence(err))
		os.Exit(1)
	}
}

func command(ctx context.Context, args []string) error {
	dir, err := home()
	if err != nil {
		return err
	}
	name, rest := "help", []string{}
	if len(args) > 0 {
		name, rest = args[0], args[1:]
	}
	if name == "pause" || name == "resume" || name == "remove" {
		if len(rest) > 0 && rest[0] == "--source" {
			skip := name == "resume" && len(rest) == 3 && rest[2] == "--skip-uncertain"
			if (len(rest) != 2 && !skip) || rest[1] == "" {
				return errors.New("use --source with one source ID from meshimize-bridge status")
			}
			return controlSource(dir, name, rest[1], skip, os.Stdout)
		}
	}
	if name == "remove" && len(rest) == 1 && rest[0] == "--all" {
		return remove(ctx, dir, os.Stdout)
	}
	if len(rest) > 0 && name != "pause" && name != "resume" && name != "setup" {
		return fmt.Errorf("%s takes no options", name)
	}
	switch name {
	case "setup":
		return setup(ctx, dir, rest, newConsole(ctx, os.Stdin, os.Stdout))
	case "status":
		return status(dir, os.Stdout)
	case "pause", "resume":
		return pause(dir, strings.Join(rest, " "), name == "pause", os.Stdout)
	case "restart":
		return restart(ctx, dir, os.Stdout)
	case "remove":
		config, err := settings(dir)
		if err != nil {
			return err
		}
		if len(config.Sources) != 0 {
			return errors.New("use remove --source ID for one subscription or remove --all to disconnect every provider")
		}
		return removeConfig(ctx, dir, config, os.Stdout)
	case "run":
		return run(ctx, dir)
	case "start":
		return start(dir)
	case "version", "--version":
		fmt.Println("Meshimize Bridge", version)
		return nil
	case "help", "--help", "-h":
		fmt.Print(usage)
		return nil
	}
	return fmt.Errorf("unknown command %q. Run meshimize-bridge help", name)
}

func settings(dir string) (*Config, error) {
	config, err := loadConfig(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errNotSetUp
	}
	return config, err
}

// run is Bridge itself. It ends without an error when it shouldn't be restarted.
func run(ctx context.Context, dir string) error {
	config, err := settings(dir)
	if err != nil {
		return err
	}
	// A command that asks whether Bridge runs holds the lock for a moment.
	release, err := lock(lockPath(dir))
	for try := 0; errors.Is(err, errRunning) && try < 20; try++ {
		sleep(ctx, 50*time.Millisecond)
		release, err = lock(lockPath(dir))
	}
	if err != nil {
		return err
	}
	defer release()
	state, err := loadState(dir)
	if err != nil && len(config.Sources) == 0 {
		return err
	}
	err = runProviders(ctx, dir, config, state)
	if errors.Is(err, errRemoved) || errors.Is(err, errReplaced) || errors.Is(err, errSettingsGone) || errors.Is(err, errRestart) {
		log.Print(sentence(err))
		return nil
	}
	return err
}

// loadLogin waits for the credential store, which can still be locked right after sign-in.
func loadLogin(ctx context.Context, dir, key string) (string, error) {
	for {
		secret, err := loadSecret(dir, key)
		if err == nil || errors.Is(err, errNoSecret) {
			return secret, err
		}
		log.Print("Waiting for the credential store")
		if !sleep(ctx, 10*time.Second) {
			return "", ctx.Err()
		}
	}
}

func lockPath(dir string) string { return filepath.Join(dir, "running.lock") }

func isRunning(dir string) bool {
	release, err := lock(lockPath(dir))
	if err == nil {
		release()
	}
	return errors.Is(err, errRunning)
}

// start is for the startup entry.
func start(dir string) error {
	if isRunning(dir) {
		return nil
	}
	program, err := os.Executable()
	if err != nil {
		return err
	}
	return startDetached(program)
}

func startDetached(program string) error {
	cmd := exec.Command(program, "run")
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// ownFolder is a separate copy, for a test or a service. It has no startup entry.
func ownFolder() bool { return os.Getenv("MESHIMIZE_BRIDGE_HOME") != "" }

func launch() error {
	program, err := os.Executable()
	if err != nil {
		return err
	}
	if ownFolder() {
		return startDetached(program)
	}
	return startNow(program)
}

// restart ends the running Bridge and starts this program, which can be newer.
func restart(ctx context.Context, dir string, out io.Writer) error {
	config, err := settings(dir)
	if err != nil {
		return err
	}
	program, err := os.Executable()
	if err != nil {
		return err
	}
	// The startup entry can still name an older copy in another folder.
	if !ownFolder() && hasStartup() {
		if err := moveStartup(program); err != nil {
			fmt.Fprintf(out, "Bridge may not start by itself when you sign in: %v\n", err)
		}
	}
	if isRunning(dir) {
		config.Restarted = time.Now()
		if err := writeJSON(configPath(dir), config); err != nil {
			return err
		}
		if err := waitStopped(dir); err != nil {
			return err
		}
	}
	launched := time.Now()
	if err := launch(); err != nil {
		return fmt.Errorf("Bridge didn't start: %w", err)
	}
	if len(config.Sources) > 0 {
		return waitSources(ctx, dir, config, launched, out)
	}
	return waitListening(ctx, dir, launched, out)
}

// waitListening waits for the Bridge that was launched at that time, which must be
// this version. Without a time, any running Bridge will do.
func waitListening(ctx context.Context, dir string, launched time.Time, out io.Writer) error {
	for range 80 {
		if !sleep(ctx, 250*time.Millisecond) {
			break
		}
		if state, err := loadState(dir); err == nil && state.Listening.After(launched) && isRunning(dir) {
			if !launched.IsZero() && state.Version != version {
				program, _ := os.Executable()
				return fmt.Errorf("another copy of Bridge started, not this one (version %s). If a service starts Bridge, let it use %s", version, program)
			}
			fmt.Fprintln(out, "Bridge is listening. To see what it does, run meshimize-bridge status")
			return nil
		}
	}
	return errors.New("Bridge is set up but isn't listening yet. Run meshimize-bridge status")
}

// waitStopped is for after the settings were removed, got another login or asked
// for a restart. Each makes a running Bridge stop.
func waitStopped(dir string) error {
	for range 100 {
		if !isRunning(dir) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errors.New("the running Bridge didn't stop. End meshimize-bridge in your system's task manager, then try again")
}

func pause(dir, name string, paused bool, out io.Writer) error {
	config, err := settings(dir)
	if err != nil {
		return err
	}
	if len(config.Sources) != 0 && config.Login == "" {
		return errors.New("use --source followed by the source ID from meshimize-bridge status")
	}
	state, err := loadState(dir)
	if err != nil {
		return err
	}
	var chosen []*Agent
	for id, agent := range config.Agents {
		if name == "" || id == name || strings.EqualFold(agentName(id, agent, state), name) {
			chosen = append(chosen, agent)
		}
	}
	if name != "" && len(chosen) == 0 {
		return fmt.Errorf("Bridge doesn't wake an agent named %q", name)
	}
	if name != "" && len(chosen) > 1 {
		return fmt.Errorf("more than one agent is named %q. Use the agent's ID", name)
	}
	for _, agent := range chosen {
		agent.Paused = paused
		if !paused {
			agent.Resumed = time.Now()
		}
	}
	if err := writeJSON(configPath(dir), config); err != nil {
		return err
	}
	if paused {
		fmt.Fprintln(out, "Paused. New messages stay in the inbox for up to 24 hours.")
		return nil
	}
	if !isRunning(dir) {
		if err := launch(); err != nil {
			return fmt.Errorf("Bridge didn't start: %w", err)
		}
	}
	fmt.Fprintln(out, "Resumed.")
	return nil
}

func remove(ctx context.Context, dir string, out io.Writer) error {
	config, err := settings(dir)
	if err != nil {
		return err
	}
	return removeConfig(ctx, dir, config, out)
}

func removeConfig(ctx context.Context, dir string, config *Config, out io.Writer) error {
	var err error
	if config.Login != "" {
		secret, loginErr := loadSecret(dir, config.Login)
		err = loginErr
		if err == nil {
			err = newAPI(config.Server, secret).Remove(ctx)
		}
	}
	approvalLeft := err != nil && !errors.Is(err, errRemoved)

	if err := os.Remove(configPath(dir)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	stopErr := waitStopped(dir)
	var left []string
	if !ownFolder() && removeStartup() != nil {
		left = append(left, "the startup entry")
	}
	keys := []string{config.Login}
	for _, agent := range config.Agents {
		keys = append(keys, agent.webhookKey())
	}
	if (config.Login != "" || len(config.Agents) != 0) && deleteSecrets(dir, keys...) != nil {
		left = append(left, "its secrets in the credential store")
	}
	for id, source := range config.Sources {
		if err := cleanupSource(dir, id, source, out); err != nil {
			left = append(left, "all local data for source "+printable(id, 80))
		}
	}
	for _, path := range []string{statePath(dir), lockPath(dir)} {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			left = append(left, path)
		}
	}
	os.Remove(dir) // This only works when the folder is empty.

	if approvalLeft {
		fmt.Fprintln(out, "Meshimize couldn't be reached. Remove this Bridge in Connected apps on the Meshimize website as well.")
	}
	if stopErr != nil {
		return stopErr
	}
	if len(left) > 0 {
		return fmt.Errorf("Bridge couldn't delete %s", strings.Join(left, " or "))
	}
	fmt.Fprintln(out, "Bridge's data and startup entry are deleted. Your agents and their app connections didn't change.")
	return nil
}

// sentence makes an error readable as a line of its own.
func sentence(err error) string {
	text := strings.TrimRight(err.Error(), ".")
	if text == "" {
		return ""
	}
	return strings.ToUpper(text[:1]) + text[1:] + "."
}
