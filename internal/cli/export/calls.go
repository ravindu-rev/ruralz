// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package export

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
	"github.com/ravindu-rev/ruralz/internal/grpc/reach"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

const (
	// maxCallBytes is how many bytes the operations that make gRPC calls have together
	// at the most, since few bytes of a descriptor set can say very many of them.
	maxCallBytes = 16 << 20
	// callBytes is what one of them counts beside its parameters and its body.
	callBytes = 1 << 10
)

// transcodes reports whether the Route rt makes gRPC calls of HTTP requests: it matches
// them by the criteria of HTTP, and its Upstreams speak grpc.
func transcodes(v *hub.Validated, rt *v1alpha1.Route) bool {
	m := &rt.Spec.Match
	if m.GRPC != nil || m.GraphQL != nil || m.Topic != "" || len(rt.Spec.Upstreams) == 0 {
		return false
	}
	return !slices.ContainsFunc(rt.Spec.Upstreams, func(e v1alpha1.RouteUpstream) bool {
		up, ok := v.Bundle.Upstream(e.Name)
		return !ok || up.Spec.Protocol != v1alpha1.UpstreamProtocolGRPC
	})
}

// calls are the requests of one Route that makes gRPC calls of them.
type calls struct {
	route string
	match *v1alpha1.RouteMatch
	// rules say which call a request is, reach which of them the Route lets through, and
	// captures are the segments of its path template.
	rules    *transcode.Forward
	reach    *reach.Route
	captures []routematch.Segment
	// types are those of the first Upstream, whose descriptors say what a request holds.
	types *typeSet

	// ops are the operations found so far, and methods the gRPC method of each.
	ops     []Operation
	methods []*descriptor.Method
	// others are the HTTP methods that a rule takes and OpenAPI does not describe.
	others []string
	// held are the operations that earlier Routes have exported.
	held []heldBy
}

// heldBy says how many operations of a Route an earlier one has exported.
type heldBy struct {
	route, first string
	count        int
}

// callsOf returns the calls of the Route rt, whose name is name. The error says why the
// Bundle does not tell what they are.
func (c *collector) callsOf(ctx context.Context, name string, rt *v1alpha1.Route) (*calls, error) {
	for _, p := range chainPolicies(c.v, name) {
		cfg, ok := p.Config.(*v1alpha1.TransformRequestConfig)
		if ok && slices.ContainsFunc(cfg.Set, func(s v1alpha1.TransformRequestSet) bool { return s.Target == v1alpha1.TransformRequestTargetPath }) {
			return nil, fmt.Errorf("transform.request Policy %s writes the path of its requests, which says what method they call", strconv.Quote(p.Name))
		}
	}
	var first *transcode.Shared
	ts := make([]*transcode.Transcoder, 0, len(rt.Spec.Upstreams))
	for _, e := range rt.Spec.Upstreams {
		var pin *v1alpha1.PinnedContent
		if up, ok := c.v.Bundle.Upstream(e.Name); ok && up.Spec.GRPC != nil {
			pin = up.Spec.GRPC.Descriptors
		}
		value, _ := c.v.Bundle.PinnedValue(hub.PinnedDescriptors, pin)
		set, ok := value.(*transcode.Shared)
		if !ok {
			return nil, fmt.Errorf("the descriptors of Upstream %s are an image, which the export does not fetch", strconv.Quote(e.Name))
		}
		t, err := set.Transcoder(ctx)
		if err != nil {
			return nil, err
		}
		if first == nil {
			first = set
		}
		ts = append(ts, t)
	}
	criteria := routematch.CriteriaOf(&rt.Spec.Match)
	to := &calls{route: name, match: &rt.Spec.Match, reach: reach.New(&criteria), types: c.typesOf(first)}
	if p := criteria.Path; p != nil && p.Template != "" {
		t, err := routematch.ParseTemplate(p.Template)
		if err != nil {
			return nil, err
		}
		to.captures = t.Segments
	}
	var err error
	to.rules, err = transcode.NewForward(to.reach, ts...)
	return to, err
}

// transcoded adds the operations of the Route rt, whose name is name and whose requests
// become gRPC calls: one for each HTTP method and each form of a path that the Route takes
// for a method of its Upstreams.
func (c *collector) transcoded(ctx context.Context, name string, rt *v1alpha1.Route) {
	to, err := c.callsOf(ctx, name, rt)
	if err != nil {
		c.skip(name, err.Error())
		return
	}
	before := len(c.api.Skips)
	for b := range to.rules.Rules() {
		if !c.rule(to, b) {
			break
		}
	}
	to.name(c.ids)
	c.api.Operations = append(c.api.Operations, to.ops...)

	slices.Sort(to.others)
	for _, m := range to.others {
		c.skipMethod(name, m)
	}
	for _, h := range to.held {
		what := h.first + " is"
		if h.count > 1 {
			what = fmt.Sprintf("%s and %d more are", h.first, h.count-1)
		}
		c.skip(name, what+" already exported by Route "+strconv.Quote(h.route))
	}
	if len(to.ops) == 0 && len(c.api.Skips) == before {
		c.skip(name, "the google.api.http rules that take its requests are those of methods that stream or that not every Upstream has")
	}
}

