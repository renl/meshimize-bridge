package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

type eventType struct {
	Name          string          `json:"name"`
	InputSchema   json.RawMessage `json:"inputSchema"`
	PayloadSchema json.RawMessage `json:"payloadSchema"`
}

// A server-supplied schema must never turn validation into a file or network
// read. References within the same schema still work.
type localSchemaOnly struct{}

func (localSchemaOnly) Load(string) (any, error) {
	return nil, errors.New("external schemas are disabled")
}

// Bound the schema validator's exact rational arithmetic before it expands
// exponents. Keep the original decimal text, including values beyond 2^53.
func boundedEventNumbers(value any) bool {
	const limit = 1024
	switch v := value.(type) {
	case json.Number:
		if len(v) > limit {
			return false
		}
		if i := strings.IndexAny(string(v), "eE"); i >= 0 {
			exp, err := strconv.ParseInt(string(v[i+1:]), 10, 32)
			return err == nil && exp >= -limit && exp <= limit
		}
	case map[string]any:
		for _, child := range v {
			if !boundedEventNumbers(child) {
				return false
			}
		}
	case []any:
		for _, child := range v {
			if !boundedEventNumbers(child) {
				return false
			}
		}
	}
	return true
}

func eventSchema(raw json.RawMessage) (*jsonschema.Schema, map[string]any, error) {
	const location = "https://schema.invalid/event"
	bad := stopEvents("unsupported event schema")
	var doc map[string]any
	if !decodeEventJSON(raw, &doc) || doc == nil || !boundedEventNumbers(doc) || (doc["type"] != nil && doc["type"] != "object") {
		return nil, nil, bad
	}
	c := jsonschema.NewCompiler()
	c.UseLoader(localSchemaOnly{})
	if c.AddResource(location, doc) != nil {
		return nil, nil, bad
	}
	schema, err := c.Compile(location)
	if err != nil {
		return nil, nil, bad
	}
	return schema, doc, nil
}

func eventFields(t eventType) []string {
	var doc struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if json.Unmarshal(t.PayloadSchema, &doc) != nil {
		return nil
	}
	var names []string
	for name, raw := range doc.Properties {
		var prop struct{ Type string }
		if json.Unmarshal(raw, &prop) == nil {
			switch prop.Type {
			case "string", "boolean", "number", "integer":
				names = append(names, name)
			}
		}
	}
	slices.Sort(names)
	return names
}

func validateEventArgs(t eventType, args map[string]any) error {
	_, err := eventHeaders(t, args)
	return err
}

func eventHeaders(t eventType, args map[string]any) (http.Header, error) {
	schema, doc, err := eventSchema(t.InputSchema)
	if err != nil {
		return nil, err
	}
	if !boundedEventNumbers(args) || schema.Validate(args) != nil {
		return nil, stopEvents("check the arguments against the event input schema")
	}
	return annotatedHeaders(doc, args)
}

var mcpHeaderName = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

// Only a chain of properties keys identifies a static parameter path. Walk
// other schema branches too, to reject annotations in arrays or alternatives.
func annotatedHeaders(doc, args map[string]any) (http.Header, error) {
	headers := http.Header{}
	seen := map[string]bool{}
	bad := stopEvents("invalid MCP parameter header")
	var visit func(any, any, bool, bool) error
	visit = func(node, value any, reachable, property bool) error {
		switch node := node.(type) {
		case []any:
			for _, item := range node {
				if err := visit(item, nil, false, false); err != nil {
					return err
				}
			}
		case map[string]any:
			for key, child := range node {
				switch key {
				case "properties":
					props, _ := child.(map[string]any)
					values, _ := value.(map[string]any)
					for name, prop := range props {
						if err := visit(prop, values[name], reachable, true); err != nil {
							return err
						}
					}
				case "x-mcp-header":
					name, _ := child.(string)
					name = http.CanonicalHeaderKey(name)
					if !reachable || !property || !mcpHeaderName.MatchString(name) || seen[name] {
						return bad
					}
					seen[name] = true
					var text string
					switch node["type"] {
					case "boolean", "string":
						if value == nil {
							continue
						}
						if b, ok := value.(bool); ok {
							text = strconv.FormatBool(b)
						} else {
							text, _ = value.(string)
						}
					case "integer":
						if value == nil {
							continue
						}
						raw, _ := json.Marshal(value)
						n, err := strconv.ParseFloat(string(raw), 64)
						if err != nil || math.Abs(n) >= 1<<53 || n != math.Trunc(n) {
							return bad
						}
						text = strconv.FormatInt(int64(n), 10)
					default:
						return bad
					}
					headers.Set("Mcp-Param-"+name, mcpHeaderValue(text))
				default:
					if err := visit(child, nil, false, false); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	return headers, visit(doc, args, true, false)
}

func mcpHeaderValue(value string) string {
	encode := strings.TrimSpace(value) != value ||
		(strings.HasPrefix(value, "=?base64?") && strings.HasSuffix(value, "?="))
	for _, r := range value {
		if r < ' ' && r != '\t' || r > '~' {
			encode = true
			break
		}
	}
	if encode {
		return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(value)) + "?="
	}
	return value
}
