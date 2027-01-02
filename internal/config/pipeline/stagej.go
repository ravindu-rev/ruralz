// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math/bits"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/registry"
	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// CodeCEL is RZ-CFG-014: a CEL syntax, type or unavailable-variable error,
// the code stage J gives a finding the compiler reports without one.
const CodeCEL = "RZ-CFG-014"

// CodeHotKey is RZ-CFG-043, the warning about a ratelimit limit keyed by a
// constant that needs more State Store calls per second than one shard
// sustains.
const CodeHotKey = "RZ-CFG-043"

// hotKeyRate is the rate, in requests per second, above which a limit
// keyed by a constant needs more State Store calls than one shard
// sustains: 25% of a shard's 100,000 calls per second (hypothesis,
// docs/architecture/11-scalability-and-distributed-state.md "Distributed
// rate limits").
const hotKeyRate = 25_000

// relatedAttached is the message of the related location of each
// attaching PolicyRef whose site yields a CEL finding.
const relatedAttached = "attached at"

// ErrPlace marks an x-ruralz-cel field that maps to no place of
// expr.Places: the schema and the CEL contract disagree, a fault of the
// release, never of the Bundle.
var ErrPlace = errors.New("pipeline: an x-ruralz-cel field maps to no CEL place")

// attachment is one PolicyRef that attaches a Policy some Route's
// effective chain runs: the Gateway, Route or Upstream whose spec.policies
// holds it, its position there, its location, the Phases the Policy runs
// in at its scope, and whether every Route whose chain runs it decodes its
// request for one ai Upstream (decodesAI), so the Policy may read ai. Or it
// is the mqtt.authentication of a listener (signIns).
type attachment struct {
	holder tree.ID
	index  int
	ref    diag.Location
	scope  phase.Scope
	phases phase.Set
	ai     bool
}

// compareAttachments orders attachments canonically: by the holder's kind
// (hub.KindOrder) and name, then by position in its list.
func compareAttachments(a, b attachment) int {
	return cmp.Or(
		cmp.Compare(hub.KindOrder(a.holder.Kind), hub.KindOrder(b.holder.Kind)),
		cmp.Compare(a.holder.Name, b.holder.Name),
		cmp.Compare(a.index, b.index),
	)
}

// decodesAI reports whether the Node decodes the request of the Route named
// name for one ai Upstream, the one entry of its spec.upstreams, so a
// Policy reads ai there (docs/architecture/02-configuration-model.md
// "Variables"). On a composition each step decodes a request of its own,
// so no Policy does.
func decodesAI(b *hub.Bundle, name string) bool {
	r, ok := b.Route(name)
	if !ok || len(r.Spec.Upstreams) != 1 {
		return false
	}
	u, ok := b.Upstream(r.Spec.Upstreams[0].Name)
	return ok && u.Spec.Protocol == v1alpha1.UpstreamProtocolAI
}

// signIns calls add for the Policy that signs the devices of a listener in,
// its mqtt.authentication, of each listener of the Gateway gw that has one of a
// type that can. It runs as one attached to the Gateway would, in
// onRequestHeaders alone, and its place is before spec.policies
// (docs/architecture/07-multi-protocol.md "Sign-in").
func signIns(b *hub.Bundle, gw *hub.Resource, files *tree.FileTable, add func(policy string, a attachment)) {
	g, ok := hub.Object[v1alpha1.Gateway](gw)
	if !ok || g == nil {
		return
	}
	for i, l := range g.Spec.Listeners {
		if l.MQTT == nil || !hub.TakesDevices(l.Protocol) {
			continue
		}
		p, ok := b.Policy(l.MQTT.Authentication)
		if !ok || !hub.SignsIn(p.Spec.Type) {
			continue
		}
		at := diag.Path{diag.Field("spec"), diag.Field("listeners"), diag.Keyed("name", l.Name), diag.Field("mqtt"), diag.Field("authentication")}
		add(p.Metadata.Name, attachment{
			holder: gw.ID, index: i - len(g.Spec.Listeners), ref: locatePath(files, gw, at),
			scope: phase.ScopeGateway, phases: phase.Of(phase.OnRequestHeaders),
		})
	}
}

