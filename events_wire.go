package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	eventsProtocol  = "2026-07-28"
	eventsExtension = "io.modelcontextprotocol/events"
	maxEventBytes   = 256 << 10
)

type eventFrame struct {
	Kind, ID  string
	Time      time.Time
	Data      map[string]any
	Cursor    *string
	Truncated bool
}

type eventError struct {
	Reason                   string
	Stop, Refresh, Reapprove bool
	RetryAfter               time.Duration
}

func (e *eventError) Error() string { return e.Reason }

func stopEvents(reason string) *eventError { return &eventError{Reason: reason, Stop: true} }

func reapproveEvents(reason string) *eventError {
	return &eventError{Reason: reason, Stop: true, Reapprove: true}
}

var (
	badEventEnvelope = stopEvents("invalid or mismatched MCP Events message")
	eventTooLarge    = stopEvents("MCP Events frame exceeds 256 KiB")
	eventDisconnect  = &eventError{Reason: "MCP Events connection closed or timed out"}
)

func validateEndpoint(endpoint string, bearer bool) error {
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.ContainsAny(endpoint, "?#") ||
		strings.HasSuffix(u.Host, ":") || u.String() != endpoint {
		return stopEvents("use an exact MCP endpoint without credentials, query or fragment")
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return stopEvents("invalid MCP endpoint port")
		}
	}
	if u.Scheme == "https" {
		return nil
	}
	if u.Scheme == "http" && !bearer && net.ParseIP(u.Hostname()).IsLoopback() {
		return nil
	}
	return stopEvents("use HTTPS, or anonymous HTTP on a literal loopback IP")
}

// A single RoundTrip never follows redirects or adds cookies. Leave Proxy
// unset, even when the system has configured HTTP(S)_PROXY.
var eventTransport = &http.Transport{
	ForceAttemptHTTP2:     true,
	TLSHandshakeTimeout:   15 * time.Second,
	ResponseHeaderTimeout: 20 * time.Second,
	IdleConnTimeout:       90 * time.Second,
}

func listEventTypes(ctx context.Context, endpoint, token string) ([]eventType, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	raw, err := eventCall(ctx, endpoint, token, "server/discover", map[string]any{}, http.Header{}, nil)
	if err != nil {
		return nil, err
	}
	var discovery struct {
		Capabilities      struct{ Extensions map[string]json.RawMessage }
		SupportedVersions []string
	}
	var settings map[string]any
	if json.Unmarshal(raw, &discovery) != nil ||
		json.Unmarshal(discovery.Capabilities.Extensions[eventsExtension], &settings) != nil || settings == nil ||
		(discovery.SupportedVersions != nil && !slices.Contains(discovery.SupportedVersions, eventsProtocol)) {
		return nil, stopEvents("server did not advertise compatible MCP Events")
	}
	var types []eventType
	seen := map[string]bool{}
	params := map[string]any{}
	for range 32 {
		raw, err := eventCall(ctx, endpoint, token, "events/list", params, http.Header{}, nil)
		if err != nil {
			return nil, err
		}
		var page struct {
			Events []struct {
				eventType
				Delivery []string
			}
			NextCursor *string
		}
		if json.Unmarshal(raw, &page) != nil || page.Events == nil {
			return nil, badEventEnvelope
		}
		for _, item := range page.Events {
			if item.Name == "" || !slices.Contains(item.Delivery, "push") {
				continue
			}
			if seen[item.Name] {
				return nil, stopEvents("ambiguous event name in discovery")
			}
			seen[item.Name] = true
			_, input, err := eventSchema(item.InputSchema)
			if err != nil {
				continue
			}
			if _, err := annotatedHeaders(input, nil); err != nil {
				continue
			}
			if _, _, err := eventSchema(item.PayloadSchema); err == nil {
				types = append(types, item.eventType)
			}
		}
		if page.NextCursor == nil {
			return types, nil
		}
		params = map[string]any{"cursor": *page.NextCursor}
	}
	return nil, stopEvents("event discovery exceeded 32 pages")
}

