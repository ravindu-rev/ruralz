// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mcpclient

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// annotation asks a client to repeat a parameter in the header field
// Mcp-Param-<annotation>.
const annotation = "x-mcp-header"

// param is an annotated parameter of a tool: the field that repeats it and the
// names that lead to it from the arguments.
type param struct {
	field string
	path  []string
}

// annotated returns the annotated parameters of an input schema, whose root has
// to be of type object.
func annotated(raw json.RawMessage) ([]param, error) {
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil {
		return nil, err
	}
	if schema["type"] != "object" {
		return nil, fmt.Errorf("the root of the input schema is of type %v", schema["type"])
	}
	return walk(schema, nil), nil
}

// walk returns the annotated parameters below schema, which path leads to.
func walk(schema map[string]any, path []string) []param {
	var out []param
	properties, _ := schema["properties"].(map[string]any)
	for _, name := range slices.Sorted(maps.Keys(properties)) {
		p, ok := properties[name].(map[string]any)
		if !ok {
			continue
		}
		at := append(slices.Clone(path), name)
		if a, ok := p[annotation].(string); ok {
			out = append(out, param{field: "Mcp-Param-" + a, path: at})
		}
		out = append(out, walk(p, at)...)
	}
	return out
}

// mirror adds to h what a request of Stateless repeats of its body: the method,
// the name of what it asks for and the annotated arguments of a call.
func (c *Client) mirror(h http.Header, method string, params map[string]any) error {
	h.Set("Mcp-Method", method)
	if method != "tools/call" {
		return nil
	}
	name, _ := params["name"].(string)
	h.Set("Mcp-Name", fieldText(name))
	c.mu.Lock()
	ps := c.params[name]
	c.mu.Unlock()
	for _, p := range ps {
		v := params["arguments"]
		for _, n := range p.path {
			m, _ := v.(map[string]any)
			v = m[n]
		}
		switch v := v.(type) {
		case nil:
			// The client leaves the field of an argument out that it does not
			// send.
		case string:
			h.Set(p.field, fieldText(v))
		case bool:
			h.Set(p.field, strconv.FormatBool(v))
		case int:
			h.Set(p.field, strconv.Itoa(v))
		case json.Number:
			h.Set(p.field, v.String())
		default:
			return fmt.Errorf("mcpclient: the argument %s is a %T, which no header field repeats", strings.Join(p.path, "."), v)
		}
	}
	return nil
}

// The marks around a text that a header field cannot hold as it is.
const (
	encodedPrefix = "=?base64?"
	encodedSuffix = "?="
)

// fieldText returns s as a header field repeats it: as it is, or in base64 when
// it holds other than visible ASCII, spaces and tabs, begins or ends with
// white space, or could be taken for an encoded text.
func fieldText(s string) string {
	plain := s == strings.Trim(s, " \t") && !strings.HasPrefix(s, encodedPrefix)
	for i := range len(s) {
		plain = plain && (s[i] == '\t' || s[i] >= ' ' && s[i] <= '~')
	}
	if plain {
		return s
	}
	return encodedPrefix + base64.StdEncoding.EncodeToString([]byte(s)) + encodedSuffix
}