// attachmentsOf returns, by Policy name, the attaching PolicyRefs of every
// Policy that some Route's effective chain runs, in canonical order: a
// Gateway PolicyRef once, however many Routes inherit it. A Policy that signs
// the devices of a listener in runs too, whether a chain has it or not. files
// locates the field that names it; nil is for a caller that reports none.
func attachmentsOf(b *hub.Bundle, chains map[string]*hub.Chain, files *tree.FileTable) map[string][]attachment {
	var gateway tree.ID
	out := map[string][]attachment{}
	for _, r := range b.Resources() {
		if r.Kind == v1alpha1.KindGateway {
			gateway = r.ID
			signIns(b, r, files, func(policy string, a attachment) { out[policy] = append(out[policy], a) })
			break
		}
	}
	type key struct {
		holder tree.ID
		index  int
	}
	// seen holds the index of each PolicyRef among its Policy's
	// attachments.
	seen := map[key]int{}
	add := func(e hub.Entry, holder tree.ID, ai bool) {
		k := key{holder: holder, index: e.Position}
		if i, ok := seen[k]; ok {
			a := &out[e.Policy][i]
			a.ai = a.ai && ai
			return
		}
		seen[k] = len(out[e.Policy])
		out[e.Policy] = append(out[e.Policy], attachment{holder: holder, index: e.Position, ref: e.Ref, scope: e.Scope, phases: e.Phases, ai: ai})
	}
	for _, name := range slices.Sorted(maps.Keys(chains)) {
		c := chains[name]
		if c == nil {
			continue
		}
		route := tree.ID{Kind: v1alpha1.KindRoute, Name: name}
		ai := decodesAI(b, name)
		for p := range phase.Count {
			for _, e := range c.Client[p] {
				if e.Scope == phase.ScopeGateway {
					add(e, gateway, ai)
				} else {
					add(e, route, ai)
				}
			}
		}
		for _, l := range c.Legs {
			up := tree.ID{Kind: v1alpha1.KindUpstream, Name: l.Upstream}
			for p := range phase.Count {
				for _, e := range l.Phases[p] {
					add(e, up, ai)
				}
			}
		}
	}
	for _, as := range out {
		slices.SortFunc(as, compareAttachments)
	}
	return out
}

// siteGroup is one site of a Policy's fields: a scope, the first Phase the
// Policy runs in there, whether it gates the request body there and whether
// the Node has decoded the request for an ai Upstream, with the attaching
// PolicyRefs that share it.
type siteGroup struct {
	scope     phase.Scope
	first     phase.Phase
	gatesBody bool
	ai        bool
	refs      []attachment
}

// site returns the group's site of the Policy field at place whose result
// is result: the result a transform set[] valueExpression takes by its
// entry's target (entryResult), else 0 for the place's own.
func (g siteGroup) site(place expr.PlaceID, t v1alpha1.PolicyType, result expr.Result) expr.Site {
	s := expr.Site{Place: place, Scope: g.scope, PolicyType: t, Result: result, AI: g.ai}
	if place == expr.PlacePolicyWhen {
		s.FirstPhase, s.GatesBody = g.first, g.gatesBody
	}
	return s
}

// celStage is stage J of one run: it compiles every CEL expression of the
// Bundle stage G built at each of its sites and checks its cost
// (docs/architecture/02-configuration-model.md "Allowed places",
// "Variables", "Limits"). It is immutable but for its cache once built.
type celStage struct {
	p     *Pipeline
	b     *hub.Bundle
	files *tree.FileTable
	text  func(tree.FileID) ([]byte, bool)
	// levels are the schema levels the run renders at (Request.Levels), and
	// isCanonical says that it reads canonical content, which a later release
	// may have written.
	levels      map[string]int
	isCanonical bool
	attached    map[string][]attachment
	sites       sites
	cache       sync.Map
}

