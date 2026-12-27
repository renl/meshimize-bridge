package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// console asks questions one line at a time.
type console struct {
	in   *bufio.Reader
	out  io.Writer
	open func(url string) error
}

func newConsole(in io.Reader, out io.Writer) *console {
	return &console{bufio.NewReader(in), out, openURL}
}

func (c *console) say(format string, args ...any) { fmt.Fprintf(c.out, format+"\n", args...) }

// ask returns the default for an empty answer.
func (c *console) ask(question, fallback string) (string, error) {
	fmt.Fprint(c.out, question+" ")
	line, err := c.in.ReadString('\n')
	if err != nil {
		return "", errors.New("setup stopped. Agents that were already set up are saved")
	}
	if line = strings.TrimSpace(line); line == "" {
		return fallback, nil
	}
	return line, nil
}

// choose asks until it gets a number from 1 to count.
func (c *console) choose(count, fallback int) (int, error) {
	for {
		answer, err := c.ask(fmt.Sprintf("Number [%d]:", fallback), strconv.Itoa(fallback))
		if err != nil {
			return 0, err
		}
		if n, err := strconv.Atoi(answer); err == nil && n >= 1 && n <= count {
			return n, nil
		}
		c.say("Enter a number from 1 to %d.", count)
	}
}

func setup(ctx context.Context, dir string, args []string, c *console) error {
	flags := flag.NewFlagSet("setup", flag.ContinueOnError)
	flags.SetOutput(c.out)
	server := flags.String("server", "", "the Meshimize server, normally "+defaultServer)
	codex := flags.String("codex", "", "where codex is, if Bridge can't find it")
	limit := flags.Int("max-per-hour", 0, "the most runs an hour for each agent, normally 30")
	err := flags.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil || flags.NArg() > 0 {
		return errors.New("setup doesn't know that option. Run meshimize-bridge setup --help")
	}
	config, err := loadConfig(dir)
	if errors.Is(err, fs.ErrNotExist) {
		config, err = &Config{Server: defaultServer, Agents: map[string]*Agent{}}, nil
	}
	if err != nil {
		return err
	}
	address := strings.TrimRight(*server, "/")
	moved := address != "" && address != config.Server
	if moved {
		config.Server = address
	}
	if !safeServer(config.Server) {
		return errors.New("the server's address must start with https://")
	}
	if *codex != "" {
		if config.CodexPath, err = filepath.Abs(*codex); err != nil {
			return err
		}
	}

	c.say("Bridge wakes an agent when it gets a direct message. If your app can already")
	c.say("subscribe to Meshimize events, use that instead. Using both wakes the agent twice.")
	c.say("")
	session, err := connect(ctx, dir, config, moved, c)
	if err != nil {
		return err
	}
	config.Name = session.Name
	for _, named := range session.Agents {
		agent := config.Agents[named.ID]
		if agent == nil {
			agent = &Agent{}
		}
		agent.Name = named.Name
		if *limit > 0 {
			agent.MaxPerHour = *limit
		}
		if err := chooseDestination(ctx, dir, config, named.ID, agent, c); err != nil {
			return err
		}
		if agent.ready() {
			agent.Resumed = time.Now()
			config.Agents[named.ID] = agent
		} else {
			delete(config.Agents, named.ID)
		}
		// Save after each agent, so that stopping halfway keeps what is done.
		if err := writeJSON(configPath(dir), config); err != nil {
			return err
		}
	}
	return finishSetup(ctx, dir, config, c)
}

// safeServer keeps the login on an encrypted connection, except to this computer.
func safeServer(address string) bool {
	u, err := url.Parse(address)
	if err != nil || u.Host == "" {
		return false
	}
	host := u.Hostname()
	return u.Scheme == "https" || u.Scheme == "http" && (host == "localhost" || host == "127.0.0.1" || host == "::1")
}

// connect reuses a login that still works. Otherwise it asks the owner to approve a new one.
func connect(ctx context.Context, dir string, config *Config, moved bool, c *console) (*Session, error) {
	if secret, err := loadSecret(dir, loginKey()); err == nil && !moved {
		session, err := newAPI(config.Server, secret).Session(ctx)
		if err == nil && session.Status == "approved" {
			c.say("Already connected as %s.", printable(session.Name, 80))
			c.say("To add or remove agents, open Connected apps on the Meshimize website.")
			c.say("")
			return session, nil
		}
		if err != nil && !errors.Is(err, errRemoved) {
			return nil, err
		}
	}
	name, _ := os.Hostname()
	if name == "" {
		name = "My computer"
	}
	request, err := newAPI(config.Server, "").Start(ctx, name)
	if err != nil {
		return nil, err
	}
	if !safeServer(request.ApprovalURL) {
		return nil, errors.New("Meshimize sent an approval link that Bridge can't open")
	}
	c.say("Open this page, check that it shows the code %s, and choose your agents:", printable(request.Code, 20))
	c.say("  %s", printable(request.ApprovalURL, 500))
	c.say("")
	c.say("Waiting for your approval. The code works for %d minutes.", max(request.ExpiresIn/60, 1))
	c.open(request.ApprovalURL) // The link is on screen if this fails.

	api := newAPI(config.Server, request.Secret)
	for sleep(ctx, 2*time.Second) {
		session, err := api.Session(ctx)
		if errors.Is(err, errRemoved) {
			return nil, errors.New("the request was denied or expired. To try again, run meshimize-bridge setup")
		}
		if err != nil || session.Status != "approved" {
			continue
		}
		// A copy that runs with an older login has to end first.
		inFile, err := false, stopRunning(dir)
		if err == nil {
			err = writeJSON(configPath(dir), config)
		}
		if err == nil {
			inFile, err = saveSecret(dir, loginKey(), request.Secret)
		}
		if err != nil {
			// Without its login here, this Bridge would only block its agents.
			api.Remove(ctx)
			return nil, fmt.Errorf("couldn't save the login: %w", err)
		}
		c.say("Connected as %s.", printable(session.Name, 80))
		if inFile {
			c.say("Bridge can't use a credential store here. The login is in a file that only you can read:")
			c.say("  %s", secretsPath(dir))
		}
		c.say("")
		return session, nil
	}
	return nil, errors.New("setup stopped")
}

