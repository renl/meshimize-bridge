package main

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"
)

func agentName(id string, agent *Agent, state *State) string {
	if st := state.Agents[id]; st != nil && st.Name != "" {
		return st.Name
	}
	if agent != nil && agent.Name != "" {
		return agent.Name
	}
	return id
}

// status shows only what Bridge knows. It never shows a login or secret.
func status(dir string, out io.Writer) error {
	config, err := settings(dir)
	if err != nil {
		return err
	}
	state, err := loadState(dir)
	if err != nil && len(config.Sources) == 0 {
		return err
	}
	running := isRunning(dir)
	if config.Login != "" {
		fmt.Fprintf(out, "Meshimize Bridge %s on %s\n", version, printable(config.Name, 80))
	} else {
		fmt.Fprintf(out, "Meshimize Bridge %s\n", version)
	}
	for _, id := range slices.Sorted(maps.Keys(config.Sources)) {
		source := config.Sources[id]
		fmt.Fprintf(out, "\nMCP Events %s\n", printable(id, 80))
		if source == nil || source.Agent.Codex == nil {
			fmt.Fprintln(out, "  Incomplete settings. Run setup events --replace ID")
			continue
		}
		fmt.Fprintf(out, "  %s · %q → %s\n", printable(source.Label, 80), source.Type.Name, source.Agent.destination())
		if source.Agent.Paused {
			fmt.Fprintln(out, "  Paused. Live-only events can be missed.")
		}
		if !running {
			fmt.Fprintln(out, "  Bridge isn't running. Run meshimize-bridge restart. Last saved status follows.")
		}
		fmt.Fprintf(out, "  %s\n", readEventStatus(dir, id))
	}
	if config.Login == "" && len(config.Sources) > 0 {
		return nil
	}
	if len(config.Sources) > 0 {
		fmt.Fprintln(out, "\nMeshimize direct messages")
	}
	if err != nil {
		return errors.New("couldn't read Meshimize delivery status")
	}
	fmt.Fprintf(out, "Listening: %s\n", listening(state, running))
	if running && state.Version != version {
		fmt.Fprintln(out, "Bridge still runs another version. To use this one, run meshimize-bridge restart")
	}

	ids := slices.Collect(maps.Keys(state.Agents))
	if len(ids) == 0 {
		ids = slices.Collect(maps.Keys(config.Agents))
	}
	slices.SortFunc(ids, func(a, b string) int {
		return strings.Compare(agentName(a, config.Agents[a], state)+a, agentName(b, config.Agents[b], state)+b)
	})
	for _, id := range ids {
		fmt.Fprintf(out, "\n%s\n", printable(agentName(id, config.Agents[id], state), 80))
		agentStatus(out, config.Agents[id], state.Agents[id], state.Ended)
	}
	return nil
}

func listening(state *State, running bool) string {
	switch {
	// An Events source can keep Bridge running after the Meshimize login ends.
	case state.Problem == errRemoved.Error():
		return "No. " + sentence(errRemoved) + " To set it up again, run meshimize-bridge setup"
	case state.Problem == errReplaced.Error():
		return "No. " + sentence(errReplaced) + " To use this one instead, run meshimize-bridge resume"
	case running && !state.Listening.IsZero():
		return "Yes, since " + clock(state.Listening)
	case running && state.Problem != "":
		return "No, trying again. " + sentence(errors.New(state.Problem))
	case running:
		return "Connecting"
	}
	return "No, Bridge isn't running. To start it, run meshimize-bridge resume"
}

func agentStatus(out io.Writer, agent *Agent, st *AgentState, ended []string) {
	line := func(name, value string) { fmt.Fprintf(out, "  %-14s %s\n", name+":", value) }
	if agent == nil || !agent.ready() {
		fmt.Fprintln(out, "  Not set up. Run meshimize-bridge setup")
		return
	}
	line("Wakes", agent.destination())
	switch {
	case agent.OneWayEvents == "":
	case slices.Contains(ended, agent.OneWayEvents):
		line("Events", "Off, because this agent was removed from Bridge and added again. To turn them on, run meshimize-bridge setup")
	default:
		line("Events", "One-way events are on")
	}
	if st == nil {
		st = &AgentState{}
	}
	switch {
	case agent.Paused:
		line("Paused", "Yes. To wake it again, run meshimize-bridge resume")
	case st.Stopped.After(agent.Resumed):
		line("Paused", sentence(errors.New(st.Problem))+" When it's fixed, run meshimize-bridge resume")
	case st.Problem == limitProblem:
		until := time.Now().Add(hourlyWait(st.Runs, agent.limit()))
		line(limitProblem, fmt.Sprintf("Until %s, at %d an hour", clock(until), agent.limit()))
	case st.Problem != "":
		line("Trying again", sentence(errors.New(st.Problem)))
	}
	if st.Hint == nil {
		line("Hint accepted", "None yet")
		return
	}
	accepted, count := "Unknown", fmt.Sprintf("%d messages", st.Hint.Messages)
	if st.Hint.Accepted {
		accepted = "Yes"
	}
	if st.Hint.Messages == 1 {
		count = "1 message"
	}
	line("Hint accepted", fmt.Sprintf("%s, %s, %s, last ID %s", accepted, clock(st.Hint.At), count, st.Hint.LastID))
	run := st.Hint.Run
	switch waiting := st.Hint.Session != ""; {
	case run == runWaiting:
		run += ". It starts when the Codex session is open and free"
	case run == runNotReported && waiting:
		run += ". Bridge waits up to an hour before it wakes this agent again"
	case run == runUnknown && waiting:
		run += " so far. Bridge keeps checking for up to an hour"
	}
	line("Agent ran", run)
}

func (a *Agent) destination() string {
	if a.Codex == nil {
		// The rest of the address can hold a key.
		address, _, _ := strings.Cut(a.Webhook.URL, "?")
		return "Webhook " + printable(address, 200)
	}
	return "Codex session " + a.Codex.Session
}

func clock(at time.Time) string {
	at = at.Local()
	if at.Format(time.DateOnly) == time.Now().Format(time.DateOnly) {
		return at.Format("15:04:05")
	}
	return at.Format("2 Jan 15:04")
}