// rule adds the operations of the rule b: one for each HTTP method whose requests it has
// on the paths that the Route lets through. It returns false when the document is full.
func (c *collector) rule(to *calls, b *httprule.Binding) bool {
	text := "the rule " + descriptor.Quote(b.HTTPMethod()+" "+b.Template().String()) + " of method " + descriptor.Quote(b.Method().FullName())
	form, ok := to.reach.Path(b)
	if !ok {
		why := "it takes any number of segments"
		if p := to.match.Path; p != nil && p.Regex != "" {
			why = "match.path.regex says which values it takes"
		}
		c.skip(to.route, text+" has no OpenAPI path: "+why)
		return true
	}
	own := to.path(b, form)
	// The requests of one rule are alike but for their body, which those of some HTTP
	// methods lack.
	holds := map[bool]*request{}
	failed := false
	for _, m := range to.httpMethods(b) {
		if first, err := to.rules.Find(m, form.String()); err != nil || first != b {
			continue
		}
		if methodRank(m) == len(methods()) {
			if !slices.Contains(to.others, m) {
				to.others = append(to.others, m)
			}
			continue
		}
		if route, ok := c.taken[m+" "+shapeOf(own)]; ok {
			to.hold(route, m+" "+own)
			continue
		}
		r, known := holds[httprule.Bodyless(m)]
		if !known {
			var err error
			if r, err = to.types.request(b, m, form.Segments); err != nil && !failed {
				failed = true
				c.skip(to.route, text+" has no OpenAPI operation: "+err.Error())
			}
			holds[httprule.Bodyless(m)] = r
		}
		if r == nil {
			continue
		}
		if c.left -= callBytes + r.bytes; c.left < 0 {
			c.skip(to.route, fmt.Sprintf("its operations from %s %s on are left out: those of all Routes to grpc Upstreams have more than %d MiB", m, own, maxCallBytes>>20))
			return false
		}
		to.ops = append(to.ops, r.operation(to.route, m, c.claim(to.route, m, own)))
		to.methods = append(to.methods, b.Method())
	}
	return true
}

// httpMethods returns the HTTP methods that the requests of the rule b may have on the
// Route: those of match.methods, or without them the ones that OpenAPI describes and that
// of the rule.
func (to *calls) httpMethods(b *httprule.Binding) []string {
	set := to.match.Methods
	if len(set) == 0 {
		set = methods()
		if kind := b.HTTPMethod(); kind != httprule.AnyMethod {
			set = append(set, kind)
		}
	}
	known, others := routeMethods(set)
	return append(known, others...)
}

// hold notes that the Route route has exported an operation before.
func (to *calls) hold(route, operation string) {
	for i := range to.held {
		if to.held[i].route == route {
			to.held[i].count++
			return
		}
	}
	to.held = append(to.held, heldBy{route: route, first: operation, count: 1})
}

// name gives the operations their operationIds: the name of the Route for its only one,
// else the name of the gRPC method behind it, and the HTTP method too where several of them
// call that one.
func (to *calls) name(ids map[string]int) {
	first, several := map[*descriptor.Method]string{}, map[*descriptor.Method]bool{}
	for i, m := range to.methods {
		if first[m] == "" {
			first[m] = to.ops[i].Method
		}
		several[m] = several[m] || first[m] != to.ops[i].Method
	}
	for i, m := range to.methods {
		id := to.route
		if len(to.ops) > 1 {
			id += "-" + m.Name()
		}
		if several[m] {
			id += "-" + strings.ToLower(to.ops[i].Method)
		}
		to.ops[i].OperationID = unique(ids, id)
	}
}

// path returns the OpenAPI path for paths of the rule b that have the form form. The names
// of its wildcards are the captures of the Route's template, which has one wherever it
// leaves a wildcard, or else what the rule tells.
func (to *calls) path(b *httprule.Binding, form reach.Path) string {
	names := map[string]int{}
	var out strings.Builder
	for i, s := range form.Segments {
		out.WriteByte('/')
		switch {
		case s.Kind == httprule.Literal:
			out.WriteString(s.Text)
		case i < len(to.captures):
			out.WriteString("{" + to.captures[i].Param + "}")
		default:
			out.WriteString("{" + unique(names, wildcard(b, i)) + "}")
		}
	}
	if form.Verb != "" {
		out.WriteString(":" + form.Verb)
	}
	return out.String()
}

// wildcard names what stands in the place of segment i in the paths of the rule b: like the
// field that it is the value of, or like the segment before it where it is only a part of
// such a value, as in {name=shelves/*}, or of none.
func wildcard(b *httprule.Binding, i int) string {
	t, name, from := b.Template(), "segment", 0
	variables := t.Variables()
	for n := range variables {
		first, end := variables[n].Span()
		if i < first || i >= end {
			continue
		}
		if name, from = fieldName(b.Fields(n)), first; !variables[n].Multi() {
			return name
		}
	}
	if i > from && t.Segments()[i-1].Kind == httprule.Literal && plain(t.Segments()[i-1].Text) {
		return t.Segments()[i-1].Text
	}
	return name
}

// fieldName returns the names of fields, each inside the one before it, with points between
// them: those in JSON, or in the .proto file where a path cannot hold that one.
func fieldName(fields []*descriptor.Field) string {
	names := make([]string, len(fields))
	for i, f := range fields {
		if names[i] = f.JSONName(); !plain(names[i]) {
			names[i] = f.Name()
		}
	}
	return strings.Join(names, ".")
}

// plain reports whether s has only characters that need no escape anywhere in a URL.
func plain(s string) bool { return s != "" && url.QueryEscape(s) == s }