func streamEvents(ctx context.Context, endpoint, token string, t eventType, args map[string]any, cursor *string, emit func(eventFrame) error) error {
	if args == nil {
		args = map[string]any{}
	}
	headers, err := eventHeaders(t, args)
	if err != nil {
		return err
	}
	headers.Set("Mcp-Name", mcpHeaderValue(t.Name))
	payload, doc, err := eventSchema(t.PayloadSchema)
	if err != nil {
		return err
	}
	properties, _ := doc["properties"].(map[string]any)
	params := map[string]any{"name": t.Name, "arguments": args, "cursor": cursor}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	watch := time.AfterFunc(30*time.Second, cancel)
	defer watch.Stop()
	var silence time.Duration
	var replayable bool
	_, err = eventCall(ctx, endpoint, token, "events/stream", params, headers, func(kind string, raw json.RawMessage) error {
		var msg struct {
			Cursor      *string
			HeartbeatMs int64
			Truncated   bool
			Name        string
			EventID     string
			Timestamp   string
			Data        json.RawMessage
		}
		if json.Unmarshal(raw, &msg) != nil {
			return badEventEnvelope
		}
		frame := eventFrame{Kind: kind, Cursor: msg.Cursor}
		if kind == "terminated" {
			return reapproveEvents("subscription terminated; check access and configure the source again")
		}
		if kind != "active" && silence == 0 {
			return badEventEnvelope
		}
		switch kind {
		case "active":
			if msg.HeartbeatMs <= 0 || msg.HeartbeatMs > (1<<63-1)/int64(3*time.Millisecond) {
				return badEventEnvelope
			}
			silence = time.Duration(msg.HeartbeatMs) * 3 * time.Millisecond
			replayable = msg.Cursor != nil
			frame.Truncated = replayable && msg.Truncated
		case "heartbeat":
		case "error":
			frame.Cursor = nil
		case "event":
			at, err := time.Parse(time.RFC3339Nano, msg.Timestamp)
			if err != nil || msg.Name != t.Name || msg.EventID == "" {
				return badEventEnvelope
			}
			frame.ID, frame.Time = msg.EventID, at.UTC()
			var data map[string]any
			if !decodeEventJSON(msg.Data, &data) || data == nil || !boundedEventNumbers(data) {
				frame.Kind = "invalid"
			} else {
				// A reference or a composite schema may also require fields
				// outside the top-level properties. Validate before projecting.
				valid := payload.Validate(data) == nil
				// Ignore additive fields even if the approved schema was closed.
				for k := range data {
					if _, known := properties[k]; !known {
						delete(data, k)
					}
				}
				if !valid && payload.Validate(data) != nil {
					frame.Kind = "invalid"
				} else {
					frame.Data = data
				}
			}
		default:
			return badEventEnvelope
		}
		if !replayable {
			frame.Cursor = nil
		}
		watch.Reset(silence)
		return emit(frame)
	})
	if err != nil {
		return err
	}
	return eventDisconnect
}

var eventBearer = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)

