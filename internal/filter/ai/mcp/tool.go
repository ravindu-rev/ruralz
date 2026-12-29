// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/ai/mcpschema"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/filter/validation/jsonschema"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// tool is one tool: what a client may give it, and the request a call makes of
// that.
type tool struct {
	// name is the name of the tool, and metrics are its handles.
	name    string
	metrics emit.AIMCPToolMetrics
	// route is the Route a call runs. method and host are the method and the
	// host of its request.
	route, method, host string
	// path are the parts of the request's path, in order.
	path []part
	// captures holds the arguments that the path takes, the longest of which has
	// longestCapture bytes. The others are query parameters when query is set, else
	// the members of a JSON body.
	captures       map[string]struct{}
	longestCapture int
	query          bool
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
	out := &tool{name: t.Name, route: t.Route, method: t.Method, captures: map[string]struct{}{}, input: input, output: output}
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

// annotations returns the hints about what a call of t does (MCP ToolAnnotations):
// what HTTP promises of its method (RFC 9110 sections 9.2.1 and 9.2.2). A hint that
// says nothing new is left out: a client then takes a tool that is not read-only for
// one that may destroy, and whose second call has an effect of its own.
func (t *tool) annotations() string {
	switch t.method {
	case http.MethodGet, http.MethodHead:
		return `{"readOnlyHint":true}`
	case http.MethodDelete:
		return `{"readOnlyHint":false,"destructiveHint":true,"idempotentHint":true}`
	case http.MethodPut:
		return `{"readOnlyHint":false,"idempotentHint":true}`
	default:
		return `{"readOnlyHint":false}`
	}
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
		t.longestCapture = max(t.longestCapture, len(s.Param))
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
// makes it write more. What the target takes stays reserved of x until the request
// ends; an error is that of x, which has no room.
func (t *tool) target(x jsonval.Budget, args map[string]any, limit int) (path, query, refusal string, err error) {
	if len(t.captures) == 0 {
		// The path is there already, as one part.
		path = t.path[0].text
		if !t.query || len(args) == 0 {
			return path, "", "", nil
		}
	}
	// Each of the two is written into one array and then becomes a string. The
	// segments that are compared are gone by then, each a part of the path.
	inPath, inQuery := t.targetSize(args, limit)
	size := jsonval.AllocSize(inPath, false) + jsonval.AllocSize(inQuery, false) + jsonval.AllocSize(max(inPath, inQuery), false)
	if err := x.Reserve(size); err != nil {
		return "", "", "", err
	}
	b, kept := make([]byte, 0, max(inPath, inQuery)), int64(0)
	if len(t.captures) > 0 {
		b, refusal = t.appendPath(b, args, limit)
		path = string(b)
		kept = jsonval.AllocSize(int64(len(path)), false)
	}
	if t.query && refusal == "" {
		b, refusal, err = t.appendQuery(x, b[:0], args, limit-len(path))
		query = string(b)
		kept += jsonval.AllocSize(int64(len(query)), false)
	}
	if refusal != "" || err != nil {
		path, query, kept = "", "", 0
	}
	x.Release(size - kept)
	return path, query, refusal, err
}

// targetSize returns how many bytes the path and the query of a call with the
// arguments args have at most, each of which target writes: a path without a capture
// is there already.
func (t *tool) targetSize(args map[string]any, limit int) (path, query int64) {
	// A byte takes three when it is escaped, and building stops at the first past
	// limit, but for the two that set a parameter apart.
	most := 3 * (int64(limit) + 1)
	if len(t.captures) > 0 {
		var text, values int64
		for _, p := range t.path {
			text += int64(len(p.text))
			if v, ok := scalar(args[p.capture]); ok && p.capture != "" {
				values += 3 * int64(len(v))
			}
		}
		path = text + min(values, most)
	}
	if !t.query {
		return path, 0
	}
	for name, v := range args {
		if _, taken := t.captures[name]; taken {
			continue
		}
		var one [1]any
		for _, v := range elements(v, &one) {
			if v == nil {
				continue
			}
			s, _ := scalar(v)
			if query += 3*int64(len(name)+len(s)) + 2; query >= most+2 {
				return path, most + 2
			}
		}
	}
	return path, query
}

// appendPath appends the escaped path of a call with the arguments args to b.
func (t *tool) appendPath(b []byte, args map[string]any, limit int) (path []byte, refusal string) {
	for _, p := range t.path {
		b = append(b, p.text...)
		if p.capture == "" {
			continue
		}
		v, ok := scalar(args[p.capture])
		if !ok || v == "" {
			return b, "The argument " + p.capture + " is a segment of the path of the request, which takes a string, a number or a boolean that is not empty."
		}
		// The text before a capture ends in the slash that begins its segment.
		start := len(b) - 1
		b = escape(b, v, limit)
		if !whole(string(b[start:])) {
			return b, "The argument " + p.capture + " is a segment of the path of the request, which can neither be a dot segment nor hold a backslash or a control character."
		}
	}
	return b, ""
}

// appendQuery appends the raw query of a call with the arguments args to b, but for
// those that the path takes, by name. The list of the names is memory of x.
func (t *tool) appendQuery(x jsonval.Budget, b []byte, args map[string]any, limit int) (query []byte, refusal string, err error) {
	size := jsonval.AllocSize(int64(len(args))*nameBytes, true)
	if err := x.Reserve(size); err != nil {
		return b, "", err
	}
	defer x.Release(size)
	names := make([]string, 0, len(args))
	for name := range args {
		if _, taken := t.captures[name]; !taken {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	for _, name := range names {
		var one [1]any
		for _, v := range elements(args[name], &one) {
			if v == nil {
				continue
			}
			s, ok := scalar(v)
			if !ok {
				return b, t.named(name) + " is a query parameter of the request, which takes a string, a number, a boolean or a list of them.", nil
			}
			if len(b) > 0 {
				b = append(b, '&')
			}
			b = escape(b, name, limit)
			b = escape(append(b, '='), s, limit)
			if len(b) > limit {
				return b, "", nil
			}
		}
	}
	return b, "", nil
}

// nameBytes is what a list of names holds for each.
const nameBytes = 16

// elements returns the elements of v when it is a list, else v itself, in one.
func elements(v any, one *[1]any) []any {
	if list, ok := v.([]any); ok {
		return list
	}
	one[0] = v
	return one[:]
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

// whole reports whether the escaped text seg, a slash and what follows it, stands in
// a normalized path as it is, as one segment: normalization drops a dot segment and
// refuses a backslash and a control byte.
func whole(seg string) bool {
	p, err := routematch.NormalizePath(seg)
	return err == nil && p == seg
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
