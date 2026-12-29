package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The two subscription sides use the same MCP endpoint. The test server
// checks the request, including the headers that a gateway would route on.
type eventRequest struct {
	ID     any    `json:"id"`
	Method string `json:"method"`
	Params struct {
		Meta      map[string]any `json:"_meta"`
		Name      string         `json:"name"`
		Cursor    *string        `json:"cursor"`
		Arguments map[string]any `json:"arguments"`
	} `json:"params"`
}

const issueInput = `{"type":"object","properties":{"project":{"type":"string","x-mcp-header":"Project"}},"required":["project"],"additionalProperties":false}`
const issuePayload = `{"type":"object","properties":{"title":{"type":"string"},"score":{"type":"integer"}},"required":["title"],"additionalProperties":false}`

func issueType() eventType {
	return eventType{Name: "issue.created", InputSchema: json.RawMessage(issueInput), PayloadSchema: json.RawMessage(issuePayload)}
}
func issueArgs() map[string]any { return map[string]any{"project": "blue"} }

func rpcReply(w http.ResponseWriter, id any, result map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	result["resultType"] = "complete"
	json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func eventsFixture(t *testing.T, token string, stream func(http.ResponseWriter, *http.Request, eventRequest)) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		var q eventRequest
		if r.Method != "POST" || r.URL.Path != "/mcp" || r.URL.RawQuery != "" || json.NewDecoder(r.Body).Decode(&q) != nil || q.ID == nil {
			t.Error("bad MCP request")
			w.WriteHeader(400)
			return
		}
		auth := ""
		if token != "" {
			auth = "Bearer " + token
		}
		if r.Header.Get("Authorization") != auth || r.Header.Get("Cookie") != "" {
			t.Error("wrong credential scope")
			w.WriteHeader(401)
			return
		}
		const version = "2026-07-28"
		accept := r.Header.Get("Accept")
		if q.Params.Meta["io.modelcontextprotocol/protocolVersion"] != version || q.Params.Meta["io.modelcontextprotocol/clientCapabilities"] == nil || r.Header.Get("MCP-Protocol-Version") != version || r.Header.Get("Mcp-Method") != q.Method || !strings.Contains(accept, "application/json") || !strings.Contains(accept, "text/event-stream") {
			t.Error("missing HTTP or request metadata")
		}
		if r.Header.Get("Mcp-Name") != q.Params.Name {
			t.Error("wrong name header")
		}
		switch q.Method {
		case "server/discover":
			rpcReply(w, q.ID, map[string]any{"supportedVersions": []string{version}, "capabilities": map[string]any{"extensions": map[string]any{"io.modelcontextprotocol/events": map[string]any{}}}})
		case "events/list":
			entry := map[string]any{"name": "issue.created", "delivery": []string{"push"}, "inputSchema": json.RawMessage(issueInput), "payloadSchema": json.RawMessage(issuePayload)}
			// A page without an eligible descriptor must not end discovery.
			if q.Params.Cursor == nil {
				entry["name"] = "only.poll"
				entry["delivery"] = []string{"poll"}
				rpcReply(w, q.ID, map[string]any{"events": []any{entry}, "nextCursor": "p2"})
				return
			}
			if *q.Params.Cursor != "p2" {
				t.Error("wrong list cursor")
			}
			rpcReply(w, q.ID, map[string]any{"events": []any{entry}})
		case "events/stream":
			if q.Params.Name != "issue.created" || r.Header.Get("Mcp-Param-Project") != "blue" || q.Params.Arguments["project"] != "blue" {
				t.Error("wrong stream route or arguments")
			}
			stream(w, r, q)
		default:
			t.Error("unexpected RPC")
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

// No SSE event: line. Split JSON across two data lines and send a comment.
func sendFrame(w http.ResponseWriter, id any, kind string, p map[string]any) {
	p["_meta"] = map[string]any{"io.modelcontextprotocol/subscriptionId": id}
	body, _ := json.Marshal(p)
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, ": comment\r\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/events/%s\",\r\ndata:\"params\":%s}\r\n\r\n", kind, body)
	w.(http.Flusher).Flush()
}
func sendReady(w http.ResponseWriter, id, cursor any, truncated bool) {
	sendFrame(w, id, "active", map[string]any{"cursor": cursor, "truncated": truncated, "heartbeatMs": 30000})
}
func issue(id string, title, cursor any) map[string]any {
	return map[string]any{"name": "issue.created", "eventId": id, "timestamp": "2026-10-15T12:15:01Z", "data": map[string]any{"title": title, "extra": "unapproved"}, "cursor": cursor}
}

func TestEventsTLSDiscoveryAndStream(t *testing.T) {
	token := rand.Text()
	done := errors.New("test completed")
	srv := httptest.NewTLSServer(eventsFixture(t, token, func(w http.ResponseWriter, r *http.Request, q eventRequest) {
		if q.Params.Cursor == nil || *q.Params.Cursor != "resume" {
			t.Error("lost starting cursor")
		}
		sendReady(w, q.ID, "resume", false)
		sendFrame(w, q.ID, "event", issue("first", "valid", "1"))
		sendFrame(w, q.ID, "event", issue("bad", false, "2"))
		sendFrame(w, q.ID, "error", map[string]any{"error": map[string]any{"code": -32603, "message": token}})
		sendFrame(w, q.ID, "heartbeat", map[string]any{"cursor": "3"})
		sendReady(w, q.ID, "4", true)
		sendFrame(w, q.ID, "event", issue("last", "ok", "5"))
	}))
	defer srv.Close()
	original := eventTransport
	eventTransport = srv.Client().Transport.(*http.Transport)
	defer func() { eventTransport = original }()
	endpoint := srv.URL + "/mcp"
	types, err := listEventTypes(t.Context(), endpoint, token)
	must(t, err)
	equal(t, "usable descriptors", len(types), 1)
	equal(t, "selected type", types[0].Name, "issue.created")
	if validateEventArgs(types[0], map[string]any{"project": 123}) == nil {
		t.Fatal("invalid filters accepted")
	}
	must(t, validateEventArgs(types[0], issueArgs()))
	var seen []string
	cursor := "resume"
	err = streamEvents(t.Context(), endpoint, token, types[0], issueArgs(), &cursor, func(f eventFrame) error {
		seen = append(seen, f.Kind)
		if f.Kind == "active" && len(seen) > 1 && !f.Truncated {
			t.Fatal("gap lost")
		}
		if f.ID == "last" {
			return done
		}
		return nil
	})
	if !errors.Is(err, done) {
		t.Fatalf("unexpected stream end %v", err)
	}
	equal(t, "frames", strings.Join(seen, ","), "active,event,invalid,error,heartbeat,active,event")
}

func TestEventsRejectUnsafeTargetsAndRedirects(t *testing.T) {
	for _, endpoint := range []string{"http://example.com/mcp", "http://localhost/mcp", "https://user:pass@example.com", "https://example.com/mcp?a=b", "https://example.com/mcp#fragment", "file:///mcp"} {
		if validateEndpoint(endpoint, false) == nil {
			t.Errorf("accepted %q", endpoint)
		}
	}
	must(t, validateEndpoint("http://[::1]:8080/mcp", false))
	must(t, validateEndpoint("https://example.com/mcp", true))
	if validateEndpoint("http://127.0.0.1/mcp", true) == nil {
		t.Fatal("HTTP token accepted")
	}
	var leaks atomic.Int32
	token := rand.Text()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp" {
			leaks.Add(1)
			return
		}
		http.Redirect(w, r, "/other", 307)
	}))
	defer srv.Close()
	old := eventTransport
	eventTransport = srv.Client().Transport.(*http.Transport)
	defer func() { eventTransport = old }()
	_, err := listEventTypes(t.Context(), srv.URL+"/mcp", token)
	if err == nil || strings.Contains(err.Error(), token) || leaks.Load() != 0 {
		t.Fatal("redirect followed or credentials disclosed")
	}
}