func chooseDestination(ctx context.Context, dir string, config *Config, id string, agent *Agent, c *console) error {
	c.say("Where should Bridge wake %s?", printable(agent.Name, 80))
	c.say("  1. A Codex session")
	c.say("  2. A webhook on this computer or your private network, such as Hermes")
	c.say("  3. Nowhere for now")
	count, fallback := 3, 1
	if agent.ready() {
		count, fallback = 4, 4
		c.say("  4. Keep %s", agent.destination())
	}
	choice, err := c.choose(count, fallback)
	if err != nil {
		return err
	}
	switch choice {
	case 1:
		err = chooseCodex(ctx, config, agent, c)
	case 2:
		err = chooseWebhook(dir, id, agent, c)
	case 3:
		agent.Codex, agent.Webhook = nil, nil
	}
	if err == nil && agent.Webhook == nil {
		err = deleteSecrets(dir, webhookKey(id))
	}
	c.say("")
	return err
}

func chooseCodex(ctx context.Context, config *Config, agent *Agent, c *console) error {
	path, err := findCodex(config.CodexPath)
	if err != nil {
		c.say("%s If it's installed, run: meshimize-bridge setup --codex <path>", sentence(err))
		return nil
	}
	sessions, err := listSessions(ctx, path)
	if err != nil {
		c.say("Bridge couldn't list your sessions. %s", sentence(err))
	}
	for i, s := range sessions {
		c.say("  %d. %s", i+1, s.Title())
		c.say("     %s, %s", clock(time.Unix(s.UpdatedAt, 0)), printable(s.Folder, 100))
	}
	chosen := &Codex{}
	for chosen.Session == "" {
		answer, err := c.ask("Session number or ID:", "")
		if err != nil {
			return err
		}
		if n, err := strconv.Atoi(answer); err == nil && n >= 1 && n <= len(sessions) {
			chosen.Session, chosen.Title = sessions[n-1].ID, sessions[n-1].Title()
		} else if sessionID.MatchString(answer) {
			chosen.Session = answer
		}
	}
	c.say("Each wake is a normal Codex run. It uses your plan and keeps the session's permissions.")
	c.say("Any accepted contact can write to this agent, so use a session with limited permissions.")
	answer, err := c.ask("If the session isn't open, may Bridge open it? This can bring Codex to the front. [Y/n]", "y")
	if err != nil {
		return err
	}
	chosen.KeepClosed = strings.HasPrefix(strings.ToLower(answer), "n")

	current := agent.Instruction
	if current == "" {
		current = defaultInstruction
	}
	c.say("What should the agent do with new messages? Press Enter to keep this:")
	c.say("  %s", printable(current, 1000))
	answer, err = c.ask(">", current)
	if err != nil {
		return err
	}
	if agent.Instruction = printable(answer, 1000); agent.Instruction == defaultInstruction {
		agent.Instruction = ""
	}
	agent.Codex, agent.Webhook = chosen, nil
	return nil
}

func chooseWebhook(dir, id string, agent *Agent, c *console) error {
	address := ""
	for address == "" {
		answer, err := c.ask("Webhook address:", "")
		if err != nil {
			return err
		}
		if err := checkWebhookURL(answer); err != nil {
			c.say("%s", sentence(err))
			continue
		}
		address = answer
	}
	secret := newWebhookSecret()
	if _, err := saveSecret(dir, webhookKey(id), secret); err != nil {
		return fmt.Errorf("couldn't save the webhook secret: %w", err)
	}
	agent.Codex, agent.Webhook = nil, &Webhook{URL: address}
	c.say("Copy this signing secret into the app that receives the webhook. Bridge won't show it again:")
	c.say("  %s", secret)
	c.say("That app decides what the agent does with new messages. Each wake can use paid model capacity.")
	_, err := c.ask("Press Enter when you've copied it.", "")
	return err
}

func finishSetup(ctx context.Context, dir string, config *Config, c *console) error {
	if len(config.Agents) == 0 {
		c.say("No agent has a place to be woken yet. When you're ready, run meshimize-bridge setup")
		return nil
	}
	program, err := os.Executable()
	if err != nil {
		return err
	}
	if !ownFolder() {
		if err := addStartup(program); err != nil {
			c.say("Bridge won't start by itself when you sign in: %v", err)
		}
	}
	if !isRunning(dir) {
		if err := launch(); err != nil {
			return fmt.Errorf("Bridge didn't start: %w", err)
		}
	}
	for range 80 {
		if !sleep(ctx, 250*time.Millisecond) {
			break
		}
		if state, err := loadState(dir); err == nil && !state.Listening.IsZero() && isRunning(dir) {
			c.say("Bridge is listening. To see what it does, run meshimize-bridge status")
			return nil
		}
	}
	return errors.New("Bridge is set up but isn't listening yet. Run meshimize-bridge status")
}
