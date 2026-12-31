// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"context"
	"errors"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/config/validate"
	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// relatedLimit is the message of the related location of the field that sets
// the limit a GraphQL document passes.
const relatedLimit = "limit set in"

// maxQuoted is how many code points of an authored value a message quotes
// (docs/architecture/02-configuration-model.md "Diagnostics and source map").
const maxQuoted = 64

// maxListed is how many names a message lists.
const maxListed = 10

// graphQLStage is stage K for the GraphQL documents of one run. It is
// immutable once built.
type graphQLStage struct {
	b      *hub.Bundle
	chains map[string]*hub.Chain
	files  *tree.FileTable
	text   func(tree.FileID) ([]byte, bool)
	// most is the memory that one request may take.
	most int64
	// gateway is the Gateway of the Bundle, nil when it failed an earlier
	// stage, and attached is set when it is there with every Policy it
	// attaches.
	gateway  *hub.Resource
	attached bool
	// routes are the Routes in canonical order, and maps the
	// validation.graphql Policies whose trusted documents are at hand.
	routes []*graphQLRoute
	maps   []*trustedMap
}

// graphQLRoute is a Route as the operations on it see it.
type graphQLRoute struct {
	r         *hub.Resource
	operation *v1alpha1.GraphQLOperation
	// serves is set for a Route that is known to serve GraphQL, by its
	// supergraph or a graphql Upstream: no Gateway Policy of the type joins
	// another one.
	serves bool
	// graph plans the operations of a Route in federation mode once the
	// content of its supergraph is at hand, and passes is set for one in
	// pass-through mode. With neither, the limits that hold in both modes
	// are all that is known.
	graph  graphql.Federation
	passes bool
	// content names the supergraph.
	content string
	// limits are those of the validation.graphql Policies that are sure to
	// run on the Route, in the order they do, and settled is set when no
	// Policy that failed an earlier stage hides another one: a Route Policy
	// takes the place of a Gateway Policy.
	limits  []limitSet
	settled bool
}

// limitSet has the limits that one validation.graphql Policy sets.
type limitSet struct {
	graphql.Limits
	// policy is nil for the limits of a Route without such a Policy.
	policy *hub.Resource
}

// trustedMap is a validation.graphql Policy with the trusted documents that it
// pins.
type trustedMap struct {
	policy    *hub.Resource
	documents *graphql.Trusted
	// groups are the Routes on which clients send these documents, those that
	// run them alike together.
	groups []trustingRoutes
}

// trustingRoutes are Routes that run the same documents: they have the same
// mode or supergraph, and the same limits.
type trustingRoutes struct {
	rt *graphQLRoute
	// refs are the PolicyRefs that attach the Policy to them.
	refs []attachment
}

// graphQLRules is stage K for the GraphQL documents that b holds or pins,
// whose effective Filter Chains are chains, each finding RZ-CFG-005
// (docs/architecture/07-multi-protocol.md "Fixed operations" and "Depth,
// complexity and persisted queries"): the document of each graphql.operation
// with its variables and its target, and each trusted document of a
// validation.graphql Policy that some request brings, at its trustedDocuments,
// graphql.MaxFindings of a Policy at most.
//
// A document has to run on its Route: under the limits of the
// validation.graphql Policies in the Route's chain, else the defaults, and
// with a supergraph also by the plan of its operation, as far as the content
// that the Bundle pins is at hand. A finding about a limit names the field that
// sets it as a related location. Where a resource that failed an earlier stage
// hides which limits hold, none is applied. The error is that of ctx.
func (p *Pipeline) graphQLRules(ctx context.Context, b *hub.Bundle, chains map[string]*hub.Chain, files *tree.FileTable, text func(tree.FileID) ([]byte, bool)) (diag.List, error) {
	g := &graphQLStage{b: b, chains: chains, files: files, text: text}
	g.read(p.maxRequest)
	var fixed []*graphQLRoute
	for _, rt := range g.routes {
		if rt.operation != nil {
			fixed = append(fixed, rt)
		}
	}
	// The units are the fixed operations, then the documents of each map.
	units := len(fixed)
	starts := make([]int, len(g.maps))
	for i, m := range g.maps {
		starts[i] = units
		units += m.documents.Len()
	}
	found := make([]diag.List, len(fixed))
	refused := make([][]*diag.Diagnostic, len(g.maps))
	for i, m := range g.maps {
		refused[i] = make([]*diag.Diagnostic, m.documents.Len())
	}
	var (
		mu    sync.Mutex
		fault error
	)
	if err := p.parallel(ctx, units, func(_ *worker, i int) {
		var err error
		if i < len(fixed) {
			found[i], err = g.fixed(ctx, fixed[i])
		} else {
			// The last map that starts at i or before it: one without a
			// document starts where the next one does.
			at, _ := slices.BinarySearch(starts, i+1)
			refused[at-1][i-starts[at-1]], err = g.trusted(ctx, g.maps[at-1], i-starts[at-1])
		}
		if err != nil {
			mu.Lock()
			fault = cmpOrErr(fault, err)
			mu.Unlock()
		}
	}); err != nil {
		return nil, err
	}
	if fault != nil {
		return nil, fault
	}
	ds := slices.Concat(found...)
	for _, list := range refused {
		n := 0
		for _, d := range list {
			if d != nil && n < graphql.MaxFindings {
				ds = append(ds, *d)
				n++
			}
		}
	}
	return ds, nil
}

