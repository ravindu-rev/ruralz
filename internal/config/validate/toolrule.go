// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/grpc/argschema"
	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Why a tool of a transcoding Route has no google.api.http rule that validation can name,
// beside the errors of transcode.Forward.FindAll.
var (
	// errElsewhere: the Route, its Upstreams or the tool have a finding that says so, or
	// the descriptors are not at hand.
	errElsewhere = errors.New("a finding of its own says why")
	// errRewrites: the rules read another path than that of the call.
	errRewrites = errors.New("a transform.request Policy writes the path of its requests, which says what method they call")
)

// writeSchema is the hint for a Route that gives a tool no input schema.
const writeSchema = "write the tool's inputSchema"

// forwarding is which call each request of a transcoding Route makes. The check of the
// Route and those of the tools that call it share one.
type forwarding struct {
	once  sync.Once
	rules *transcode.Forward
	err   error
}

// forward returns which call each request of the Route rt makes, whose name is name and
// whose Upstreams have the descriptors of ts.
func (v *Validator) forward(ix *bundleIndex, name string, rt *v1alpha1.Route, ts []*transcode.Transcoder) (*transcode.Forward, error) {
	f := ix.forwards[name]
	if f == nil {
		// No tool calls the Route, so nothing else asks.
		f = new(forwarding)
	}
	f.once.Do(func() { f.rules, f.err = transcode.NewForward(Reach(ix.bundle, v.reg, ix.gw, rt), ts...) })
	return f.rules, f.err
}

// transcoder returns the Transcoder of the descriptors that the Upstream up pins, nil for
// a set that is not at hand, and the error of a rule in it that breaks its specification.
func (ix *bundleIndex) transcoder(ctx context.Context, up *v1alpha1.Upstream) (*transcode.Transcoder, error) {
	if up.Spec.GRPC == nil {
		return nil, nil
	}
	v, _ := ix.bundle.PinnedValue(hub.PinnedDescriptors, up.Spec.GRPC.Descriptors)
	shared, ok := v.(*transcode.Shared)
	if !ok {
		return nil, nil
	}
	return shared.Transcoder(ctx)
}

// routeUpstreams returns the Upstreams of a Route in their order, nil unless each of them
// is there.
func (ix *bundleIndex) routeUpstreams(sp *v1alpha1.RouteSpec, w *work) []*v1alpha1.Upstream {
	ups := make([]*v1alpha1.Upstream, 0, len(sp.Upstreams))
	for _, e := range sp.Upstreams {
		w.charge(1)
		r, _ := ix.lookup(v1alpha1.KindUpstream, e.Name)
		up, ok := hub.Object[v1alpha1.Upstream](r)
		if !ok || up == nil {
			return nil
		}
		ups = append(ups, up)
	}
	return ups
}

// transcodes reports whether a Route makes gRPC calls of HTTP requests: it has HTTP
// criteria, and every one of its Upstreams is a grpc one.
func (ix *bundleIndex) transcodes(sp *v1alpha1.RouteSpec, w *work) bool {
	ups := ix.routeUpstreams(sp, w)
	return sp.Match.GRPC == nil && len(ups) > 0 && !slices.ContainsFunc(ups, func(up *v1alpha1.Upstream) bool {
		return up.Spec.Protocol != v1alpha1.UpstreamProtocolGRPC
	})
}

// toolPath returns the segments of the path of a Route that a tool can call, those of an
// exact path being none. ok is false for another criterion, a finding of the tool, and for
// one that is not valid, a finding of the Route.
func toolPath(p *v1alpha1.PathMatch) (segments []routematch.Segment, ok bool) {
	switch {
	case p == nil:
	case p.Exact != "":
		_, err := routematch.NormalizePath(p.Exact)
		return nil, err == nil
	case p.Template != "":
		t, err := routematch.ParseTemplate(p.Template)
		return t.Segments, err == nil
	default:
	}
	return nil, false
}

// toolMethod returns the HTTP method of the calls of a tool to a Route: its own, or the
// only one of the Route. It is "" where neither says one, which is a finding.
func toolMethod(t *v1alpha1.MCPTool, sp *v1alpha1.RouteSpec) string {
	if t.Method == "" && len(sp.Match.Methods) == 1 {
		return sp.Match.Methods[0]
	}
	return t.Method
}

// toolRule returns the google.api.http rule that makes calls of the requests of a tool:
// those with an HTTP method and the path of the transcoding Route rt, whose name is name.
// The error is errElsewhere, errRewrites or one of transcode.Forward.FindAll. With an
// error that names a method comes the rule of that method.
func (v *Validator) toolRule(ctx context.Context, ix *bundleIndex, name string, rt *v1alpha1.Route, method string, w *work) (*httprule.Binding, error) {
	if _, ok := toolPath(rt.Spec.Match.Path); !ok || method == "" {
		return nil, errElsewhere
	}
	ups := ix.routeUpstreams(&rt.Spec, w)
	ts := make([]*transcode.Transcoder, len(ups))
	for i, up := range ups {
		var err error
		if ts[i], err = ix.transcoder(ctx, up); err != nil || ts[i] == nil {
			return nil, errElsewhere
		}
	}
	rules, err := v.forward(ix, name, rt, ts)
	if err != nil {
		return nil, errElsewhere
	}
	if RewritesPath(ix.bundle, v.reg, ix.gw, rt) {
		return nil, errRewrites
	}
	return rules.FindAll(method, routematch.CriteriaOf(&rt.Spec.Match).Path)
}