func TestEventsRejectIncorrectStreams(t *testing.T) {
	for _, bad := range []string{"before-ready", "wrong-subscription", "oversized", "revoked"} {
		t.Run(bad, func(t *testing.T) {
			srv := httptest.NewServer(eventsFixture(t, "", func(w http.ResponseWriter, r *http.Request, q eventRequest) {
				if bad != "before-ready" {
					sendReady(w, q.ID, nil, false)
				}
				switch bad {
				case "wrong-subscription":
					sendFrame(w, "other", "event", issue("no", "wrong", nil))
				case "oversized":
					sendFrame(w, q.ID, "event", issue("big", strings.Repeat("x", 270<<10), nil))
				case "before-ready":
					sendFrame(w, q.ID, "event", issue("early", "early", nil))
				case "revoked":
					sendFrame(w, q.ID, "terminated", map[string]any{"error": map[string]any{"code": -32024, "message": "private-error-body"}})
				}
			}))
			defer srv.Close()
			err := streamEvents(t.Context(), srv.URL+"/mcp", "", issueType(), issueArgs(), nil, func(f eventFrame) error {
				if f.Kind == "event" {
					t.Fatal("bad event accepted")
				}
				return nil
			})
			var failure *eventError
			if !errors.As(err, &failure) || !failure.Stop || strings.Contains(err.Error(), "private-error-body") {
				t.Fatalf("did not stop safely: %v", err)
			}
		})
	}
}

