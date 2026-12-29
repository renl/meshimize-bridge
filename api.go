package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// API calls the five Meshimize routes that accept a Bridge login.
type API struct {
	Server string
	Secret string
	client *http.Client
	reopen chan struct{}
}

func newAPI(server, secret string) *API {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 15 * time.Second
	return &API{
		Server: strings.TrimRight(server, "/"),
		Secret: secret,
		reopen: make(chan struct{}, 1),
		client: &http.Client{
			Transport: transport,
			// The login goes only to the server the owner chose.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

var (
	// errRemoved means that the server doesn't know this login any more.
	errRemoved = errors.New("this Bridge's approval was removed")
	// errNotSelected means that the agent isn't on this Bridge any more.
	errNotSelected = errors.New("this agent was removed from Bridge")
	// errReplaced means that another running copy uses the same login.
	errReplaced = errors.New("another copy of Bridge took over")
)

type limitedError struct{ after time.Duration }

func (e limitedError) Error() string { return "Meshimize asked Bridge to slow down" }

type NamedAgent struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Assignment changes when an agent is added to a Bridge again. Older servers
	// don't send it.
	Assignment string `json:"assignment_id,omitempty"`
}

type Request struct {
	Secret      string `json:"secret"`
	Code        string `json:"code"`
	ApprovalURL string `json:"approval_url"`
	ExpiresIn   int    `json:"expires_in"`
}

type Session struct {
	Status string       `json:"status"`
	Name   string       `json:"name"`
	Agents []NamedAgent `json:"agents"`
}

type Waiting struct {
	Messages    []Position `json:"messages"`
	More        bool       `json:"more"`
	PossibleGap bool       `json:"possible_gap"`
}

func (a *API) Start(ctx context.Context, name string) (*Request, error) {
	out := &Request{}
	return out, a.call(ctx, "POST", "", map[string]string{"name": name}, out)
}

func (a *API) Session(ctx context.Context) (*Session, error) {
	out := &Session{}
	return out, a.call(ctx, "GET", "?include_event_sources=true", nil, out)
}

func (a *API) Remove(ctx context.Context) error { return a.call(ctx, "DELETE", "", nil, nil) }

// Waiting lists direct messages, and one-way events too with a confirmed assignment.
func (a *API) Waiting(ctx context.Context, agent string, after Position, events string) (*Waiting, error) {
	query := url.Values{"accepted_at": {after.AcceptedAt}, "message_id": {after.MessageID}}
	if events != "" {
		query.Set("include_event_sources", events)
	}
	out := &Waiting{}
	return out, a.call(ctx, "GET", "/agents/"+url.PathEscape(agent)+"/waiting?"+query.Encode(), nil, out)
}

func (a *API) call(ctx context.Context, method, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	res, err := a.send(ctx, method, path, in)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(out)
}

func (a *API) send(ctx context.Context, method, path string, in any) (*http.Response, error) {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.Server+"/api/v1/bridge"+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "meshimize-bridge/"+version)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if a.Secret != "" {
		req.Header.Set("Authorization", "Bearer "+a.Secret)
	}
	res, err := a.client.Do(req)
	if err != nil {
		// The full error repeats the whole request address.
		if wrapped := (*url.Error)(nil); errors.As(err, &wrapped) {
			err = wrapped.Err
		}
		return nil, fmt.Errorf("couldn't reach Meshimize: %w", err)
	}
	if res.StatusCode/100 == 2 {
		return res, nil
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusUnauthorized:
		return nil, errRemoved
	case http.StatusForbidden:
		return nil, errNotSelected
	case http.StatusTooManyRequests:
		seconds, _ := strconv.Atoi(res.Header.Get("Retry-After"))
		return nil, limitedError{time.Duration(max(seconds, 1)) * time.Second}
	}
	return nil, fmt.Errorf("Meshimize answered %d", res.StatusCode)
}

// Event is one server-sent event.
type Event struct {
	Name string
	Data json.RawMessage
}

// Reopen ends the current stream, so that Run opens a new one.
func (a *API) Reopen() {
	select {
	case a.reopen <- struct{}{}:
	default:
	}
}

// Stream passes each event to handle until the stream ends. It gives up when
// nothing arrives for three heartbeats. The assignments also get notices of
// one-way events. If one of them ended, the server refuses the whole stream.
func (a *API) Stream(ctx context.Context, events []string, handle func(Event) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	path := "/stream"
	if len(events) > 0 {
		path += "?" + url.Values{"include_event_sources[]": events}.Encode()
	}
	res, err := a.send(ctx, "GET", path, nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()

	silence := 30 * time.Second
	quiet := func() { cancel(errors.New("the connection went quiet")) }
	watchdog := time.AfterFunc(silence, quiet)
	defer watchdog.Stop()

	go func() {
		select {
		case <-ctx.Done():
		case <-a.reopen:
			cancel(errors.New("the settings changed"))
		}
	}()

	lines := bufio.NewScanner(res.Body)
	lines.Buffer(nil, 1<<20)
	var event Event
	for lines.Scan() {
		line := lines.Text()
		if name, ok := strings.CutPrefix(line, "event: "); ok {
			event.Name = name
		} else if data, ok := strings.CutPrefix(line, "data: "); ok {
			event.Data = json.RawMessage(data)
		} else if line == "" && event.Name != "" {
			if event.Name == "ready" {
				var ready struct {
					Heartbeat int `json:"heartbeat_ms"`
				}
				if json.Unmarshal(event.Data, &ready) == nil && ready.Heartbeat > 0 {
					silence = 3 * time.Duration(ready.Heartbeat) * time.Millisecond
				}
			}
			watchdog.Reset(silence)
			if err := handle(event); err != nil {
				return err
			}
			event = Event{}
		}
	}
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	if err := lines.Err(); err != nil {
		return err
	}
	return errors.New("the connection closed")
}
