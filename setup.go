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
	ctx       context.Context
	in        *bufio.Reader
	out       io.Writer
	open      func(url string) error
	readToken func() (string, error)
	connected time.Time
}

func newConsole(ctx context.Context, in io.Reader, out io.Writer) *console {
	c := &console{ctx: ctx, in: bufio.NewReader(in), out: out, open: openURL}
	c.readToken = func() (string, error) { return maskedToken(in, c) }
	return c
}

func (c *console) say(format string, args ...any) { fmt.Fprintf(c.out, format+"\n", args...) }

// ask returns the default for an empty answer.
func (c *console) ask(question, fallback string) (string, error) {
	fmt.Fprint(c.out, question+" ")
	lines := make(chan string, 1)
	go func() {
		defer close(lines)
		if line, err := c.in.ReadString('\n'); err == nil {
			lines <- strings.TrimSpace(line)
		}
	}()
	// Ctrl+C doesn't end a read on every system.
	select {
	case line, ok := <-lines:
		if ok && line == "" {
			return fallback, nil
		}
		if ok {
			return line, nil
		}
	case <-c.ctx.Done():
	}
	return "", errors.New("setup stopped. Agents that were already set up are saved")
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
	if len(args) > 0 && args[0] == "events" {
		return setupEvents(ctx, dir, args[1:], c)
	}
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
	if config.Server == "" && config.Login == "" {
		config.Server = defaultServer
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
		before, agent := config.Agents[named.ID], &Agent{}
		if before != nil {
			*agent = *before
		}
		agent.Name = named.Name
		if *limit > 0 {
			agent.MaxPerHour = *limit
		}
		err := chooseDestination(ctx, dir, config, agent, c)
		if err == nil {
			err = chooseEvents(before, agent, named.Assignment, c)
		}
		if err != nil {
			if agent.webhookKey() != before.webhookKey() {
				deleteSecrets(dir, agent.webhookKey())
			}
			return err
		}
		if agent.ready() {
			agent.Resumed = time.Now()
			config.Agents[named.ID] = agent
		} else {
			delete(config.Agents, named.ID)
		}
		// Save after each agent, so that stopping halfway keeps what is done. The
		// old webhook secret works until then.
		unused := before.webhookKey()
		err = writeJSON(configPath(dir), config)
		if err != nil {
			unused = agent.webhookKey()
		}
		if before.webhookKey() != agent.webhookKey() && deleteSecrets(dir, unused) != nil {
			c.say("An unused webhook secret is still in your credential store.")
		}
		if err != nil {
			return fmt.Errorf("couldn't save the settings: %w", err)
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
	if secret, err := loadSecret(dir, config.Login); err == nil && !moved {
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
	c.say("If this page doesn't come back after you sign in, open the link again.")
	c.say("")
	c.say("Waiting for your approval. The code works for %d minutes.", max(request.ExpiresIn/60, 1))
	c.open(request.ApprovalURL) // The link is on screen if this fails.

	api := newAPI(config.Server, request.Secret)
	end := time.Now().Add(time.Duration(min(request.ExpiresIn, 3600)) * time.Second)
	const pause = 2 * time.Second
	for wait := pause; sleep(ctx, wait); {
		last := time.Now().After(end)
		session, err := api.Session(ctx)
		wait = pause
		if limited := (limitedError{}); errors.As(err, &limited) {
			wait = max(wait, limited.after)
		}
		if errors.Is(err, errRemoved) || last && (err != nil || session.Status != "approved") {
			return nil, errors.New("the request was denied or expired. To try again, run meshimize-bridge setup")
		}
		if err != nil || session.Status != "approved" {
			continue
		}
		before := config.Login
		key, inFile, err := saveSecret(dir, "login", request.Secret)
		if err == nil {
			config.Login = key
			c.connected = time.Now()
			err = writeJSON(configPath(dir), config)
		}
		if err != nil {
			// Without its login here, this Bridge would only block its agents.
			api.Remove(context.WithoutCancel(ctx))
			deleteSecrets(dir, key)
			return nil, fmt.Errorf("couldn't save the login: %w", err)
		}
		// With independent event sources only the Meshimize worker restarts.
		if len(config.Sources) == 0 {
			if err := waitStopped(dir); err != nil {
				return nil, err
			}
		}
		if deleteSecrets(dir, before) != nil {
			c.say("The older login is still in your credential store, but it isn't used.")
		}
		c.say("Connected as %s.", printable(session.Name, 80))
		if inFile {
			c.sayInFile("login", dir)
		}
		c.say("")
		return session, nil
	}
	return nil, errors.New("setup stopped")
}

func (c *console) sayInFile(what, dir string) {
	c.say("Bridge can't use a credential store here. The %s is in a file that only you can read:", what)
	c.say("  %s", secretsPath(dir))
}

// chooseDestination changes the agent only when a choice is complete.
func chooseDestination(ctx context.Context, dir string, config *Config, agent *Agent, c *console) error {
	for {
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
		done := true
		switch choice {
		case 1:
			done, err = chooseCodex(ctx, config, agent, c)
		case 2:
			done, err = chooseWebhook(dir, agent, c)
		case 3:
			agent.Codex, agent.Webhook = nil, nil
		}
		c.say("")
		if done || err != nil {
			return err
		}
	}
}

// chooseEvents asks whether this destination can read one-way events. An answer
// counts only for this destination and this assignment. An older server gives no
// assignment, and then there is nothing to ask.
func chooseEvents(before, agent *Agent, assignment string, c *console) error {
	on := assignment != "" && before != nil && before.OneWayEvents == assignment && before.sameDestination(agent)
	agent.OneWayEvents = ""
	if assignment == "" || !agent.ready() {
		return nil
	}
	c.say("Bridge can also wake %s for one-way events, such as a finished build. They come from", printable(agent.Name, 80))
	c.say("Event sources on Meshimize. The agent can't reply to them.")
	c.say("First ask the agent, in its own app, to call list_dm_inbox with include_event_sources set to true.")
	c.say("If that doesn't work, choose no.")
	question, fallback := "Did that work, and should Bridge wake it for one-way events? [y/N]", "n"
	if on {
		question, fallback = "Keep waking it for one-way events? [Y/n]", "y"
	}
	answer, err := c.ask(question, fallback)
	if err != nil {
		return err
	}
	c.say("")
	if strings.HasPrefix(strings.ToLower(answer), "y") {
		agent.OneWayEvents = assignment
	}
	return nil
}

// chooseCodex reports whether the owner chose a session.
func chooseCodex(ctx context.Context, config *Config, agent *Agent, c *console) (bool, error) {
	chosen, err := chooseSession(ctx, config, c)
	if err != nil || chosen == nil {
		return false, err
	}
	c.say("Any accepted contact can write to this agent, so use a session with limited permissions.")
	answer, err := c.ask("If the session isn't open, may Bridge open it? This can bring Codex to the front. [Y/n]", "y")
	if err != nil {
		return false, err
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
		return false, err
	}
	if agent.Instruction = printable(answer, 1000); agent.Instruction == defaultInstruction {
		agent.Instruction = ""
	}
	agent.Codex, agent.Webhook = chosen, nil
	return true, nil
}

func chooseSession(ctx context.Context, config *Config, c *console) (*Codex, error) {
	path, err := findCodex(config.CodexPath)
	if err != nil {
		c.say("%s If it's installed, run setup again with --codex <path>.", sentence(err))
		return nil, nil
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
		answer, err := c.ask("Session number or ID, or Enter to go back:", "")
		if err != nil || answer == "" {
			return nil, err
		}
		if n, err := strconv.Atoi(answer); err == nil && n >= 1 && n <= len(sessions) {
			answer = sessions[n-1].ID
		}
		if sessionID.MatchString(answer) {
			chosen.Session = answer
		}
	}
	c.say("Each wake is a normal Codex run. It uses your plan and keeps the session's permissions.")
	return chosen, nil
}

// chooseWebhook reports whether the owner set up a webhook. Nothing is stored
// until they have confirmed that they copied the secret.
func chooseWebhook(dir string, agent *Agent, c *console) (bool, error) {
	address := ""
	for address == "" {
		answer, err := c.ask("Webhook address, or Enter to go back:", "")
		if err != nil || answer == "" {
			return false, err
		}
		if err := checkWebhookURL(answer); err != nil {
			c.say("%s", sentence(err))
			continue
		}
		address = answer
	}
	secret := newWebhookSecret()
	c.say("Copy this signing secret into the app that receives the webhook. Bridge won't show it again:")
	c.say("  %s", secret)
	c.say("That app decides what the agent does with new messages. Each wake can use paid model capacity.")
	if _, err := c.ask("Press Enter when you've copied it.", ""); err != nil {
		return false, err
	}
	key, inFile, err := saveSecret(dir, "webhook", secret)
	if err != nil {
		return false, fmt.Errorf("couldn't save the webhook secret: %w", err)
	}
	if inFile {
		c.sayInFile("signing secret", dir)
	}
	agent.Codex, agent.Webhook = nil, &Webhook{URL: address, Key: key}
	return true, nil
}

func finishSetup(ctx context.Context, dir string, config *Config, c *console) error {
	if len(config.Agents) == 0 && len(config.Sources) == 0 {
		c.say("No agent has a place to be woken yet. When you're ready, run meshimize-bridge setup")
		return nil
	}
	if err := startSetup(dir, c); err != nil {
		return err
	}
	return waitListening(ctx, dir, c.connected, c.out)
}

func startSetup(dir string, c *console) error {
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
		c.connected = time.Now()
		if err := launch(); err != nil {
			return fmt.Errorf("Bridge didn't start: %w", err)
		}
	}
	return nil
}