func TestEventsCorrelatedEndAndSilence(t *testing.T) {
	for _, mode := range []string{"complete", "wrong-result", "wrong-stream", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			srv := httptest.NewServer(eventsFixture(t, "", func(w http.ResponseWriter, r *http.Request, q eventRequest) {
				sendFrame(w, q.ID, "active", map[string]any{"heartbeatMs": 30, "cursor": "start"})
				if mode == "timeout" {
					<-r.Context().Done()
					return
				}
				id, sub := q.ID, q.ID
				if mode == "wrong-result" {
					id = "unknown"
				}
				if mode == "wrong-stream" {
					sub = "unknown"
				}
				data, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"resultType": "complete", "_meta": map[string]any{"io.modelcontextprotocol/subscriptionId": sub}}})
				fmt.Fprintf(w, "data: %s\n\n", data)
			}))
			defer srv.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			start := time.Now()
			err := streamEvents(ctx, srv.URL+"/mcp", "", issueType(), issueArgs(), nil, func(f eventFrame) error { equal(t, "only readiness", f.Kind, "active"); return nil })
			if mode == "timeout" && (ctx.Err() != nil || time.Since(start) < 90*time.Millisecond) {
				t.Fatal("missed heartbeat deadline")
			}
			if (mode == "complete" || mode == "timeout") && !errors.Is(err, eventDisconnect) {
				t.Fatalf("should reconnect: %v", err)
			}
			if strings.HasPrefix(mode, "wrong") && !errors.Is(err, badEventEnvelope) {
				t.Fatalf("did not reject mismatch: %v", err)
			}
		})
	}
}

func TestEventsSchemaBoundaries(t *testing.T) {
	for _, raw := range []string{
		"{\"$ref\":\"https://schema.invalid/other\"}",
		"{\"$ref\":\"file:///nonexistent.json\"}",
	} {
		if _, _, err := eventSchema(json.RawMessage(raw)); err == nil {
			t.Fatal("accepted an external reference")
		}
	}
	if eventTransport.Proxy != nil || eventTransport.TLSClientConfig != nil && eventTransport.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("transport used ambient proxy or disabled validation")
	}
	h, err := eventHeaders(issueType(), map[string]any{"project": "\n"})
	must(t, err)
	equal(t, "encoded header", h.Get("Mcp-Param-Project"), "=?base64?Cg==?=")
	for _, raw := range []string{
		"{\"type\":\"object\",\"properties\":{\"a\":{\"type\":\"number\",\"x-mcp-header\":\"qty\"}}}",
		"{\"type\":\"object\",\"properties\":{\"a\":{\"type\":\"string\",\"x-mcp-header\":\"Key\"},\"b\":{\"type\":\"string\",\"x-mcp-header\":\"KEY\"}}}",
	} {
		typ := issueType()
		typ.InputSchema = json.RawMessage(raw)
		if _, err := eventHeaders(typ, map[string]any{}); err == nil {
			t.Fatal("invalid annotations")
		}
	}
}

func TestEventsPreserveFilterPrecisionAcrossSettings(t *testing.T) {
	const large = "9007199254740993"
	src := &EventSource{Type: issueType()}
	src.Type.InputSchema = json.RawMessage("{\"type\":\"object\",\"properties\":{\"id\":{\"type\":\"integer\",\"const\":" + large + "},\"threshold\":{\"type\":\"number\"}},\"required\":[\"id\",\"threshold\"]}")
	input := "{\"id\":" + large + ",\"threshold\":0.1234567890123456789}"
	con := newConsole(t.Context(), strings.NewReader(input+"\n\n"), io.Discard)
	must(t, chooseEventData(con, src, ""))
	dir, id := eventsHome(t, src)
	cfg, err := loadConfig(dir)
	must(t, err)
	args := cfg.Sources[id].Arguments
	b, err := json.Marshal(args)
	must(t, err)
	equal(t, "exact numeric filters", string(b), input)
	args["id"] = json.Number("9007199254740992")
	if validateEventArgs(src.Type, args) == nil {
		t.Fatal("rounded neighbor passed exact const")
	}
	if !echoesEventToken([]byte(input), large) {
		t.Fatal("changed reflected numeric token")
	}
}