// rule returns the google.api.http rule that makes calls of the requests of a tool, as
// toolRule does, and refuses at the path at, the tool's route, a transcoding Route r
// that can serve none of them: one whose rules take no request with the HTTP method and
// the path of the tool, whose method streams or is not on every Upstream, or whose
// body is no object, which the arguments of a tool are. The error is errElsewhere for
// one it refuses.
func (c *toolCheck) rule(ctx context.Context, at diag.Path, r *hub.Resource, rt *v1alpha1.Route, method string) (*httprule.Binding, error) {
	u := c.u
	b, err := u.v.toolRule(ctx, u.ix, r.Name, rt, method, u.w)
	why, hint := "", ""
	switch {
	case errors.Is(err, transcode.ErrNoPath), errors.Is(err, transcode.ErrNoMethod):
		m := rt.Spec.Match.Path
		why, hint = "no google.api.http rule of its Upstreams takes "+quote(method+" "+m.Exact+m.Template), "match the path of a rule, and give the tool its HTTP method"
	case errors.Is(err, transcode.ErrStreams):
		why = "its requests are calls of method " + quote(b.Method().FullName()) + ", which streams"
	case errors.Is(err, transcode.ErrNotShared):
		why = "its requests are calls of method " + quote(b.Method().FullName()) + ", which not every Upstream has as a unary one"
	case err == nil && !argschema.Object(b, method):
		why = "the body of its requests is a " + b.Method().Input().Name() + ", and the arguments of a tool are an object"
	default:
		return b, err
	}
	u.report(CodeToolRoute, at, "Route "+quote(r.Name)+" cannot serve a tool: "+why, hint,
		[]diag.Related{{Location: u.in(r, specPath(diag.Field("match"), diag.Field("path"))), Message: "declared in"}})
	return nil, errElsewhere
}

// messageSchema returns the schema that inputSchemaFrom, at the path at, builds for a
// tool from its transcoding Route r: that of the requests of b, the google.api.http rule
// that makes calls of them, or why there is none, both of which rule returned. It returns
// nil where no one rule has a schema that a Node compiles, which it reports, and for
// descriptors that are an image: the canonical form, which holds the schema, is made
// without asking a registry.
func (c *toolCheck) messageSchema(at diag.Path, r *hub.Resource, rt *v1alpha1.Route, method string, b *httprule.Binding, why error) *tree.Node {
	u := c.u
	refuse := func(msg, hint string, in *hub.Resource, p diag.Path) {
		u.report(CodeSchema, at, msg, hint, []diag.Related{{Location: u.in(in, p), Message: "declared in"}})
	}
	none := "Route " + quote(r.Name) + " gives no input schema: "
	descriptors := specPath(diag.Field("grpc"), diag.Field("descriptors"))
	var first *hub.Resource
	for _, e := range rt.Spec.Upstreams {
		up, _ := u.ix.lookup(v1alpha1.KindUpstream, e.Name)
		if first == nil {
			first = up
		}
		if o, ok := hub.Object[v1alpha1.Upstream](up); ok && o.Spec.GRPC != nil && o.Spec.GRPC.Descriptors != nil && o.Spec.GRPC.Descriptors.Image != "" {
			refuse(none+"the descriptors of Upstream "+quote(e.Name)+" are an image, which is not at hand where the schema takes its place in the canonical form",
				"pin them as a file, or "+writeSchema, up, descriptors)
			return nil
		}
	}
	switch {
	case errors.Is(why, transcode.ErrVaries):
		refuse(none+"which google.api.http rule a request has depends on the captures of match.path", writeSchema, r, specPath(diag.Field("match"), diag.Field("path")))
		return nil
	case errors.Is(why, errRewrites):
		refuse(none+errRewrites.Error(), writeSchema, r, specPath())
		return nil
	case why != nil:
		return nil
	}
	none = "method " + quote(b.Method().FullName()) + " gives no input schema: "
	path, _ := toolPath(rt.Spec.Match.Path)
	doc, n, err := argschema.Of(b, method, path)
	u.w.charge(1 + n/64)
	if err != nil {
		msg, hint := err.Error(), ""
		if e, ok := errors.AsType[*argschema.Error](err); ok {
			msg, hint = e.Msg, e.Hint
		}
		refuse(none+msg, hint, first, descriptors)
		return nil
	}
	if u.v.schemas != nil {
		if _, issues := u.v.schemas.Compile(doc); len(issues) > 0 {
			refuse(none+"that of its request message does not compile: "+issues[0].Message, writeSchema, first, descriptors)
			return nil
		}
	}
	return schemaNode(doc)
}

// schemaNode returns a decoded JSON document as a tree, the members of its objects in the
// order of their names. Its numbers are integers.
func schemaNode(v any) *tree.Node {
	switch v := v.(type) {
	case map[string]any:
		n := &tree.Node{Kind: tree.KindMap, Members: make([]tree.Member, 0, len(v))}
		for _, name := range slices.Sorted(maps.Keys(v)) {
			n.Members = append(n.Members, tree.Member{Key: name, Value: schemaNode(v[name])})
		}
		return n
	case []any:
		n := &tree.Node{Kind: tree.KindList, Items: make([]*tree.Node, len(v))}
		for i, item := range v {
			n.Items[i] = schemaNode(item)
		}
		return n
	case string:
		return &tree.Node{Kind: tree.KindString, Text: v}
	case json.Number:
		return &tree.Node{Kind: tree.KindInt, Text: v.String()}
	case bool:
		return &tree.Node{Kind: tree.KindBool, Bool: v}
	default:
		return &tree.Node{Kind: tree.KindNull}
	}
}