// read collects what the units need of the Bundle. maxRequest is the default of
// limits.maxRequestBodyBytes.
func (g *graphQLStage) read(maxRequest int64) {
	for _, r := range g.b.Resources() {
		if gw, ok := hub.Object[v1alpha1.Gateway](r); ok && gw != nil && g.gateway == nil {
			g.gateway, g.attached = r, hasPolicies(g.b, gw.Spec.Policies)
			if l := gw.Spec.Limits; l != nil && l.MaxRequestBodyBytes != nil {
				maxRequest = int64(*l.MaxRequestBodyBytes)
			}
		}
	}
	g.most = graphql.BudgetBytes(maxRequest)
	index := map[string]*trustedMap{}
	for _, r := range g.b.Resources() {
		if rt, ok := hub.Object[v1alpha1.Route](r); ok && rt != nil {
			g.route(r, &rt.Spec, index)
			continue
		}
		cfg, ok := r.Config.(*v1alpha1.ValidationGraphQLConfig)
		if !ok || cfg == nil {
			continue
		}
		// As validate.Supergraph: another value is as good as none.
		v, _ := g.b.PinnedValue(hub.PinnedTrustedDocuments, cfg.TrustedDocuments)
		if documents, ok := v.(*graphql.Trusted); ok {
			m := &trustedMap{policy: r, documents: documents}
			g.maps = append(g.maps, m)
			index[r.Name] = m
		}
	}
}

// route adds the Route r, whose spec is spec, and joins it to the maps of
// trusted documents that its requests use. index has these maps by the name of
// their Policy: in canonical order every Policy comes before the Routes.
func (g *graphQLStage) route(r *hub.Resource, spec *v1alpha1.RouteSpec, index map[string]*trustedMap) {
	rt := &graphQLRoute{r: r, settled: hasPolicies(g.b, spec.Policies) && hasPolicies(g.b, spec.ExcludePolicies)}
	// missing is set when an Upstream that may be a graphql one failed an
	// earlier stage.
	missing := false
	if o := spec.GraphQL; o != nil {
		rt.operation, rt.content, rt.graph = o.Operation, hub.PinnedName(o.Supergraph), validate.Supergraph(g.b, o)
	}
	if rt.content == "" {
		for _, e := range spec.Upstreams {
			up, ok := g.b.Upstream(e.Name)
			missing = missing || !ok
			rt.serves = rt.serves || ok && up.Spec.Protocol == v1alpha1.UpstreamProtocolGraphQL
		}
		rt.passes = rt.serves || rt.operation != nil
	} else {
		rt.serves = true
	}
	g.routes = append(g.routes, rt)
	c := g.chains[r.Name]
	if c == nil {
		rt.settled = false
		return
	}
	var runs []hub.Entry
	for _, e := range c.Client[phase.OnRequestBody] {
		if e.Type != v1alpha1.PolicyTypeValidationGraphQL {
			continue
		}
		policy, ok := g.b.Get(hub.ID{Kind: v1alpha1.KindPolicy, Name: e.Policy})
		if !ok {
			continue
		}
		runs = append(runs, e)
		if e.Scope == phase.ScopeRoute || rt.settled {
			cfg, _ := policy.Config.(*v1alpha1.ValidationGraphQLConfig)
			rt.limits = append(rt.limits, limitSet{Limits: graphql.LimitsOf(cfg), policy: policy})
		}
	}
	if rt.operation != nil || !rt.serves && !missing {
		// Its requests bring no document.
		return
	}
	// open is a Route of which nothing is known that would refuse a document.
	open := &graphQLRoute{r: r}
	for _, e := range runs {
		m := index[e.Policy]
		if m == nil {
			continue
		}
		on, ref := rt, attachment{holder: r.ID, index: e.Position, ref: e.Ref}
		if e.Scope == phase.ScopeGateway {
			ref.holder = g.gateway.ID
		}
		if !rt.serves || e.Scope == phase.ScopeGateway && !rt.settled {
			on = open
		}
		m.join(on, ref)
	}
	if !rt.serves {
		// The Gateway Policies that join it once its Upstreams are there.
		for _, gone := range c.Removed {
			if m := index[gone.Policy]; m != nil && gone.Reason == hub.NotServed {
				m.join(open, attachment{})
			}
		}
	}
}