func TestEventsRejectOutOfRangeNumbers(t *testing.T) {
	const schema = `{"type":"object","properties":{"score":{"type":"number","minimum":0}}}`
	for _, raw := range []string{"1e1000001", "1E-1000001", strings.Repeat("9", 1025)} {
		bad := strings.Replace(schema, `"minimum":0`, `"minimum":`+raw, 1)
		if _, _, err := eventSchema(json.RawMessage(bad)); err == nil {
			t.Fatal("out-of-range schema accepted")
		}
		src := disposableSource("http://127.0.0.1/mcp")
		src.Type.InputSchema = json.RawMessage(`{"type":"object","properties":{"scores":{"type":"array","items":{"type":"number","minimum":0}}}}`)
		src.Arguments = map[string]any{"scores": []any{json.Number(raw)}}
		dir, id := eventsHome(t, src)
		cfg, err := loadConfig(dir)
		must(t, err)
		if validateEventArgs(src.Type, cfg.Sources[id].Arguments) == nil {
			t.Fatal("out-of-range filter accepted after reload")
		}
	}

	// The token check examines the whole envelope. An invalid data field
	// still counts as a single skip, even with authentication and replay.
	token := rand.Text()
	srv := httptest.NewTLSServer(eventsFixture(t, token, func(w http.ResponseWriter, r *http.Request, q eventRequest) {
		sendReady(w, q.ID, "start", false)
		bad := issue("bad", nil, "1")
		bad["data"] = map[string]any{"score": json.Number("1e1000001")}
		sendFrame(w, q.ID, "event", bad)
		sendFrame(w, q.ID, "event", bad)
		next := issue("next", nil, "2")
		next["data"] = map[string]any{"score": json.Number("9007199254740993")}
		sendFrame(w, q.ID, "event", next)
	}))
	defer srv.Close()
	original := eventTransport
	eventTransport = srv.Client().Transport.(*http.Transport)
	defer func() { eventTransport = original }()
	src := disposableSource(srv.URL + "/mcp")
	src.Type.PayloadSchema = json.RawMessage(schema)
	src.Fields = []string{"score"}
	dir, id := eventsHome(t, src)
	l := eventListener{ctx: t.Context(), source: src, id: id, state: &eventState{}, tracker: &Bridge{dir: dir}}
	err := streamEvents(t.Context(), src.Endpoint, token, src.Type, src.Arguments, nil, l.receive)
	if !errors.Is(err, eventDisconnect) {
		t.Fatalf("expected normal stream end, got %v", err)
	}
	st, err := loadEventState(dir, id)
	must(t, err)
	if st.Invalid != 1 || st.Pending != 1 || st.Cursor == nil || *st.Cursor != "1" {
		t.Fatal("invalid event not skipped once or progress passed the pending event")
	}
	if l.pending[0].item.Fields["score"] != json.Number("9007199254740993") {
		t.Fatal("lost precision after the invalid event")
	}
}

func TestEventsExactIntegerInWake(t *testing.T) {
	const number = "9007199254740993"
	srv := httptest.NewServer(eventsFixture(t, "", func(w http.ResponseWriter, r *http.Request, q eventRequest) {
		sendReady(w, q.ID, nil, false)
		item := issue("id", "large", nil)
		item["data"] = map[string]any{"title": "large", "score": json.Number(number)}
		sendFrame(w, q.ID, "event", item)
	}))
	defer srv.Close()
	source := disposableSource(srv.URL + "/mcp")
	source.Fields = []string{"score"}
	dir, id := eventsHome(t, source)
	l := eventListener{ctx: t.Context(), source: source, id: id, state: &eventState{}, tracker: &Bridge{dir: dir}}
	done := errors.New("checked")
	err := streamEvents(t.Context(), source.Endpoint, "", source.Type, source.Arguments, nil, func(f eventFrame) error {
		if err := l.receive(f); err != nil {
			return err
		}
		if f.Kind == "active" {
			return nil
		}
		equal(t, "integer field passes schema", f.Kind, "event")
		_, msg := l.prepare("codex")
		if !strings.Contains(msg, "\"score\":"+number+"}") {
			t.Fatal("event integer changed or converted to string")
		}
		return done
	})
	if !errors.Is(err, done) {
		t.Fatalf("expected a validated event, got %v", err)
	}
}

func TestEventsCancelledStream(t *testing.T) {
	closed := make(chan struct{})
	srv := httptest.NewServer(eventsFixture(t, "", func(w http.ResponseWriter, r *http.Request, q eventRequest) {
		sendReady(w, q.ID, nil, false)
		<-r.Context().Done()
		close(closed)
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	streamEvents(ctx, srv.URL+"/mcp", "", issueType(), issueArgs(), nil, func(f eventFrame) error { cancel(); return nil })
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("stream still open")
	}
}

func TestEventsUnauthenticatedErrors(t *testing.T) {
	secret := rand.Text()
	for _, code := range []int{401, 403} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
			io.WriteString(w, secret)
		}))
		_, err := listEventTypes(t.Context(), srv.URL+"/mcp", "")
		srv.Close()
		var failure *eventError
		if !errors.As(err, &failure) || !failure.Reapprove || strings.Contains(err.Error(), secret) {
			t.Fatal("authorization error exposed upstream text")
		}
	}
}