// celResult is what stage J found in one resource.
type celResult struct {
	ds   diag.List
	uses []hub.CELUse
	// level is the highest schema level of a variable its expressions read.
	level int
	err   error
}

// expressions is what stage J found in a Bundle.
type expressions struct {
	// uses holds every expression with its site (hub.Validated.CEL).
	uses []hub.CELUse
	// level is the highest schema level of a variable an expression reads, in
	// the hub's field set; 0 when each has been there from the level of its
	// field on.
	level int
	// ds holds the findings of each resource, in canonical order.
	ds []diag.List
}

// compileCEL runs stage J on b, whose effective chains are chains, on the
// worker pool: one unit per resource. text reads the files of in. The error is
// for ctx or a fault of the release (ErrPlace, or a Policy type the registry
// does not list).
func (p *Pipeline) compileCEL(ctx context.Context, b *hub.Bundle, chains map[string]*hub.Chain, in input, text func(tree.FileID) ([]byte, bool)) (*expressions, error) {
	j := &celStage{
		p: p, b: b, files: in.files, text: text, levels: in.levels, isCanonical: in.isCanonical, attached: attachmentsOf(b, chains, in.files),
	}
	j.sites = sites{cel: p.cel, reg: p.reg, cache: &j.cache}
	rs := b.Resources()
	out := make([]celResult, len(rs))
	if err := p.parallel(ctx, len(rs), func(w *worker, i int) { out[i] = j.resource(w, rs[i]) }); err != nil {
		return nil, err
	}
	all := &expressions{ds: make([]diag.List, len(rs))}
	for i := range out {
		if out[i].err != nil {
			return nil, out[i].err
		}
		all.uses = append(all.uses, out[i].uses...)
		all.level = max(all.level, out[i].level)
		all.ds[i] = out[i].ds
	}
	return all, nil
}

// frame is what the walk of one resource knows about a position: the
// nearest position at or above it that no default produced.
type frame struct {
	best      tree.Pos
	defaulted bool
}

// resource compiles the expressions of r, a unit of the pool. A resource
// without a tree or a typed view, which stage G never hands over, has no
// site to compile at.
func (j *celStage) resource(w *worker, r *hub.Resource) celResult {
	var out celResult
	if r == nil || r.Tree == nil || r.Object == nil {
		return out
	}
	policy, _ := hub.Object[v1alpha1.Policy](r)
	route, _ := hub.Object[v1alpha1.Route](r)
	if (r.Kind == v1alpha1.KindPolicy && policy == nil) || (r.Kind == v1alpha1.KindRoute && route == nil) {
		return out
	}
	var (
		ptype    v1alpha1.PolicyType
		groups   []siteGroup
		attached bool
		grouped  bool
	)
	if policy != nil {
		ptype = policy.Spec.Type
	}
	err := j.fields(r, ptype, func(f field, place expr.PlaceID) error {
		if policy == nil {
			site := expr.Site{Place: place}
			if route != nil {
				site = RouteSite(route, place, stepOf(f.path))
			}
			j.single(w, &out, f, site)
			return nil
		}
		if !grouped {
			var err error
			if groups, attached, err = j.groups(r, policy); err != nil {
				return err
			}
			grouped = true
		}
		if attached {
			j.perAttachment(w, &out, f, groups, place, ptype)
		} else {
			j.everyScope(w, &out, f, groups, place, ptype)
		}
		return nil
	})
	if err == nil && r.Kind == v1alpha1.KindUpstream {
		err = j.credentialReads(w, &out, r)
	}
	if err != nil {
		out.err = err
		return out
	}
	if ptype == v1alpha1.PolicyTypeRateLimit {
		j.hotKey(w, &out, r, groups)
	}
	return out
}