// join adds a Route, which ref attaches the Policy of m to.
func (m *trustedMap) join(rt *graphQLRoute, ref attachment) {
	for i := range m.groups {
		if g := &m.groups[i]; g.rt.alike(rt) {
			g.refs = append(g.refs, ref)
			return
		}
	}
	m.groups = append(m.groups, trustingRoutes{rt: rt, refs: []attachment{ref}})
}

// alike reports whether rt and other run the same operations.
func (rt *graphQLRoute) alike(other *graphQLRoute) bool {
	return rt.passes == other.passes && (rt.graph != nil) == (other.graph != nil) && rt.content == other.content &&
		slices.EqualFunc(rt.limits, other.limits, func(a, b limitSet) bool { return a.policy == b.policy })
}

// run returns why rt does not run the operation o, as far as it is known, or
// nil, and the Policy whose limits it is held to. Its error is an
// *graphql.Error or that of ctx.
func (g *graphQLStage) run(ctx context.Context, rt *graphQLRoute, limits []limitSet, o *graphql.Operation) (*hub.Resource, error) {
	for _, l := range limits {
		err := g.under(ctx, rt, l.Limits, o)
		if e := (*graphql.Error)(nil); errors.As(err, &e) && e.Code == graphql.CodeTooLarge && g.gateway == nil {
			// The Gateway that failed may give a request more memory.
			err = nil
		}
		if err != nil {
			return l.policy, err
		}
	}
	return nil, nil
}

// under is run for the limits l alone.
func (g *graphQLStage) under(ctx context.Context, rt *graphQLRoute, l graphql.Limits, o *graphql.Operation) error {
	if rt.graph != nil {
		return rt.graph.Check(ctx, o, l, g.most)
	}
	if err := l.Check(o); err != nil || !rt.passes {
		return err
	}
	return l.CheckFields(o)
}

// limitsOf returns the limits that the fixed operation of rt is held to: those
// of its Policies, the defaults without one, and none where a failure hides
// which hold.
func (g *graphQLStage) limitsOf(rt *graphQLRoute) []limitSet {
	switch {
	case len(rt.limits) > 0:
		return rt.limits
	case rt.serves && rt.settled && g.attached:
		return []limitSet{{Limits: graphql.DefaultLimits()}}
	default:
		l := graphql.DefaultLimits()
		l.MaxDepth, l.MaxAliases, l.MaxFields, l.MaxComplexity = math.MaxInt, math.MaxInt, math.MaxInt, math.MaxInt
		return []limitSet{{Limits: l}}
	}
}

