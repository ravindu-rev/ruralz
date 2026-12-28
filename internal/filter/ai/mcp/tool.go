// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/ai/mcpschema"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/filter/validation/jsonschema"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// tool is one tool: what a client may give it, and the request a call makes of
// that.
type tool struct {
	// route is the Route a call runs. method and host are the method and the
	// host of its request.
	route, method, host string
	// path are the parts of the request's path, in order.
	path []part
	// captures holds the arguments that the path takes. The others are query
	// parameters when query is set, else the members of a JSON body.
	captures map[string]struct{}
	query    bool
	// params are the arguments that a client repeats in header fields.
	params []param
	// properties holds the names of the arguments that the input schema lists.
	properties map[string]any
	// input is the schema of the arguments; output, nil for a tool without one,
	// that of the result.
	input, output *jsonschema.Schema
}

// part is a part of a path: its text, then the argument that fills the segment
// after it, "" for none.
type part struct{ text, capture string }

// param is an argument that a client of the stateless version repeats in the
// header field named field.
type param struct {
	field string
	path  []string
}

// newTool returns the tool that t declares, whose Route is in b and whose
// schemas are input and output.
func newTool(t *v1alpha1.MCPTool, b *hub.Bundle, input, output *jsonschema.Schema) (*tool, error) {
	r, ok := b.Route(t.Route)
	if !ok || r == nil {
		return nil, fmt.Errorf("there is no Route %q", t.Route)
	}
	m := &r.Spec.Match
	out := &tool{route: t.Route, method: t.Method, captures: map[string]struct{}{}, input: input, output: output}
	if out.method == "" {
		if len(m.Methods) != 1 {
			return nil, fmt.Errorf("it has no method, and Route %q lists %d", t.Route, len(m.Methods))
		}
		out.method = m.Methods[0]
	}
	switch out.method {
	case http.MethodGet, http.MethodHead, http.MethodDelete:
		out.query = true
	default:
	}
	i := slices.IndexFunc(m.Hosts, func(h string) bool { return !strings.HasPrefix(h, "*.") })
	if i < 0 {
		return nil, fmt.Errorf("Route %q has no host that a request can name", t.Route) //nolint:staticcheck // ST1005: Route is the name of a kind.
	}
	out.host = routematch.NormalizeHost(m.Hosts[i])
	if err := out.setPath(m.Path); err != nil {
		return nil, fmt.Errorf("Route %q: %w", t.Route, err) //nolint:staticcheck // ST1005: Route is the name of a kind.
	}
	params, _ := mcpschema.Params(t.InputSchema)
	for _, p := range params {
		out.params = append(out.params, param{field: headerParamPrefix + p.Header, path: p.Path})
	}
	out.properties, _ = t.InputSchema["properties"].(map[string]any)
	return out, nil
}

// errPath is a Route whose path no request can be built from.
var errPath = errors.New("match.path is neither exact nor a template")

// setPath sets the parts of the path that p matches, as the Router compares it:
// normalized.
func (t *tool) setPath(p *v1alpha1.PathMatch) error {
	switch {
	case p == nil:
		return errPath
	case p.Exact != "":
		s, err := routematch.NormalizePath(p.Exact)
		if err != nil {
			return err
		}
		t.path = []part{{text: s}}
		return nil
	case p.Template == "":
		return errPath
	}
	tpl, err := routematch.ParseTemplate(p.Template)
	if err != nil {
		return err
	}
	var text strings.Builder
	for _, s := range tpl.Segments {
		text.WriteByte('/')
		if s.Param == "" {
			text.WriteString(s.Literal)
			continue
		}
		t.path = append(t.path, part{text: text.String(), capture: s.Param})
		t.captures[s.Param] = struct{}{}
		text.Reset()
	}
	if tpl.TrailingSlash {
		text.WriteByte('/')
	}
	if text.Len() > 0 {
		t.path = append(t.path, part{text: text.String()})
	}
	return nil
}

// target returns the escaped path and the raw query of a call with the arguments
// args. refusal says, to the model, which argument the request has no place for;
// it is "" for none. Building stops once the target has more than limit bytes,
// which the Node refuses as it refuses any request that long, so no argument
// makes it write more.
func (t *tool) target(args map[string]any, limit int) (path, query, refusal string) {
	var b []byte
	for _, p := range t.path {
		b = append(b, p.text...)
		if p.capture == "" {
			continue
		}
		v, ok := scalar(args[p.capture])
		if !ok || v == "" {
			return "", "", "The argument " + p.capture + " is a segment of the path of the request, which takes a string, a number or a boolean that is not empty."
		}
		start := len(b)
		b = escape(b, v, limit)
		if !whole(string(b[start:])) {
			return "", "", "The argument " + p.capture + " is a segment of the path of the request, which can neither be a dot segment nor hold a backslash or a control character."
		}
	}
	path = string(b)
	if !t.query {
		return path, "", ""
	}
	b, limit = b[:0], limit-len(path)
	for _, name := range slices.Sorted(maps.Keys(args)) {
		if _, taken := t.captures[name]; taken {
			continue
		}
		list, isList := args[name].([]any)
		if !isList {
			list = []any{args[name]}
		}
		for _, v := range list {
			if v == nil {
				continue
			}
			s, ok := scalar(v)
			if !ok {
				return "", "", t.named(name) + " is a query parameter of the request, which takes a string, a number, a boolean or a list of them."
			}
			if len(b) > 0 {
				b = append(b, '&')
			}
			b = escape(b, name, limit)
			b = escape(append(b, '='), s, limit)
			if len(b) > limit {
				return path, string(b), ""
			}
		}
	}
	return path, string(b), ""
}

// named names an argument for the model: by its name when the input schema lists
// it, so that no answer repeats a name that only the request gave.
func (t *tool) named(argument string) string {
	if _, ok := t.properties[argument]; !ok {
		return "An argument that the input schema does not list"
	}
	return "The argument " + argument
}

// escape appends s to dst percent-encoded, as a path segment or a query name or
// value. When dst cannot hold it within limit bytes, it appends only as much of
// it as takes dst past them.
func escape(dst []byte, s string, limit int) []byte {
	if room := max(limit+1-len(dst), 0); len(s) > room {
		s = s[:room]
	}
	return httpfield.AppendQueryEscape(dst, s)
}

// whole reports whether the escaped text seg stands in a normalized path as one
// segment as it is: normalization drops a dot segment and refuses a backslash
// and a control byte.
func whole(seg string) bool {
	p, err := routematch.NormalizePath("/" + seg)
	return err == nil && p[1:] == seg
}

// scalar returns the text of an argument that is a string, a number, which keeps
// the digits the client wrote, or a boolean.
func scalar(v any) (text string, ok bool) {
	switch v := v.(type) {
	case string:
		return v, true
	case json.Number:
		return v.String(), true
	case bool:
		return strconv.FormatBool(v), true
	default:
		return "", false
	}
}