// fields calls visit for every CEL expression of r, a Policy of type ptype
// or a resource of another kind, in document order, with its place. It ends
// at the first error of visit, or with ErrPlace.
func (j *celStage) fields(r *hub.Resource, ptype v1alpha1.PolicyType, visit func(f field, place expr.PlaceID) error) error {
	stack := make([]frame, 0, 16)
	return j.p.hub.Walk(string(r.Kind), r.Tree, func(c *schemaidx.Cursor) error {
		d := c.Depth()
		stack = stack[:min(d, len(stack))]
		var fr frame
		if d > 0 && len(stack) > 0 {
			fr = stack[len(stack)-1]
		}
		if c.Node != nil {
			fr.defaulted = fr.defaulted || c.Node.Style == tree.StyleDefaulted
			if !fr.defaulted && c.Node.Pos.Known() {
				fr.best = c.Node.Pos
			}
		}
		stack = append(stack, fr)
		if c.Info.Node == nil {
			// Free content holds no x-ruralz-cel field.
			return schemaidx.ErrSkipChildren
		}
		k := c.Info.Keywords()
		if k.CEL == nil || c.Node == nil || c.Node.Kind != tree.KindString || c.Node.Text == "" {
			return nil
		}
		path := c.Path()
		place, ok := PlaceOf(r.Kind, ptype, path)
		if !ok {
			return fmt.Errorf("%w: %s %s", ErrPlace, r.ID, path)
		}
		return visit(field{r: r, path: path, node: c.Node, loc: j.location(r, fr.best), since: k.SinceVariables}, place)
	})
}

// hotKey adds the RZ-CFG-043 warnings of ratelimit Policy r: without
// localOnly, a config.key that is absent or whose compiled program reads
// no variable but region, which is one text on every request of a Node,
// sends every request of a limit to one State Store shard, so
// each limits[] entry above hotKeyRate requests per second is a warning
// at that entry (configuration model, RZ-CFG-043). The key compiles at
// the first of the Policy's sites, groups, when it has any; a key that
// does not compile yields no warning, since its field has a finding of
// its own.
func (j *celStage) hotKey(w *worker, out *celResult, r *hub.Resource, groups []siteGroup) {
	cfg, ok := r.Config.(*v1alpha1.RateLimitConfig)
	if !ok || cfg == nil || (cfg.LocalOnly != nil && *cfg.LocalOnly) {
		return
	}
	var hot []int
	for i, l := range cfg.Limits {
		if aboveRate(l.Requests, time.Duration(l.Window), hotKeyRate) {
			hot = append(hot, i)
		}
	}
	if len(hot) == 0 {
		return
	}
	if cfg.Key != "" {
		site := expr.Site{Place: expr.PlaceRateLimitKey, PolicyType: v1alpha1.PolicyTypeRateLimit}
		if len(groups) > 0 {
			site = groups[0].site(expr.PlaceRateLimitKey, v1alpha1.PolicyTypeRateLimit, 0)
		}
		prg, _ := j.p.cel.NewBuilder(nil, expr.InputCaps{}).Compile(site, cfg.Key)
		w.yield()
		if prg == nil || prg.Refs().Vars&^expr.VarRegion != 0 {
			return
		}
	}
	for _, i := range hot {
		path := diag.Path{diag.Field("spec"), diag.Field("config"), diag.Field("limits"), diag.Index(i)}
		var pos tree.Pos
		if n, ok := r.Tree.At(path); ok {
			pos = n.Pos
		}
		out.ds = append(out.ds, diag.Diagnostic{
			Code: CodeHotKey, Severity: diag.SeverityWarning, Location: j.location(r, pos),
			Resource: r.ResourceID(), Path: path,
			Message: "limit " + strconv.Itoa(i) + " allows more than " + strconv.Itoa(hotKeyRate) +
				" requests per second on a constant key, more State Store calls than one shard sustains",
			Hint: "set localOnly, or a key that reads a variable",
		})
	}
}