// fixed checks the graphql.operation of the Route rt: its document, which is
// one query or mutation that runs on the Route; its variables, each of which the
// document declares, with one for each that it needs; and its target, which
// names something that the document selects and, by the types of a supergraph at hand,
// that a value there can have.
func (g *graphQLStage) fixed(ctx context.Context, rt *graphQLRoute) (diag.List, error) {
	at := diag.Path{diag.Field("spec"), diag.Field("graphql"), diag.Field("operation")}
	document, variables := at.Append(diag.Field("document")), at.Append(diag.Field("variables"))
	f, err := graphql.ParseFixed(rt.operation.Document)
	if err != nil {
		return g.document(rt, document, nil, err)
	}
	var ds diag.List
	report := func(path diag.Path, message, hint string) {
		ds = append(ds, diag.Diagnostic{
			Code: validate.CodeSchema, Severity: diag.SeverityError, Location: locatePath(g.files, rt.r, path),
			Resource: rt.r.ResourceID(), Path: path, Message: message, Hint: hint,
		})
	}
	for _, name := range slices.Sorted(maps.Keys(rt.operation.Variables)) {
		if !f.Declares(name) {
			report(variables.Append(diag.Field(name)), "the operation declares no variable "+quoted(name), declared(f.Operation()))
		}
	}
	for _, name := range f.Required() {
		if _, ok := rt.operation.Variables[name]; !ok {
			report(variables, "the operation needs the variable "+quoted(name)+", which has no entry", "its type is non-null, and it has no default")
		}
	}
	// Stage H reports a target that is no dot path, and without one the answer is
	// all of the data.
	if target, err := jsonval.ParseDotPath(rt.operation.Target); err == nil {
		var types graphql.Types
		if rt.graph != nil {
			types = rt.graph.Types()
		}
		if no := f.Miss(target, types); no != nil {
			fault, hint := targetFault(rt.operation.Target, target[no.At], no)
			report(at.Append(diag.Field("target")), "target "+quoted(rt.operation.Target)+" "+fault, hint)
		}
	}
	policy, err := g.run(ctx, rt, g.limitsOf(rt), f.Operation())
	if err == nil {
		return ds, nil
	}
	no, err := g.document(rt, document, policy, err)
	return append(ds, no...), err
}

// targetFault returns what is wrong with target, whose segment seg names nothing by no,
// and the hint about it.
func targetFault(target string, seg jsonval.DotSegment, no *graphql.Miss) (fault, hint string) {
	segment := quoted(seg.Name)
	if seg.Star {
		segment = `"*"`
	}
	if no.In == nil {
		return "names nothing that the document selects", "in the place of " + segment + " it selects " + listed(no.Keys)
	}
	// The segments before it name something, so none of them has a dot of its own.
	above := strings.Join(strings.Split(target, ".")[:no.At], ".")
	value := quoted(above) + " has the type " + quoted(no.In.String())
	switch {
	case no.In.Elem != nil:
		return "names a field of a list", value + `: write a number or "*" before ` + segment + " for its elements"
	case no.Keys != nil:
		return "names an element of an object", value + ": in the place of " + segment + " the document selects " + listed(no.Keys)
	default:
		return "names a part of a plain value", value
	}
}

// declared lists the variables that the operation o declares, for a hint.
func declared(o *graphql.Operation) string {
	vs := o.Definition.Variables
	if len(vs) == 0 {
		return "it declares none"
	}
	names := make([]string, len(vs))
	for i := range vs {
		names[i] = vs[i].Name
	}
	return "it declares " + listed(names)
}

// listed returns names in quotes, the first few of many.
func listed(names []string) string {
	quotes := make([]string, 0, maxListed)
	for _, name := range names[:min(len(names), maxListed)] {
		quotes = append(quotes, quoted(name))
	}
	list := strings.Join(quotes, ", ")
	if len(names) > maxListed {
		list += " and " + strconv.Itoa(len(names)-maxListed) + " more"
	}
	return list
}

