// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/ai/mcpschema"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/validation/jsonschema"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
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
	// the members of a JSON body, unless rules say otherwise.
	captures       map[string]struct{}
	longestCapture int
	query          bool
	// transcodes is set when the Route makes gRPC calls of its requests. rules are the
	// google.api.http rules that it makes them by, nil where a Policy writes the path
	// before they read it.
	transcodes bool
	rules      *transcode.Forward
	// hints is the text of the tool's annotations in tools/list.
	hints string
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

// newTool returns the tool that t declares, whose Route is in the Bundle of env and
// whose schemas are input and output.
func newTool(ctx context.Context, t *v1alpha1.MCPTool, env *filter.BuildEnv, input, output *jsonschema.Schema) (*tool, error) {
	r, ok := env.Bundle.Route(t.Route)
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
	if env.Transcoding != nil {
		out.rules, out.transcodes = env.Transcoding(ctx, t.Route)
	}
	out.hints = annotations(out.method, out.idempotency(m))
	params, _ := mcpschema.Params(t.InputSchema)
	for _, p := range params {
		out.params = append(out.params, param{field: headerParamPrefix + p.Header, path: p.Path})
	}
	out.properties, _ = t.InputSchema["properties"].(map[string]any)
	return out, nil
}

// idempotency returns what the gRPC method promises that the calls of t run, whose Route
// has the criteria m. It is unknown for a Route that makes no gRPC calls, and where the
// arguments of a call say which method it runs.
func (t *tool) idempotency(m *v1alpha1.RouteMatch) descriptor.Idempotency {
	if t.rules == nil {
		return descriptor.IdempotencyUnknown
	}
	b, err := t.rules.FindAll(t.method, routematch.CriteriaOf(m).Path)
	if err != nil {
		return descriptor.IdempotencyUnknown
	}
	return b.Method().Idempotency()
}

// annotations returns the hints about what a call does (MCP ToolAnnotations): what the
// idempotency_level of its gRPC method promises, or for a method without one, and for
// every other call, what HTTP promises of the HTTP method (RFC 9110 sections 9.2.1 and
// 9.2.2). A hint that says nothing new is left out: a client then takes a tool that is not
// read-only for one that may destroy, and whose second call has an effect of its own.
func annotations(method string, level descriptor.Idempotency) string {
	switch level {
	case descriptor.NoSideEffects:
		return `{"readOnlyHint":true}`
	case descriptor.Idempotent:
		return `{"readOnlyHint":false,"idempotentHint":true}`
	case descriptor.IdempotencyUnknown:
	}
	switch method {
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