// aboveRate reports whether requests per window exceeds perSecond per
// second: requests × 1s > perSecond × window, compared exactly.
func aboveRate(requests int64, window time.Duration, perSecond uint64) bool {
	if requests <= 0 {
		return false
	}
	if window <= 0 {
		return true
	}
	lhsHi, lhsLo := bits.Mul64(uint64(requests), uint64(time.Second))
	rhsHi, rhsLo := bits.Mul64(perSecond, uint64(window))
	return lhsHi > rhsHi || (lhsHi == rhsHi && lhsLo > rhsLo)
}

// field is one CEL expression: its resource, path, node, the location
// of the field, or of its nearest authored ancestor when a default wrote
// it, and the schema level of each variable that a later level gave it, in the
// hub's field set.
type field struct {
	r     *hub.Resource
	path  diag.Path
	node  *tree.Node
	loc   diag.Location
	since map[string]int
}

// use returns the hub.CELUse of f at site.
func (f field) use(site expr.Site) hub.CELUse {
	return hub.CELUse{Site: site, Expr: f.node.Text, Resource: *f.r.ResourceID(), Path: f.path, Loc: f.loc}
}

// issueKey identifies a distinct issue of an expression: one diagnostic
// reports it however many sites raise it. Its hint is no part of it, since
// that says what the site declares.
type issueKey struct {
	code, message        string
	offset, line, column int
}

// keyOf returns the key of is.
func keyOf(is expr.Issue) issueKey {
	return issueKey{code: is.Code, message: is.Message, offset: is.Offset, line: is.Line, column: is.Column}
}

// joinHint makes the hint of is, found at one site of place, hold at the
// site of other too, the same issue: of the variables a hint lists it keeps
// those both sites declare, and of two suggestions the first.
func joinHint(is *expr.Issue, other expr.Issue, place expr.PlaceID) {
	switch {
	case is.Declared != 0 && other.Declared != 0:
		is.Declared &= other.Declared
		is.Hint = expr.DeclaredHint(place, is.Declared)
	case is.Hint == "":
		is.Hint = other.Hint
	default:
	}
}

// single compiles a field that has one site: every field outside a
// Policy.
func (j *celStage) single(w *worker, out *celResult, f field, site expr.Site) {
	seen := map[issueKey]bool{}
	for _, is := range j.check(w, site, f.node.Text) {
		k := keyOf(is)
		if seen[k] {
			continue
		}
		seen[k] = true
		out.ds = append(out.ds, j.diagnostic(f, is, nil))
	}
	j.variables(w, out, f, []expr.Site{site})
	out.uses = append(out.uses, f.use(site))
}

// perAttachment compiles a field of a Policy that some Route's chain runs,
// or that signs devices in, once per site of its attachments, and reports
// each distinct issue once, with each attaching PolicyRef whose site yields
// it as a related location in canonical order (configuration model,
// "Diagnostics and source map").
func (j *celStage) perAttachment(w *worker, out *celResult, f field, groups []siteGroup, place expr.PlaceID, t v1alpha1.PolicyType) {
	type found struct {
		is   expr.Issue
		refs []attachment
	}
	var all []found
	index := map[issueKey]int{}
	result := entryResult(f.r, place, f.path)
	at := make([]expr.Site, 0, len(groups))
	for _, g := range groups {
		site := g.site(place, t, result)
		at = append(at, site)
		for _, is := range j.check(w, site, f.node.Text) {
			k := keyOf(is)
			if i, ok := index[k]; ok {
				joinHint(&all[i].is, is, place)
				all[i].refs = append(all[i].refs, g.refs...)
				continue
			}
			index[k] = len(all)
			all = append(all, found{is: is, refs: slices.Clone(g.refs)})
		}
		out.uses = append(out.uses, f.use(site))
	}
	for _, fd := range all {
		slices.SortFunc(fd.refs, compareAttachments)
		fd.refs = slices.CompactFunc(fd.refs, func(a, b attachment) bool { return compareAttachments(a, b) == 0 })
		related := make([]diag.Related, len(fd.refs))
		for i, a := range fd.refs {
			related[i] = diag.Related{Location: a.ref, Message: relatedAttached}
		}
		out.ds = append(out.ds, j.diagnostic(f, fd.is, related))
	}
	j.variables(w, out, f, at)
}