// document returns the finding that the document at path of rt is refused with
// err, under the limits of policy, or err itself when it is no
// *graphql.Error. A refusal with a place in the document sits at the file
// position of the character it is about, or at the field with the place at the
// end of the message (placeIn).
func (g *graphQLStage) document(rt *graphQLRoute, path diag.Path, policy *hub.Resource, err error) (diag.List, error) {
	var e *graphql.Error
	if !errors.As(err, &e) {
		return nil, err
	}
	d := diag.Diagnostic{
		Code: validate.CodeSchema, Severity: diag.SeverityError, Location: locatePath(g.files, rt.r, path),
		Resource: rt.r.ResourceID(), Path: path, Message: e.Explain(), Hint: e.Hint(), Related: g.limit(e, policy),
	}
	if e.Position.Line > 0 {
		n, _ := rt.r.Tree.At(path)
		if loc, ok := placeIn(g.files, g.text, rt.r, n, e.Position.Offset(rt.operation.Document)); ok {
			d.Location = loc
		} else {
			d.Message += " at " + e.Position.String()
		}
	}
	return diag.List{d}, nil
}

// limit returns the field that sets the limit which e is about, as the related
// location of its finding: that of the config of policy, or of the Gateway for
// the memory of a request. A default has none.
func (g *graphQLStage) limit(e *graphql.Error, policy *hub.Resource) []diag.Related {
	r, path := policy, diag.Path{diag.Field("spec"), diag.Field("config"), diag.Field(e.Limit)}
	switch {
	case e.Limit != "":
	case e.Code == graphql.CodeTooLarge:
		r, path = g.gateway, diag.Path{diag.Field("spec"), diag.Field("limits"), diag.Field("maxRequestBodyBytes")}
	default:
		return nil
	}
	if r == nil || r.Tree == nil {
		return nil
	}
	n, ok := r.Tree.At(path)
	if !ok || n.Style == tree.StyleDefaulted {
		return nil
	}
	return []diag.Related{{Location: locate(g.files, r, n.Pos), Message: relatedLimit}}
}

// trusted returns the finding about the document i of m, or nil when the Routes
// that trust it run it (graphql.Trusted.Check). Where only some of these Routes
// refuse it, it has the PolicyRefs that attach the Policy to them as related
// locations.
func (g *graphQLStage) trusted(ctx context.Context, m *trustedMap, i int) (*diag.Diagnostic, error) {
	cfg, _ := m.policy.Config.(*v1alpha1.ValidationGraphQLConfig)
	runs := make([]func(*graphql.Operation) error, len(m.groups))
	// by has the last refusal of each group, and the Policy with its limits.
	by := make([]struct {
		err    error
		policy *hub.Resource
	}, len(m.groups))
	for at, group := range m.groups {
		if group.rt.passes && len(group.rt.limits) == 1 {
			// The limits are those of the Policy itself, which Check applies.
			continue
		}
		runs[at] = func(o *graphql.Operation) error {
			by[at].policy, by[at].err = g.run(ctx, group.rt, group.rt.limits, o)
			return by[at].err
		}
	}
	no, err := m.documents.Check(i, graphql.LimitsOf(cfg), runs)
	if no == nil {
		return nil, err
	}
	policy := m.policy
	if len(no.By) > 0 && errors.Is(by[no.By[0]].err, no.Reason) {
		policy = by[no.By[0]].policy
	}
	path := diag.Path{diag.Field("spec"), diag.Field("config"), diag.Field("trustedDocuments")}
	d := &diag.Diagnostic{
		Code: no.Code, Severity: diag.SeverityError, Location: locatePath(g.files, m.policy, path),
		Resource: m.policy.ResourceID(), Path: path, Message: no.Text(), Hint: no.Hint, Related: g.limit(no.Reason, policy),
	}
	if len(no.By) < len(m.groups) {
		var refs []attachment
		for _, at := range no.By {
			refs = append(refs, m.groups[at].refs...)
		}
		slices.SortFunc(refs, compareAttachments)
		refs = slices.CompactFunc(refs, func(a, b attachment) bool { return compareAttachments(a, b) == 0 })
		for _, a := range refs {
			d.Related = append(d.Related, diag.Related{Location: a.ref, Message: relatedAttached})
		}
	}
	return d, nil
}

// quoted returns s in double quotes, maxQuoted code points of it at most.
func quoted(s string) string {
	if r := []rune(s); len(r) > maxQuoted {
		s = string(r[:maxQuoted]) + "..."
	}
	return strconv.Quote(s)
}