func eventCall(ctx context.Context, endpoint, token, method string, params map[string]any, headers http.Header, notify func(string, json.RawMessage) error) (json.RawMessage, error) {
	if err := validateEndpoint(endpoint, token != ""); err != nil {
		return nil, err
	}
	id := rand.Text()
	params["_meta"] = map[string]any{
		"io.modelcontextprotocol/protocolVersion":    eventsProtocol,
		"io.modelcontextprotocol/clientInfo":         map[string]string{"name": "meshimize-bridge", "version": version},
		"io.modelcontextprotocol/clientCapabilities": map[string]any{"extensions": map[string]any{eventsExtension: struct{}{}}},
	}
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		return nil, stopEvents("invalid event request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, stopEvents("invalid MCP endpoint")
	}
	req.Header = headers
	headers.Set("Accept", "application/json, text/event-stream")
	headers.Set("Content-Type", "application/json")
	headers.Set("MCP-Protocol-Version", eventsProtocol)
	headers.Set("Mcp-Method", method)
	if token != "" {
		if !eventBearer.MatchString(token) || strings.Contains(endpoint, token) || bytes.Contains(body, []byte(token)) {
			return nil, stopEvents("check the dedicated token and event settings")
		}
		headers.Set("Authorization", "Bearer "+token)
	}
	resp, err := eventTransport.RoundTrip(req)
	if err != nil {
		var cert *tls.CertificateVerificationError
		if errors.As(err, &cert) {
			return nil, stopEvents("could not verify the MCP endpoint certificate")
		}
		return nil, eventDisconnect
	}
	defer resp.Body.Close()
	after := eventRetryDelay(resp.Header.Get("Retry-After"))
	switch resp.StatusCode {
	case http.StatusOK, http.StatusBadRequest: // HeaderMismatch is a JSON-RPC error over HTTP 400.
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, reapproveEvents("MCP access denied; reconfigure this source")
	case http.StatusTooManyRequests:
		return nil, &eventError{Reason: "MCP server limit reached", RetryAfter: after}
	default:
		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusRequestTimeout {
			return nil, &eventError{Reason: "MCP server unavailable", RetryAfter: after}
		}
		return nil, stopEvents("MCP endpoint refused the request or redirected it")
	}

	decode := func(data []byte) (json.RawMessage, error) {
		if ctx.Err() != nil {
			return nil, eventDisconnect
		}
		var rpc struct {
			JSONRPC, Method    string
			ID, Result, Params json.RawMessage
			Error              *struct {
				Code int
				Data struct{ RetryAfterMs int64 }
			}
		}
		if !utf8.Valid(data) || json.Unmarshal(data, &rpc) != nil || rpc.JSONRPC != "2.0" {
			return nil, badEventEnvelope
		}
		var got string
		matches := json.Unmarshal(rpc.ID, &got) == nil && got == id
		if rpc.Error != nil {
			// A transport may reject mismatched headers before assigning an ID.
			if rpc.Method != "" || rpc.Result != nil || !matches &&
				!(resp.StatusCode == 400 && (rpc.ID == nil || string(rpc.ID) == "null")) {
				return nil, badEventEnvelope
			}
			switch rpc.Error.Code {
			case -32020:
				return nil, &eventError{Reason: "MCP event header mismatch", Refresh: true}
			case -32025:
				if ms := rpc.Error.Data.RetryAfterMs; ms > 0 && ms <= (1<<63-1)/int64(time.Millisecond) {
					after = max(after, time.Duration(ms)*time.Millisecond)
				}
				return nil, &eventError{Reason: "MCP server limit reached", RetryAfter: after}
			case -32024:
				return nil, reapproveEvents("MCP access denied; reconfigure this source")
			case -32603:
				return nil, eventDisconnect
			default:
				return nil, stopEvents("MCP request refused; check the event type, filters and access")
			}
		}
		if resp.StatusCode != http.StatusOK {
			return nil, badEventEnvelope
		}
		var envelope struct {
			ResultType string
			Meta       struct {
				SubscriptionID string `json:"io.modelcontextprotocol/subscriptionId"`
			} `json:"_meta"`
		}
		if rpc.Method == "" {
			if !matches || json.Unmarshal(rpc.Result, &envelope) != nil || envelope.ResultType != "complete" ||
				notify != nil && envelope.Meta.SubscriptionID != id ||
				method == "events/list" && echoesEventToken(rpc.Result, token) {
				return nil, badEventEnvelope
			}
			return rpc.Result, nil
		}
		if rpc.ID != nil || rpc.Result != nil {
			return nil, badEventEnvelope
		}
		kind, push := strings.CutPrefix(rpc.Method, "notifications/events/")
		if !push {
			if strings.HasPrefix(rpc.Method, "notifications/") {
				return nil, nil
			}
			return nil, badEventEnvelope
		}
		if notify == nil || json.Unmarshal(rpc.Params, &envelope) != nil || envelope.Meta.SubscriptionID != id {
			return nil, badEventEnvelope
		}
		if kind == "list_changed" {
			return nil, nil
		}
		// Error bodies are discarded. In particular, a recoverable error
		// echoing the Authorization header must not terminate the stream.
		if (kind == "active" || kind == "heartbeat" || kind == "event") && echoesEventToken(rpc.Params, token) {
			return nil, badEventEnvelope
		}
		return nil, notify(kind, rpc.Params)
	}
	contentType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	switch contentType {
	case "application/json":
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxEventBytes+1))
		if err != nil {
			return nil, eventDisconnect
		}
		if len(data) > maxEventBytes {
			return nil, eventTooLarge
		}
		return decode(data)
	case "text/event-stream":
		return readEventSSE(resp.Body, decode)
	default:
		return nil, stopEvents("expected JSON or a request-scoped MCP event stream")
	}
}

// Preserve exact numbers through schema validation, token checks and delivery.
func decodeEventJSON(data []byte, dst any) bool {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return dec.Decode(dst) == nil && dec.Decode(new(any)) == io.EOF
}

// Check decoded JSON too, so a credential reflected with JSON escapes cannot
// become a saved descriptor, cursor or wake field.
func echoesEventToken(data []byte, token string) bool {
	if token == "" {
		return false
	}
	var decoded any
	if !decodeEventJSON(data, &decoded) {
		return true
	}
	canonical, err := json.Marshal(decoded)
	return err != nil || bytes.Contains(canonical, []byte(token))
}

func eventRetryDelay(header string) time.Duration {
	if sec, err := strconv.ParseUint(header, 10, 32); err == nil {
		return time.Duration(sec) * time.Second
	}
	if date, err := http.ParseTime(header); err == nil {
		return max(time.Until(date), 0)
	}
	return 0
}

func readEventSSE(body io.Reader, decode func([]byte) (json.RawMessage, error)) (json.RawMessage, error) {
	reader := bufio.NewReaderSize(body, maxEventBytes+2)
	var data []byte
	size := 0
	for {
		line, err := reader.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			return nil, eventTooLarge
		}
		if err != nil {
			return nil, eventDisconnect
		}
		line = bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
		if len(line) == 0 {
			size = 0
			if len(data) != 0 {
				result, err := decode(data)
				if result != nil || err != nil {
					return result, err
				}
				data = data[:0]
			}
			continue
		}
		size += len(line)
		if size > maxEventBytes {
			return nil, eventTooLarge
		}
		if field, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			data = append(data, bytes.TrimPrefix(field, []byte(" "))...)
			data = append(data, '\n')
		}
	}
}