// everyScope compiles a field of a Policy nothing runs at every scope its
// type allows, and reports only the issues every one of those sites
// raises, so an expression some attachment would accept is never refused
// (configuration model, "Variables"). Such a field never runs, so it is not
// listed in hub.Validated.CEL, but a Node compiles it as here, so the variables
// it reads count for the level of the Revision.
func (j *celStage) everyScope(w *worker, out *celResult, f field, groups []siteGroup, place expr.PlaceID, t v1alpha1.PolicyType) {
	var common []expr.Issue
	result := entryResult(f.r, place, f.path)
	at := make([]expr.Site, len(groups))
	for i, g := range groups {
		at[i] = g.site(place, t, result)
	}
	j.variables(w, out, f, at)
	for i, site := range at {
		iss := j.check(w, site, f.node.Text)
		if i == 0 {
			seen := map[issueKey]bool{}
			for _, is := range iss {
				if k := keyOf(is); !seen[k] {
					seen[k] = true
					common = append(common, is)
				}
			}
			continue
		}
		raised := make(map[issueKey]expr.Issue, len(iss))
		for _, is := range iss {
			raised[keyOf(is)] = is
		}
		kept := common[:0]
		for _, is := range common {
			if other, ok := raised[keyOf(is)]; ok {
				joinHint(&is, other, place)
				kept = append(kept, is)
			}
		}
		if common = kept; len(common) == 0 {
			return
		}
	}
	for _, is := range common {
		out.ds = append(out.ds, j.diagnostic(f, is, nil))
	}
}

// groups returns the site groups of Policy r. attached is true when some
// Route's effective chain runs it, or a listener signs devices in with it:
// one group per distinct site of its attachments, in the canonical order of
// their first PolicyRef. Otherwise there is one group per scope its type
// allows, with the Phases it would run in there (its declared Phases when
// its config subscribes it to none), on a Route with an ai Upstream, where
// it may read every variable it could anywhere, and a single group without
// a scope when no scope allows it, as for a plugin Policy whose Plugin's
// Phases fit no leg.
func (j *celStage) groups(r *hub.Resource, p *v1alpha1.Policy) (gs []siteGroup, attached bool, err error) {
	add := func(scope phase.Scope, phases phase.Set, ai bool, ref *attachment) {
		first, _ := phases.First()
		gb := j.sites.gatesBody(r, p, scope, phases)
		for i := range gs {
			if gs[i].scope == scope && gs[i].first == first && gs[i].gatesBody == gb && gs[i].ai == ai {
				if ref != nil {
					gs[i].refs = append(gs[i].refs, *ref)
				}
				return
			}
		}
		g := siteGroup{scope: scope, first: first, gatesBody: gb, ai: ai}
		if ref != nil {
			g.refs = []attachment{*ref}
		}
		gs = append(gs, g)
	}
	if as := j.attached[p.Metadata.Name]; len(as) > 0 {
		for i := range as {
			add(as[i].scope, as[i].phases, as[i].ai, &as[i])
		}
		return gs, true, nil
	}
	e, ok := j.p.reg.Lookup(p.Spec.Type)
	if !ok {
		return nil, false, fmt.Errorf("pipeline: Policy %s: %w %q", p.Metadata.Name, registry.ErrUnknownType, p.Spec.Type)
	}
	var pluginPhases []v1alpha1.Phase
	if p.Spec.Type == v1alpha1.PolicyTypePlugin {
		if pl, ok := j.b.Plugin(p.Spec.Plugin); ok {
			pluginPhases = pl.Spec.Phases
		}
	}
	for _, scope := range []phase.Scope{phase.ScopeGateway, phase.ScopeRoute, phase.ScopeUpstream} {
		if !e.Scopes.Has(scope) {
			continue
		}
		phases, err := j.p.reg.Phases(registry.Attachment{Policy: p, Config: r.Config, Scope: scope, PluginPhases: pluginPhases}, j.p.body)
		var se *registry.ScopeError
		switch {
		case errors.As(err, &se):
			continue
		case err != nil:
			return nil, false, fmt.Errorf("pipeline: Policy %s at %s scope: %w", p.Metadata.Name, scope, err)
		}
		if phases.Empty() {
			phases = e.Phases
			if scope == phase.ScopeUpstream {
				phases = e.UpstreamPhases
			}
		}
		add(scope, phases, true, nil)
	}
	if len(gs) == 0 {
		gs = []siteGroup{{ai: true}}
	}
	return gs, false, nil
}

