// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/ai/mcpschema"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/validation/jsonschema"
	"github.com/ravindu-rev/ruralz/internal/graphql/restparam"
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
	// captures holds the arguments that the path takes. The others are query parameters
	// when query is set, else the members of a JSON body, unless rules say otherwise.
	captures map[string]struct{}
	query    bool
	// queried holds those that are query parameters beside a body, since the variables of
	// a fixed GraphQL operation read them there.
	queried map[string]struct{}
	// outside holds the arguments that a body has no member for: captures and queried.
	// The longest of them has longestOutside bytes.
	outside        map[string]struct{}
	longestOutside int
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
	out.query = mcpschema.InQuery(out.method)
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
	var operation *restparam.Request
	if env.Operation != nil {
		var err error
		if operation, err = env.Operation(t.Route); err != nil {
			return nil, fmt.Errorf("Route %q: %w", t.Route, err) //nolint:staticcheck // ST1005: Route is the name of a kind.
		}
	}
	out.setOutside(operation)
	out.hints = annotations(operation, out.idempotency(m), out.method)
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

// setOutside sets which arguments a JSON body has no member for: those that the path takes,
// and for a Route with the fixed GraphQL operation operation, nil for none, those that its
// variables read from the query.
func (t *tool) setOutside(operation *restparam.Request) {
	t.outside = t.captures
	if operation != nil && !t.query {
		t.queried = map[string]struct{}{}
		for _, p := range operation.Query {
			if _, taken := t.captures[p.Name]; !taken {
				t.queried[p.Name] = struct{}{}
			}
		}
		t.outside = maps.Clone(t.captures)
		maps.Copy(t.outside, t.queried)
	}
	for name := range t.outside {
		t.longestOutside = max(t.longestOutside, len(name))
	}
}

// annotations returns the hints about what a call does (MCP ToolAnnotations). A fixed
// GraphQL operation, nil for none, says it by its type: a query has no side effect, and a
// mutation promises nothing. Its Route may answer any HTTP method, so that one promises
// nothing about it either. A gRPC method says it by its idempotency_level. For a method
// without one, and for every other call, it is what HTTP promises of the HTTP method (RFC
// 9110 sections 9.2.1 and 9.2.2). A hint that says nothing new is left out: a client then
// takes a tool that is not read-only for one that may destroy, and whose second call has an
// effect of its own.
func annotations(operation *restparam.Request, level descriptor.Idempotency, method string) string {
	const (
		reads      = `{"readOnlyHint":true}`
		writes     = `{"readOnlyHint":false}`
		idempotent = `{"readOnlyHint":false,"idempotentHint":true}`
	)
	switch {
	case operation != nil && operation.Mutation:
		return writes
	case operation != nil:
		return reads
	}
	switch level {
	case descriptor.NoSideEffects:
		return reads
	case descriptor.Idempotent:
		return idempotent
	case descriptor.IdempotencyUnknown:
	}
	switch method {
	case http.MethodGet, http.MethodHead:
		return reads
	case http.MethodDelete:
		return `{"readOnlyHint":false,"destructiveHint":true,"idempotentHint":true}`
	case http.MethodPut:
		return idempotent
	default:
		return writes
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