// check compiles src at site, once per run for each distinct site and
// source, and yields the worker after the compile.
func (j *celStage) check(w *worker, site expr.Site, src string) []expr.Issue {
	key := siteKey(site) + src
	if v, ok := j.cache.Load(key); ok {
		iss, _ := v.([]expr.Issue)
		return iss
	}
	iss := j.p.cel.Check(site, src)
	j.cache.Store(key, iss)
	w.yield()
	return iss
}

// diagnostic returns the finding of issue is of field f. An issue with a
// position in the expression sits at the file position of its character
// when the field is a plain scalar or a quoted scalar on one line
// (placeIn); otherwise at the field, and its message then ends with
// "at L:C", the line and column within the expression. An issue without a
// position, such as the cost ceiling, sits at the field.
//
// A name the site does not have is RZ-CFG-024 in canonical content: every
// expression of it compiled in the release that wrote it, so the name is of a
// later one.
func (j *celStage) diagnostic(f field, is expr.Issue, related []diag.Related) diag.Diagnostic {
	d := diag.Diagnostic{
		Code: cmp.Or(is.Code, CodeCEL), Severity: diag.SeverityError, Location: f.loc,
		Resource: f.r.ResourceID(), Path: f.path, Message: is.Message, Hint: is.Hint, Related: related,
	}
	if is.Offset >= 0 {
		if loc, ok := placeIn(j.files, j.text, f.r, f.node, is.Offset); ok {
			d.Location = loc
		} else if is.Line > 0 {
			d.Message += " at " + strconv.Itoa(is.Line) + ":" + strconv.Itoa(is.Column)
		}
	}
	if j.isCanonical && is.Undeclared {
		d.Code, d.Hint = CodeNewer, ""
		d.Message += ", unknown to " + j.p.hub.APIVersion() + " at schema level " + strconv.Itoa(j.p.hub.Level()) + "; the content comes from a newer release"
	}
	return d
}

// placeIn returns the location of the character at byte offset off of the
// string that the node n of r holds; false where the file does not show it at
// one place (scalarPos), so a finding about it sits at the field and says the
// place at the end of its message.
func placeIn(files *tree.FileTable, text func(tree.FileID) ([]byte, bool), r *hub.Resource, n *tree.Node, off int) (diag.Location, bool) {
	if text == nil || n == nil {
		return diag.Location{}, false
	}
	src, ok := text(n.Pos.File)
	if !ok {
		return diag.Location{}, false
	}
	pos, ok := scalarPos(n, off, src)
	if !ok {
		return diag.Location{}, false
	}
	return locate(files, r, pos), true
}

// location converts pos, a position in r's tree, to a location: through
// the run's FileTable, else with r's own file name when pos lies in the
// file of r's root, otherwise, and for an unknown position, r's start.
func (j *celStage) location(r *hub.Resource, pos tree.Pos) diag.Location {
	return locate(j.files, r, pos)
}

// locate is celStage.location for any stage of this package.
func locate(files *tree.FileTable, r *hub.Resource, pos tree.Pos) diag.Location {
	if !pos.Known() {
		return r.Source.Start
	}
	if files != nil {
		if loc := files.Location(pos); loc.File != "" {
			return loc
		}
	}
	if r.Tree != nil && pos.File == r.Tree.Pos.File && r.Source.File != "" {
		return diag.Location{File: r.Source.File, Line: int(pos.Line), Column: int(pos.Column)}
	}
	return r.Source.Start
}
