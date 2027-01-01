// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package precedence

import (
	"bytes"
	"cmp"
	"encoding/hex"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/registry"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// gen draws small numbers from fuzz input; past the end it yields 0.
type gen struct {
	data []byte
	i    int
}

func (g *gen) next(n int) int {
	if n <= 1 || g.i >= len(g.data) {
		g.i++
		return 0
	}
	v := int(g.data[g.i]) % n
	g.i++
	return v
}

func (g *gen) flip() bool { return g.next(2) == 1 }

// fuzzTypes are the attachable types the generator draws from; scopes the
// registry rejects exercise RZ-CFG-020.
func fuzzTypes() []v1alpha1.PolicyType {
	return []v1alpha1.PolicyType{
		v1alpha1.PolicyTypeAuthJWT, v1alpha1.PolicyTypeAuthAPIKey, v1alpha1.PolicyTypeAuthzCEL, v1alpha1.PolicyTypeAuthzIP,
		v1alpha1.PolicyTypeRateLimit, v1alpha1.PolicyTypeQuota, v1alpha1.PolicyTypeValidationJSONSchema, v1alpha1.PolicyTypeCORS,
		v1alpha1.PolicyTypeCache, v1alpha1.PolicyTypeHeaders, v1alpha1.PolicyTypeTransformRequest, v1alpha1.PolicyTypeTransformResponse,
		v1alpha1.PolicyTypeAuthUpstreamOAuth2, v1alpha1.PolicyTypePlugin, v1alpha1.PolicyTypeAITokenBudget, v1alpha1.PolicyTypeAIGuardrail,
	}
}

// genBundle builds a random Bundle of Gateway, Route and Upstream
// attachments of registry types, with slots, overridable: false,
// failureMode open, missing Policies and Plugins, Route Upstreams and
// composition steps in any order, what the protocol rules read
// (genProtocols), and which Routes take messages (genMessages).
func genBundle(data []byte) *hub.Bundle {
	g := &gen{data: data}
	b := newBuilder()
	// Every Phase, so a Plugin can put two or more entries in each Phase
	// of either leg kind (TestFuzzSeedsCoverLaws).
	phases := make([]v1alpha1.Phase, 0, phase.Count)
	for p := range phase.Count {
		phases = append(phases, p.V1alpha1())
	}
	for i := range 3 {
		var ps []v1alpha1.Phase
		for _, p := range phases {
			if g.next(3) == 0 {
				ps = append(ps, p)
			}
		}
		b.plugin(fmt.Sprintf("pl%d", i), ps...)
	}
	types := fuzzTypes()
	slots := []string{"", "s1", "s2", "auth", "cors"}
	n := 4 + g.next(10)
	pool := make([]string, 0, n+1)
	for i := range n {
		name := fmt.Sprintf("p%d", i)
		typ := types[g.next(len(types))]
		var mods []func(*v1alpha1.PolicySpec)
		if s := slots[g.next(len(slots))]; s != "" {
			mods = append(mods, slot(s))
		}
		if g.next(3) == 0 {
			mods = append(mods, locked)
		}
		if g.next(4) == 0 {
			mods = append(mods, failOpen)
		}
		var cfg any
		switch typ {
		case v1alpha1.PolicyTypeHeaders:
			cfg = headersCfg(g.flip(), g.flip())
		case v1alpha1.PolicyTypeTransformRequest:
			cfg = []*v1alpha1.TransformRequestConfig{{}, {Body: "x"}, headerReqCfg()}[g.next(3)]
		case v1alpha1.PolicyTypeTransformResponse:
			cfg = &v1alpha1.TransformResponseConfig{Body: []string{"", "x"}[g.next(2)]}
		case v1alpha1.PolicyTypeAuthzCEL:
			cfg = authzCfg([]string{"", "auth.ok", "request.body.ok"}[g.next(3)])
		case v1alpha1.PolicyTypePlugin:
			classes := []v1alpha1.FilterClass{
				v1alpha1.FilterClassCORS, v1alpha1.FilterClassAuth, v1alpha1.FilterClassAuthz, v1alpha1.FilterClassAdmission,
				v1alpha1.FilterClassValidation, v1alpha1.FilterClassCache, v1alpha1.FilterClassUpstreamAuth,
				v1alpha1.FilterClassTransform, v1alpha1.FilterClassCustom,
			}
			mods = append(mods, pluginOf(fmt.Sprintf("pl%d", g.next(4)), classes[g.next(len(classes))]))
		default:
		}
		b.policy(name, typ, cfg, mods...)
		pool = append(pool, name)
	}
	pool = append(pool, "ghost")
	pick := func(limit int) []string {
		var out []string
		for range g.next(limit + 1) {
			out = append(out, pool[g.next(len(pool))])
		}
		return out
	}
	gw := b.gateway(pick(6)...)
	var us []*v1alpha1.Upstream
	for i := range 2 {
		us = append(us, b.upstream(fmt.Sprintf("u%d", i), pick(3)...))
	}
	// Upstream names in drawn order (u2 does not exist), and sometimes
	// composition steps, so the leg order rule sees unsorted, repeated
	// and missing names.
	upstreams := []string{"u0", "u1", "u2"}
	var routes []*v1alpha1.Route
	for i := range 1 + g.next(3) {
		var ups []string
		for range g.next(4) {
			ups = append(ups, upstreams[g.next(len(upstreams))])
		}
		rt := b.route(fmt.Sprintf("r%d", i), pick(5), pick(3), ups)
		routes = append(routes, rt)
		if g.next(3) == 0 {
			rt.Spec.Composition = &v1alpha1.Composition{Mode: v1alpha1.CompositionModeSequential}
			for j := range 1 + g.next(3) {
				rt.Spec.Composition.Steps = append(rt.Spec.Composition.Steps, v1alpha1.CompositionStep{
					Name: fmt.Sprintf("s%d", j), Upstream: upstreams[g.next(len(upstreams))],
				})
			}
		}
	}
	genProtocols(g, b, gw, us, routes, upstreams)
	genMessages(g, b, gw, routes)
	return b.bundle()
}

// genMessages draws, after everything else again, up to four Policies of the
// types that no message of an event source can have, each added to one list; up to
// three listeners, each an http one or one of devices, which sign in by a Policy
// that some list names, or by none; and on each Route whether it takes
// messages: those of event sources, of some of the listeners or of all of them.
func genMessages(g *gen, b *builder, gw *v1alpha1.Gateway, routes []*v1alpha1.Route) {
	lists := []*[]v1alpha1.PolicyRef{&gw.Spec.Policies}
	for _, rt := range routes {
		lists = append(lists, &rt.Spec.Policies)
	}
	types := []v1alpha1.PolicyType{
		v1alpha1.PolicyTypeAuthJWT, v1alpha1.PolicyTypeQuota, v1alpha1.PolicyTypeAuthzIP, v1alpha1.PolicyTypeAuthzGeoIP, v1alpha1.PolicyTypeCORS,
	}
	for i := range g.next(5) {
		name := fmt.Sprintf("m%d", i)
		var mods []func(*v1alpha1.PolicySpec)
		if g.next(3) == 1 {
			mods = append(mods, locked)
		}
		b.policy(name, types[g.next(len(types))], nil, mods...)
		l := lists[g.next(len(lists))]
		*l = append(*l, v1alpha1.PolicyRef{Name: name})
	}
	attached := []string{""}
	for _, l := range lists {
		for _, ref := range *l {
			attached = append(attached, ref.Name)
		}
	}
	for i := range g.next(4) {
		name := fmt.Sprintf("l%d", i)
		if g.next(4) == 1 {
			gw.Spec.Listeners = append(gw.Spec.Listeners, v1alpha1.Listener{Name: name, Protocol: v1alpha1.ListenerProtocolHTTP})
			continue
		}
		devices(gw, name, attached[g.next(len(attached))])
	}
	for _, rt := range routes {
		switch g.next(4) {
		case 1:
			messages(rt, "orders")
		case 2:
			messages(rt)
			for range 1 + g.next(3) {
				rt.Spec.Listeners = append(rt.Spec.Listeners, fmt.Sprintf("l%d", g.next(4)))
			}
		case 3:
			messages(rt)
		default:
		}
	}
}

// genProtocols draws what the protocol rules read, after everything else,
// so an input found for another law keeps the Bundle it had: up to seven
// Policies of the types these rules single out, each added to one list; the
// protocol of each Upstream of us and the descriptors of a grpc one; on
// each Route match.grpc, a supergraph over any of upstreams, and mode:
// aggregate of its composition; whether the clients of each websocket
// Upstream share connections; and, for each Upstream without a protocol,
// whether it is one of a message broker.
func genProtocols(g *gen, b *builder, gw *v1alpha1.Gateway, us []*v1alpha1.Upstream, routes []*v1alpha1.Route, upstreams []string) {
	lists := []*[]v1alpha1.PolicyRef{&gw.Spec.Policies}
	for _, rt := range routes {
		lists = append(lists, &rt.Spec.Policies)
	}
	for _, u := range us {
		lists = append(lists, &u.Spec.Policies)
	}
	types := []v1alpha1.PolicyType{
		v1alpha1.PolicyTypeValidationGraphQL, v1alpha1.PolicyTypeAITokenBudget, v1alpha1.PolicyTypeAIGuardrail,
		v1alpha1.PolicyTypeAISemanticCache, v1alpha1.PolicyTypeAIMCP, v1alpha1.PolicyTypeAuthUpstreamSigV4,
		v1alpha1.PolicyTypeAuthJWTSign, v1alpha1.PolicyTypeTransformResponse,
	}
	for i := range g.next(8) {
		name, typ := fmt.Sprintf("x%d", i), types[g.next(len(types))]
		var mods []func(*v1alpha1.PolicySpec)
		if g.next(3) == 1 {
			mods = append(mods, locked)
		}
		var cfg any
		switch typ {
		case v1alpha1.PolicyTypeAuthUpstreamSigV4:
			cfg = sigV4Cfg([]v1alpha1.SigV4Payload{v1alpha1.SigV4PayloadSigned, v1alpha1.SigV4PayloadUnsigned}[g.next(2)])
		case v1alpha1.PolicyTypeTransformResponse:
			if g.flip() {
				mods = append(mods, func(p *v1alpha1.PolicySpec) { p.When = "response.body.ok" })
			}
		default:
		}
		b.policy(name, typ, cfg, mods...)
		l := lists[g.next(len(lists))]
		*l = append(*l, v1alpha1.PolicyRef{Name: name})
	}
	protocols := []v1alpha1.UpstreamProtocol{
		"", v1alpha1.UpstreamProtocolHTTP, v1alpha1.UpstreamProtocolAI, v1alpha1.UpstreamProtocolAI, v1alpha1.UpstreamProtocolGraphQL,
		v1alpha1.UpstreamProtocolWebSocket, v1alpha1.UpstreamProtocolGRPC, v1alpha1.UpstreamProtocolGRPC,
	}
	for _, u := range us {
		u.Spec.Protocol = protocols[g.next(len(protocols))]
		if u.Spec.Protocol == v1alpha1.UpstreamProtocolGRPC {
			if d := []*v1alpha1.PinnedContent{nil, unaryPin(), streamPin(), imagePin()}[g.next(4)]; d != nil {
				u.Spec.GRPC = &v1alpha1.UpstreamGRPC{Descriptors: d}
			}
		}
	}
	for _, rt := range routes {
		if g.flip() {
			rt.Spec.Match.GRPC = &v1alpha1.GRPCMatch{Service: "shop.Orders"}
		}
		if g.next(4) == 1 {
			rt.Spec.GraphQL = &v1alpha1.RouteGraphQL{Supergraph: &v1alpha1.PinnedContent{File: "supergraph.graphql", Digest: "sha256:0"}}
			for i := range 1 + g.next(3) {
				rt.Spec.GraphQL.Subgraphs = append(rt.Spec.GraphQL.Subgraphs, v1alpha1.RouteSubgraph{
					Name: fmt.Sprintf("g%d", i), Upstream: upstreams[g.next(len(upstreams))],
				})
			}
		}
		if rt.Spec.Composition != nil && g.flip() {
			rt.Spec.Composition.Mode = v1alpha1.CompositionModeAggregate
		}
	}
	for _, u := range us {
		if u.Spec.Protocol == v1alpha1.UpstreamProtocolWebSocket && g.flip() {
			sharing(u)
		}
	}
	for _, u := range us {
		if u.Spec.Protocol == "" {
			u.Spec.Protocol = append([]v1alpha1.UpstreamProtocol{"", ""}, brokerProtocols()...)[g.next(5)]
		}
	}
}

// positionAll gives every Gateway, Route and Upstream of b its own file
// "<kind>/<name>.yaml" and a positioned tree holding its spec.policies
// (entry i at line 10+i, column 7), spec.excludePolicies (entry i at line
// 1000+i) and spec.upstreams (entry i at line 2000+i), as modelEntryAt
// expects of the first two, so every finding stage I raises on a list has a
// location and those that relate a PolicyRef a related one; it returns the
// FileTable.
func positionAll(b *hub.Bundle) *tree.FileTable {
	files := &tree.FileTable{}
	for _, r := range b.Resources() {
		var policies, excludes, upstreams []v1alpha1.PolicyRef
		switch o := r.Object.(type) {
		case *v1alpha1.Gateway:
			policies = o.Spec.Policies
		case *v1alpha1.Upstream:
			policies = o.Spec.Policies
		case *v1alpha1.Route:
			policies, excludes = o.Spec.Policies, o.Spec.ExcludePolicies
			for _, u := range o.Spec.Upstreams {
				upstreams = append(upstreams, v1alpha1.PolicyRef{Name: u.Name})
			}
		default:
			continue
		}
		path := strings.ToLower(string(r.Kind)) + "/" + r.Name + ".yaml"
		id := files.Add(tree.File{Path: path})
		items := func(refs []v1alpha1.PolicyRef, line int32) *tree.Node {
			out := &tree.Node{Kind: tree.KindList, Pos: tree.Pos{File: id, Line: line - 1, Column: 5}}
			for i, ref := range refs {
				p := tree.Pos{File: id, Line: line + int32(i), Column: 7}
				out.Items = append(out.Items, &tree.Node{Kind: tree.KindMap, Pos: p, Members: []tree.Member{
					{Key: "name", KeyPos: p, Value: &tree.Node{Kind: tree.KindString, Text: ref.Name, Pos: p}},
				}})
			}
			return out
		}
		spec := &tree.Node{Kind: tree.KindMap, Pos: tree.Pos{File: id, Line: 4, Column: 3}, Members: []tree.Member{
			{Key: fieldPolicies, Value: items(policies, 10)},
			{Key: fieldExclude, Value: items(excludes, 1000)},
			{Key: fieldUpstreams, Value: items(upstreams, 2000)},
		}}
		r.Tree = &tree.Node{Kind: tree.KindMap, Pos: tree.Pos{File: id, Line: 1, Column: 1}, Members: []tree.Member{{Key: "spec", Value: spec}}}
		r.Source.File = path
	}
	return files
}

// checkInvariants asserts the precedence laws on one result: the chains
// and findings equal those of the reference model (modelOf), which makes
// every law complete as well as sound, and the laws hold in their own
// terms on the chains.
func checkInvariants(t *testing.T, b *hub.Bundle, chains map[string]*hub.Chain, ds diag.List) {
	t.Helper()
	m := modelOf(t, b)
	m.compare(t, chains, ds)
	for name, c := range chains {
		if c.Route != name {
			t.Errorf("chain %q keyed %q", c.Route, name)
		}
		checkPhases(t, name, LegClient, &c.Client, func(p phase.Phase, e hub.Entry) bool {
			return p.ClientLeg() && (e.Scope == phase.ScopeGateway || e.Scope == phase.ScopeRoute)
		})
		// One Policy per slot: on the client leg Gateway and Route entries
		// never share one, and on each Upstream leg no two entries do.
		checkSlots(t, name, LegClient, &c.Client)
		for i := range c.Legs {
			checkPhases(t, name, c.Legs[i].Upstream, &c.Legs[i].Phases, func(p phase.Phase, e hub.Entry) bool {
				return p.UpstreamLeg() && e.Scope == phase.ScopeUpstream
			})
			checkSlots(t, name, c.Legs[i].Upstream, &c.Legs[i].Phases)
		}
		for p := range phase.Count {
			for _, e := range c.Client[p] {
				if e.Scope == phase.ScopeGateway && slices.ContainsFunc(c.Removed, func(r hub.Removed) bool { return r.Policy == e.Policy }) {
					t.Errorf("%s: removed Gateway Policy %s still runs", name, e.Policy)
				}
			}
		}
		// overridable: false is never replaced nor excluded; replaced
		// before excluded before not served before signed in, where only the
		// last can be the Route's own.
		for i, r := range c.Removed {
			keeps := r.Reason == hub.Replaced || r.Reason == hub.Excluded
			if p, ok := b.Policy(r.Policy); !ok || (keeps && p.Spec.Overridable != nil && !*p.Spec.Overridable) {
				t.Errorf("%s: removed %s, which is not overridable", name, r.Policy)
			}
			if i > 0 && (c.Removed[i-1].Reason > r.Reason || c.Removed[i-1].Own) {
				t.Errorf("%s: Removed out of order: %+v", name, c.Removed)
			}
			if (r.Reason == hub.Replaced) != (r.By != "") || (r.Reason == hub.NotServed) != (r.Protocol != "") || r.Own && r.Reason != hub.SignedIn {
				t.Errorf("%s: removal %+v", name, r)
			}
		}
		// Nobody gets the answer to a message.
		res, _ := b.Get(hub.ID{Kind: v1alpha1.KindRoute, Name: name})
		if rt, _ := hub.Object[v1alpha1.Route](res); rt.Spec.Match.Topic != "" && len(c.Client[phase.OnResponse])+len(c.Client[phase.OnChunk]) > 0 {
			t.Errorf("%s takes messages and runs %d Policies in onResponse, %d in onChunk", name, len(c.Client[phase.OnResponse]), len(c.Client[phase.OnChunk]))
		}
		rows := mustNew(t, nil, Options{}).Rows(c, b)
		want := len(c.Removed)
		for p := range phase.Count {
			want += len(c.Client[p])
			for _, l := range c.Legs {
				want += len(l.Phases[p])
			}
		}
		if len(rows) != want {
			t.Errorf("%s: %d rows, want %d", name, len(rows), want)
		}
	}
}

// checkSlots asserts one Policy per slot on one leg: entries that share a
// slot are one entry (one scope and position) listed in several Phases.
func checkSlots(t *testing.T, route, leg string, phases *[phase.Count][]hub.Entry) {
	t.Helper()
	slotOf := map[string]hub.Entry{}
	for p := range phase.Count {
		for _, e := range phases[p] {
			if prev, ok := slotOf[e.Slot]; ok && (prev.Scope != e.Scope || prev.Position != e.Position) {
				t.Errorf("%s/%s: %s and %s share slot %q", route, leg, prev.Policy, e.Policy, e.Slot)
			}
			slotOf[e.Slot] = e
		}
	}
}

// compareEntries orders entries by Filter class, scope, then position
// (foundation pack 8.12 rule 5), the request order checkPhases expects.
func compareEntries(a, b hub.Entry) int {
	return cmp.Or(cmp.Compare(a.Class, b.Class), cmp.Compare(a.Scope, b.Scope), cmp.Compare(a.Position, b.Position))
}

// checkPhases asserts per-Phase membership, leg and order rules.
func checkPhases(t *testing.T, route, leg string, phases *[phase.Count][]hub.Entry, allowed func(phase.Phase, hub.Entry) bool) {
	t.Helper()
	for p := range phase.Count {
		l := phases[p]
		for i, e := range l {
			if !e.Phases.Has(p) || !allowed(p, e) {
				t.Errorf("%s/%s: %s in %s at scope %s", route, leg, e.Policy, p, e.Scope)
			}
			if i == 0 {
				continue
			}
			c := compareEntries(l[i-1], e)
			if (p.IsResponse() && c <= 0) || (!p.IsResponse() && c >= 0) {
				t.Errorf("%s/%s %s: %s before %s breaks class, scope, position order", route, leg, p, l[i-1].Policy, e.Policy)
			}
		}
	}
}

// FuzzPrecedenceInvariants is the precedence property of TQ
// "Required properties": for random attachments, one Policy per slot per
// scope on the client leg and on every Upstream leg, overridable: false
// never replaced nor excluded (RZ-CFG-019 instead), a Gateway Policy of a
// type that reads one protocol only where the Route serves it, order by
// class, scope and position, response Phases reversed, onLog in request
// order, legs in leg order, no response Phase and no Policy by which a device
// signs in on a Route that takes messages, a result independent of the worker
// count and of yields, a capped run keeping the first findings in order, and the same
// laws with every slot made long and full of control characters, with
// bounded messages and one table line per row (checkLongSlots). Every law
// is checked for completeness as well as soundness against the reference
// model: each RZ-CFG-018, RZ-CFG-019 (one per excludePolicies entry naming
// an attached overridable: false Gateway Policy and one per valid Route
// entry in its slot), RZ-CFG-020, RZ-CFG-029, RZ-CFG-038 and RZ-CFG-064,
// and each RZ-CFG-005 of a composition, it predicts is raised exactly as
// often and no other finding is, and every chain, leg and removal is the
// one it predicts.
func FuzzPrecedenceInvariants(f *testing.F) {
	for _, seed := range fuzzSeeds(f) {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		b := genBundle(data)
		r := mustNew(t, nil, oracles())
		chains, ds, err := r.Run(t.Context(), b, nil, 1)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		checkInvariants(t, b, chains, ds)
		checkLongSlots(t, r, b, ds)
		chains4, ds4, err := r.Run(t.Context(), b, nil, 4)
		if err != nil || !reflect.DeepEqual(chains, chains4) || !reflect.DeepEqual(ds, ds4) {
			t.Errorf("workers 4 differ from workers 1 (%v)", err)
		}
		// The same Bundle with every list positioned: the model holds,
		// related locations included, on 1 and 4 workers.
		pb := genBundle(data)
		files := positionAll(pb)
		for _, workers := range []int{1, 4} {
			pc, pds, err := r.Run(t.Context(), pb, files, workers)
			if err != nil {
				t.Fatalf("positioned Run: %v", err)
			}
			checkInvariants(t, pb, pc, pds)
		}
		// The cap keeps the first findings in order, and yields
		// never change the result.
		clock := &stepClock{step: time.Microsecond}
		o := oracles()
		o.MaxDiagnostics, o.Now, o.YieldAfter = 2, clock.now, time.Microsecond
		capped := mustNew(t, nil, o)
		for _, workers := range []int{1, 4} {
			cc, dc, err := capped.Run(t.Context(), b, nil, workers)
			if err != nil || !reflect.DeepEqual(cc, chains) || !reflect.DeepEqual(dc, ds[:min(len(ds), 3)]) {
				t.Errorf("workers %d with cap 2 and yields: %v\n%s\nwant the first 3 of\n%s", workers, err, diagText(t, dc), diagText(t, ds))
			}
		}
	})
}

// longSlotOf returns s with a tail of control characters and 200 bytes, so
// the slot quoted whole would break a table row and pass every message
// bound; it is injective, so it keeps which slots are equal.
func longSlotOf(s string) string { return s + "\n\t\x1b[2J" + strings.Repeat("y", 200) }

// relabel returns a copy of b whose Policies have the slot longSlotOf
// theirs (registry defaults included: genBundle's Policies are
// materialized), but for the slot auth, which the rule on the Policies of a
// message names.
func relabel(b *hub.Bundle) *hub.Bundle {
	var rs []*hub.Resource
	for _, r := range b.Resources() {
		if p, ok := object[v1alpha1.Policy](r); ok && p.Spec.Slot != authSlot {
			cp, cr := *p, *r
			cp.Spec.Slot = longSlotOf(p.Spec.Slot)
			cr.Object = &cp
			r = &cr
		}
		rs = append(rs, r)
	}
	return hub.NewBundle(rs)
}

// checkLongSlots is the metamorphic law of long slots: giving every Policy
// a long slot with control characters, equality kept, changes no law (the
// reference model holds on the relabeled Bundle and its findings are those
// of b, by code, resource and path), every message stays under 200 bytes,
// and the render --effective table of every chain has one line per row.
func checkLongSlots(t *testing.T, r *Resolver, b *hub.Bundle, ds diag.List) {
	t.Helper()
	lb := relabel(b)
	lc, lds, err := r.Run(t.Context(), lb, nil, 1)
	if err != nil {
		t.Fatalf("Run with long slots: %v", err)
	}
	checkInvariants(t, lb, lc, lds)
	key := func(ds diag.List) []string {
		var out []string
		for _, d := range ds {
			out = append(out, d.Code+" "+d.Resource.Kind+"/"+d.Resource.Name+" "+d.Path.String())
			if len(d.Message) > 200 {
				t.Errorf("%s message of %d bytes", d.Code, len(d.Message))
			}
		}
		slices.Sort(out)
		return out
	}
	if got, want := key(lds), key(ds); !slices.Equal(got, want) {
		t.Errorf("long slots changed the findings:\n got %q\nwant %q", got, want)
	}
	for _, name := range slices.Sorted(maps.Keys(lc)) {
		rows := r.Rows(lc[name], lb)
		if text := table(t, rows); strings.Count(text, "\n") != len(rows)+1 {
			t.Errorf("%s: table of %d rows has %d lines:\n%s", name, len(rows), strings.Count(text, "\n"), text)
		}
	}
}

// fuzzSeeds is the seed corpus of FuzzPrecedenceInvariants, which plain go
// test runs: fixed patterns, 24 spread inputs, and inputs found by search
// for the laws the others miss (TestFuzzSeedsCoverLaws keeps every law
// covered when genBundle changes).
func fuzzSeeds(tb testing.TB) [][]byte {
	tb.Helper()
	seeds := [][]byte{
		{},
		{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20},
		[]byte("precedence laws: slots, overridable, order"),
		bytes.Repeat([]byte{9}, 59),
	}
	for i := range 24 {
		seed := make([]byte, 160)
		for j := range seed {
			seed[j] = byte((i*131 + j*j*7 + j) % 251)
		}
		seeds = append(seeds, seed)
	}
	for _, h := range []string{
		// Legs with two or more entries in onUpstreamRequest and
		// onUpstreamResponseHeaders. (It also names one Upstream Policy
		// twice in one list, a duplicate stage I leaves to stage G.)
		"13c5f9b7687e6f0b64cd8f0de82f2127e24a94dfc4d4c4038c8a808149fb6a7779056bc6644e1dba781ff8c9f9f37caf3bc176d4ebdd5d7063d1a7be11a8664f74e847546b5364fd9271d2722301915eb445a1e426b5e465ac0b658a78695f65",
		// A cache Policy whose chain runs only a plugin auth Policy in
		// onRequestBody (RZ-CFG-038 from that Policy alone), and a client
		// onChunk with two or more entries.
		"61053b92e5f7b1bc3cdd301a28650dfbcf66d0f6114e4ca81f7e6fe14825ae1d8dc8dc5ef19188453de62b12d52663a520020c3fcf926ee24505749609d5e7dc07430f274086bb356f50c99160567f5535f2edfa7a71acc9b1e733ff703b358b",
		// Legs with two or more entries in onUpstreamResponseBody and in
		// onChunk.
		"0147eee4b0632b05aecf856617d1fb9e389fc22ddaa27a75eebe0e1216e16a57b224dcc715f319182c7d550eecb44fbd471bff78deb430e493f0665275549e0bdb4c130eed40b85654214adfe8495ea5dd8d5c46c94bd65e38af0766b2154cbd",
		// A client onRoute with two or more entries.
		"3014a8e25c27a6e792a434801ba7e639334beeeaa84ca78ff00c8fa8cdd1b7e026fbf0211bb92408a0135d5f20118a9578483defd3c8b220c30630dac8b70d53375eac96a7ce75a578d554d304e66855bad188fac732ae41a4825302f33c7d13",
		// Two Routes removing different Gateway Policies from one client
		// Phase in which they run no Policy of their own (two removal-only
		// slices that must not be shared).
		"60dce830ea19a56be2fc0eeffaea62fab64dfc5b802e6be18baaccb0f6c63400fa93d61a21932391eed980c50f79eb30e4146a7468243296e52f5f4f93edd7c78f84758075165f7a94090e7907291c04c3cc939a7e2977f8bcc558f57ff22ce6",
		// Gateway and Route Policies on a session, Route Policies and those
		// of an Upstream on a gRPC stream, and descriptors that do not prove
		// its methods unary.
		"be48569414282557d76e58cf2b50fc474bd6f582e5918ec5f5f45b4bcdf393549ff836031a9b7d5c0e86461913ad8904ab3baff62bf5820a42ad77f71dc0e2889b2b925b98994b491aae320ee6457fc5d85006bc4229e27419d368faa37d655e5d52d1f55e1b0220773658fe8576ba10de75f51dad601203a60515341fb6ea657ca1af7cc55fc6698ac1dbdd33092f46ff4e16d5afe78e3387f9c458a9d8e49b320fdfbc6dd4b4048457a27c59ced794",
		// A Gateway Policy a composition with an ai step cannot run, one on
		// a gRPC stream, and a cache Policy whose chain runs only an authz
		// Policy in onRequestBody.
		"8cdf562b5df37b62f248075a9b43d779610b3dcc68423905d6db41699e3c7b55228d55e2ddd7ed6fcea33d0b8e7e697201e423fe82c8f372f23bdc46d4ec72c7e291d73c0eb647839c5f238e5044baeb7e9cd33b04ecb7c51d04b6cb117cc02e70573c00aef831a55419da47a67b947eda63ece75af36f86a8df82636b46fe82817588a68e20fd71a8c9445b45ab732b6ba9e3a4508718df978f6bb5e57c4f813823a6fd9dccb04952c797f2d86f8cea",
		// Two distinct Upstream Policies in one slot, both running on a leg
		// a Route reaches (RZ-CFG-018 with the first entry related, and
		// one Policy per slot on that leg).
		"8fba7119f58e990a7e9ec76efa65294b7387707422541aa6dde0fd80192b1543b5724a7e1cec8770803dc3528c89de89a20721b3229ce97a6c4a80437341b3e6f10eecd58c0b03d78aa94446e2d1b62ba774fca1d867ef6ea8ebe4fb66061264d253754321335df1a001ed2c16e6c5ee9b1e8c3bdda66d9b42a4a90644642804f6f386c9e2438fee07a3e431772bd52eb2b5ecf5b239abbc21355faf1078066e",
		// A Policy that runs in onChunk on an Upstream whose clients share
		// connections, which is a finding, and one on an Upstream whose
		// clients have connections of their own, which is none.
		"d60fbabe1db23c2bc6dc04bffe57e3febf720f8982d4b0c901599e007d2a937402500ea1a3215f34bfc4adf0495615bc0f12a0dee5fd23875b9a969b3ffd3f7660cd4b1b4f2081fdfd3ef8e9233707e96a0dcf326e9ae88b97995595bb535591883a41ab354f04b0c5d3687d30f6e9897d367f5c48bb774addf0e4667f17caadbd9c55a3aba6d20ce63b9b5c938105f901",
		"ff56a92ad0b667b2618c490af9ad8cd314de9e647f0601ea6e113906e15e3fdd1645285071aaad82682f66ec7d617d337a6a2e297409887e659331eb63763ff1f4c2b536a51b7f392781a2caf6f68804493708bcedb4b8539f2813b03276fc02c4039cc056993f7656866bd3c025401e47c894787aea7b340ef91a",
		// A transform.request that reads no body on a Route whose requests
		// are sessions, which is no finding.
		"67b39092699249c559370de580ab8b48ade7c82b1a964926833410512ab1ca343b1be4a4b501babf5e6fc3b5bb4a843e74951c25c684c57b5ca03db48e0dd2c2eb21d1e2665ab77c748994aefee6aa0b9161ce51353a",
		// A Gateway Policy that reads the response body whole on a Route that
		// publishes to a message broker.
		"a154df314b4860468f7d26aa018cd26123912c48d0d20dcdf05343b6babdd6c84b9f682c33bf62227801a9cb5fba9d53c45b4b77264ccd3ec970c302a4dfcbcbc1136ea263ec6bef51bb125068ea456ebb66264bbc2984632bd668d6aa9f370fa39906c63e8ff8ae0b0663cc00291712a2d2732a88cb586c822053c8fa12",
		// A Route for the messages of an event source with a Policy that needs
		// the address of a client, one for those of devices that attaches the
		// Policy by which they sign in, and a gRPC stream that the Policy of an
		// Upstream cannot run.
		"834f164c47f6c9ffdbe0d3de3850c5340252407ccf4268455ea487357e310907203d3ace2dc98c90f4d479175a94e8b57224ce1bf7b72d1ae05dd6c2e63a6317c762a226defaa85b98f9366309a76a3cb1a04f29e9d8cb332ac5d48d0d0fd34bb8e0093ce422df981e307bcbe7353e00ca09544127348cccbadbe41d6e8bc27f6ff77af9148f134c6584cbf29280ec524e34e45699e49fba55d22489",
		// Routes for the messages of devices without the Gateway's Policy that
		// has signed them in, which no Route can exclude, one with a second
		// sign-in, and one with a Policy that a listener names and that signs
		// nobody in.
		"67d4fa9ff1904743b31b42b62f6c5227571d9e8eb962b9b37e97efa0fc7b4f07c09772d3571313ab610ade7fa9a12caac520f4be65e0702e28545c193e131daabb0e0bee7e1d8f5da20d254fee77cced098b6ddaf2fcc5b94dda3813bd9ff6d61e2cab7738d9462aa758d3eb8339477bb3b721eb42c2b0414c53d6aee6",
		// The longest message about a sign-in, of a Policy whose own slot is long.
		hex.EncodeToString([]byte("000000000000000000000000000\"000020000200000000Z00000000000020000210100200A00000101017001002020000000000000")),
		// A Route Policy that no gRPC stream can run, and descriptors that
		// prove the methods of another Route unary.
		"201190a0c743fc7f1bfa06e77393bef9ef6d0e8e3c2c79229194e58fdb7045d7a262fb77c7416cd00de557eb2c4b9d55e7ecd424c70dfdcc29e8c633eb0b1d671a2493f3ce96181d6d78f80b504fb19e56367a60864eb33b5d361f77c6866f97ebf7d01eabd78711d078d11f3145587fed56b84c8ae3f962ad",
	} {
		seed, err := hex.DecodeString(h)
		if err != nil {
			tb.Fatal(err)
		}
		seeds = append(seeds, seed)
	}
	return seeds
}

// lawsOf names the precedence laws and input shapes one generated Bundle
// exercises.
func lawsOf(t *testing.T, b *hub.Bundle, chains map[string]*hub.Chain, ds diag.List) map[string]bool {
	t.Helper()
	got := map[string]bool{}
	reg := registry.New()
	for _, d := range ds {
		got[d.Code+" at "+d.Resource.Kind+" "+d.Path[1].Name] = true
		if d.Code == CodeSlot && len(d.Related) > 0 {
			got["RZ-CFG-018 with the first entry related at "+d.Resource.Kind] = true
		}
		if d.Code == CodeProtocol && strings.Contains(d.Message, "needs onChunk") {
			got["064: messages on a shared connection"] = true
		}
		if d.Code == CodeProtocol && d.Resource.Kind == string(v1alpha1.KindUpstream) {
			for law, part := range map[string]string{"064: a signature for HTTP at a broker": "signs HTTP requests", "064: a body at a broker": "onUpstreamResponseBody, which no message"} {
				if strings.Contains(d.Message, part) {
					got[law] = true
				}
			}
		}
		// RZ-CFG-018 on an Upstream that a Route reaches, for a Policy
		// that would run there: the leg must still hold one per slot.
		if d.Code != CodeSlot || d.Resource.Kind != string(v1alpha1.KindUpstream) {
			continue
		}
		res, _ := b.Get(hub.ID{Kind: v1alpha1.KindPolicy, Name: d.Path[2].Key})
		p, _ := hub.Object[v1alpha1.Policy](res)
		var pluginPhases []v1alpha1.Phase
		if pl, ok := b.Plugin(p.Spec.Plugin); ok {
			pluginPhases = pl.Spec.Phases
		}
		set, err := reg.Phases(registry.Attachment{Policy: p, Config: res.Config, Scope: phase.ScopeUpstream, PluginPhases: pluginPhases}, bodyOracle{})
		if err != nil || set == 0 {
			continue
		}
		for _, c := range chains {
			if slices.ContainsFunc(c.Legs, func(l hub.Leg) bool { return l.Upstream == d.Resource.Name }) {
				got["RZ-CFG-018 on a reached Upstream leg"] = true
			}
		}
	}
	for _, res := range b.Resources() {
		var refs, excludes []v1alpha1.PolicyRef
		switch o := res.Object.(type) {
		case *v1alpha1.Gateway:
			refs = o.Spec.Policies
		case *v1alpha1.Upstream:
			refs = o.Spec.Policies
		case *v1alpha1.Route:
			refs, excludes = o.Spec.Policies, o.Spec.ExcludePolicies
		default:
		}
		seen := map[string]bool{}
		for _, ref := range refs {
			p, ok := b.Policy(ref.Name)
			if !ok {
				got["attachment: missing Policy"] = true
			} else if _, ok := b.Plugin(p.Spec.Plugin); p.Spec.Type == v1alpha1.PolicyTypePlugin && !ok {
				got["attachment: missing Plugin"] = true
			} else if seen[ref.Name] {
				// One Policy named twice in one list (stage G's
				// RZ-CFG-005), which raises no stage I finding.
				got["attachment: repeated name in "+string(res.Kind)+" policies"] = true
			}
			seen[ref.Name] = true
		}
		exSeen := map[string]bool{}
		for _, ex := range excludes {
			if p, ok := b.Policy(ex.Name); ok && exSeen[ex.Name] && p.Spec.Overridable != nil && !*p.Spec.Overridable && b.Gateway() != nil &&
				slices.ContainsFunc(b.Gateway().Spec.Policies, func(r v1alpha1.PolicyRef) bool { return r.Name == ex.Name }) {
				got["exclusion: repeated name of a locked Gateway Policy"] = true
			}
			exSeen[ex.Name] = true
		}
	}
	for law := range removalOnlyLaws(t, b, chains) {
		got[law] = true
	}
	for name, c := range chains {
		res, _ := b.Get(hub.ID{Kind: v1alpha1.KindRoute, Name: name})
		rt, _ := hub.Object[v1alpha1.Route](res)
		for _, r := range c.Removed {
			law := map[hub.RemovalReason]string{
				hub.Replaced: "removed: replaced", hub.Excluded: "removed: excluded", hub.NotServed: "removed: not served", hub.SignedIn: "removed: signed in",
			}[r.Reason]
			if r.Own {
				law += " by a Policy of the Route"
			}
			got[law] = true
			if p, ok := b.Policy(r.Policy); ok && p.Spec.Overridable != nil && !*p.Spec.Overridable {
				got[law+" though locked"] = true
			}
		}
		for law := range protocolLaws(b, rt, c, ds) {
			got[law] = true
		}
		var names []string
		for _, u := range rt.Spec.Upstreams {
			names = append(names, u.Name)
			if _, ok := b.Get(hub.ID{Kind: v1alpha1.KindUpstream, Name: u.Name}); !ok {
				got["leg: missing Upstream"] = true
			}
		}
		if len(c.Legs) >= 2 && !slices.IsSorted(names) {
			got["leg: unsorted spec.upstreams"] = true
		}
		if len(c.Legs) > len(slices.Compact(slices.Sorted(slices.Values(names)))) {
			switch {
			case !modelSupergraph(rt):
				got["leg: composition step"] = true
			case rt.Spec.Composition == nil:
				got["leg: subgraph"] = true
			default:
			}
		}
		// The cache guardrail with exactly one kind of bypassed Policy, so
		// each kind alone must raise RZ-CFG-038.
		if slices.ContainsFunc(c.Client[phase.OnRequestHeaders], func(e hub.Entry) bool { return e.Type == v1alpha1.PolicyTypeCache }) {
			kinds := map[string]bool{}
			for _, x := range c.Client[phase.OnRequestBody] {
				switch {
				case x.Class == phase.ClassAuthz, x.Class == phase.ClassValidation:
					kinds[x.Class.String()] = true
				case x.Class == phase.ClassAuth && x.Type == v1alpha1.PolicyTypePlugin:
					kinds["auth plugin"] = true
				default:
				}
			}
			if len(kinds) == 1 {
				for k := range kinds {
					got["038 only beside "+k] = true
				}
			}
		}
		for p := range phase.Count {
			for _, e := range c.Client[p] {
				if e.Scope == phase.ScopeGateway && !e.Overridable {
					got["chain: locked Gateway Policy runs"] = true
				}
			}
			if len(c.Client[p]) >= 2 {
				got[orderLaw("client", p)] = true
			}
			for _, l := range c.Legs {
				if len(l.Phases[p]) >= 2 {
					got[orderLaw("leg", p)] = true
				}
				if up, ok := modelUpstream(b, l.Upstream); ok && p == phase.OnChunk && len(l.Phases[p]) > 0 &&
					up.Spec.Protocol == v1alpha1.UpstreamProtocolWebSocket && !shares(up) {
					got["leg: messages on a WebSocket connection of one client"] = true
				}
			}
		}
	}
	return got
}

// messageReasons names, by what the message of its finding says, each reason why
// a Route that takes messages cannot run a Policy.
func messageReasons() map[string]string {
	return map[string]string{ //nolint:gosec // G101: parts of messages, no credentials.
		"answers MCP clients":               "064: an MCP server for messages",
		"answers browsers":                  "064: cors for messages",
		"cache, and nobody":                 "064: a cache for messages",
		"needs the credential of a client":  "064: a credential for the messages of an event source",
		"has signed in by Policy":           "064: a second sign-in of a device",
		"all listeners of the Route name":   "064: a sign-in that not every listener has",
		"needs the Consumer":                "064: a Consumer for the messages of an event source",
		"needs the address":                 "064: an address for the messages of an event source",
		"runs for responses alone, and nob": "064: responses alone for messages",
	}
}

// protocolLaws names the protocol rules that the Route rt of chain c
// exercises: why each of its findings is one, the shapes that must stay
// silent, and a Gateway Policy that joins for the protocol it reads.
func protocolLaws(b *hub.Bundle, rt *v1alpha1.Route, c *hub.Chain, ds diag.List) map[string]bool {
	got := map[string]bool{}
	reg := registry.New()
	protocols, all := modelServes(b, rt)
	session, grpc := modelStream(b, rt)
	messages, consumes, _ := modelMessages(b, rt)
	kind := "message to a broker"
	switch {
	case consumes:
		kind = "message of an event source"
	case messages:
		kind = "message of a device"
	case session:
		kind = "session"
	case grpc:
		kind = "gRPC stream"
	default:
	}
	for _, d := range ds {
		if d.Code != CodeProtocol || d.Resource.Kind != string(v1alpha1.KindRoute) || d.Resource.Name != c.Route || d.Path[1].Name == fieldUpstreams {
			continue
		}
		p, _ := b.Policy(d.Path[2].Key)
		if e, _ := reg.Lookup(p.Spec.Type); e.Protocol != "" && !protocols[e.Protocol] {
			got["064: another protocol"] = true
			continue
		}
		got["064: "+kind+" at "+d.Path[1].Name] = true
		for part, law := range messageReasons() {
			if messages && strings.Contains(d.Message, part) {
				got[law] = true
			}
		}
	}
	for p := range phase.Count {
		if messages && slices.ContainsFunc(c.Client[p], func(e hub.Entry) bool { return e.Phases&responsePhases() != 0 }) {
			got["chain: a Policy for messages without its response Phases"] = true
		}
		if messages && !consumes && b.Gateway() != nil && slices.ContainsFunc(c.Client[p], func(e hub.Entry) bool {
			en, _ := reg.Lookup(e.Type)
			return en.Slot != authSlot && slices.ContainsFunc(b.Gateway().Spec.Listeners, func(l v1alpha1.Listener) bool {
				return l.MQTT != nil && l.MQTT.Authentication == e.Policy && (len(rt.Spec.Listeners) == 0 || slices.Contains(rt.Spec.Listeners, l.Name))
			})
		}) {
			got["chain: a Policy that a listener names and that signs nobody in"] = true
		}
	}
	for _, u := range rt.Spec.Upstreams {
		up, ok := modelUpstream(b, u.Name)
		if !ok || rt.Spec.Match.GRPC == nil || messages || session || up.Spec.GRPC == nil || up.Spec.GRPC.Descriptors == nil {
			continue
		}
		got["gRPC: descriptors "+cmp.Or(up.Spec.GRPC.Descriptors.File, "not at hand")] = true
	}
	for _, e := range c.Client[phase.OnRequestBody] {
		if session && e.Type == v1alpha1.PolicyTypeTransformRequest && !slices.ContainsFunc(ds, func(d diag.Diagnostic) bool {
			return d.Code == CodeProtocol && d.Resource.Kind == string(v1alpha1.KindRoute) && d.Resource.Name == c.Route && d.Path[2].Key == e.Policy
		}) {
			got["chain: a transform on the upgrade of a session"] = true
		}
	}
	if modelPublishes(b, rt) && !messages && !session && !grpc && len(c.Client[phase.OnRequestBody]) > 0 {
		got["chain: a request body on the way to a broker"] = true
	}
	for p := range phase.Count {
		for _, e := range c.Client[p] {
			en, _ := reg.Lookup(e.Type)
			switch {
			case en.Protocol == "":
			case e.Scope == phase.ScopeGateway:
				got["chain: Gateway Policy joins for its protocol"] = true
			case !protocols[en.Protocol] && !all:
				got["chain: Route Policy beside a missing Upstream"] = true
			default:
			}
		}
	}
	return got
}

// removalOnlyLaws names the removal-only client Phases of chains that
// two Routes have in common (a Phase where some Gateway Policy was
// removed and no Route Policy runs), which Resolve shares through its
// memo: two Routes removing the same Gateway Policies from one Phase, and
// two removing different ones, so the reference model checks that the
// memo neither splits equal content nor merges different content.
func removalOnlyLaws(t *testing.T, b *hub.Bundle, chains map[string]*hub.Chain) map[string]bool {
	t.Helper()
	reg := registry.New()
	gatewayPhases := func(name string) phase.Set {
		res, ok := b.Get(hub.ID{Kind: v1alpha1.KindPolicy, Name: name})
		if !ok {
			return 0
		}
		p, _ := hub.Object[v1alpha1.Policy](res)
		var pluginPhases []v1alpha1.Phase
		if pl, ok := b.Plugin(p.Spec.Plugin); ok {
			pluginPhases = pl.Spec.Phases
		}
		set, err := reg.Phases(registry.Attachment{Policy: p, Config: res.Config, Scope: phase.ScopeGateway, PluginPhases: pluginPhases}, bodyOracle{})
		if err != nil {
			return 0
		}
		return set
	}
	got := map[string]bool{}
	byPhase := map[phase.Phase][]string{}
	for _, name := range slices.Sorted(maps.Keys(chains)) {
		c := chains[name]
		for p := range phase.Count {
			if slices.ContainsFunc(c.Client[p], func(e hub.Entry) bool { return e.Scope == phase.ScopeRoute }) {
				continue
			}
			var key []string
			for _, r := range c.Removed {
				if gatewayPhases(r.Policy).Has(p) {
					key = append(key, r.Policy)
				}
			}
			if len(key) > 0 {
				byPhase[p] = append(byPhase[p], strings.Join(key, ","))
			}
		}
	}
	for _, keys := range byPhase {
		for i := range keys {
			for j := range i {
				if keys[i] == keys[j] {
					got["shared: equal removals in one Phase of two Routes"] = true
				} else {
					got["shared: different removals in one Phase of two Routes"] = true
				}
			}
		}
	}
	return got
}

// orderLaw names the law that a Phase of a leg kind ("client" or "leg")
// holds two or more entries, so its order rule is checked.
func orderLaw(kind string, p phase.Phase) string {
	return "order: two or more in " + kind + " " + p.String()
}

// TestFuzzSeedsCoverLaws checks that the seed corpus alone, which every go
// test run checks, exercises every finding at every scope it applies to,
// each reason of a protocol finding and the shapes that must raise none, those of
// messages included, every removal reason, every leg order input, both sharing outcomes of a
// removal-only client Phase, and the order rule of every
// Phase on each leg kind it runs on (two or more entries in it: the
// client Phases onRequestHeaders, onRequestBody, onRoute, onResponse,
// onLog and onChunk, and the leg Phases onUpstreamRequest,
// onUpstreamResponseHeaders, onUpstreamResponseBody and onChunk), so the
// completeness checks of FuzzPrecedenceInvariants run without -fuzz.
func TestFuzzSeedsCoverLaws(t *testing.T) {
	covered := map[string]bool{}
	for _, seed := range fuzzSeeds(t) {
		b := genBundle(seed)
		chains, ds, err := mustNew(t, nil, oracles()).Run(t.Context(), b, nil, 1)
		if err != nil {
			t.Fatal(err)
		}
		for law := range lawsOf(t, b, chains, ds) {
			covered[law] = true
		}
		pb := genBundle(seed)
		files := positionAll(pb)
		pc, pds, err := mustNew(t, nil, oracles()).Run(t.Context(), pb, files, 1)
		if err != nil {
			t.Fatal(err)
		}
		for law := range lawsOf(t, pb, pc, pds) {
			covered[law] = true
		}
	}
	laws := []string{
		"RZ-CFG-018 at Gateway policies", "RZ-CFG-018 at Route policies", "RZ-CFG-018 at Upstream policies",
		"RZ-CFG-018 on a reached Upstream leg",
		"RZ-CFG-019 at Route excludePolicies", "RZ-CFG-019 at Route policies",
		"RZ-CFG-020 at Gateway policies", "RZ-CFG-020 at Route policies", "RZ-CFG-020 at Upstream policies",
		"RZ-CFG-029 at Policy failureMode", "RZ-CFG-038 at Route policies",
		"038 only beside authz", "038 only beside validation", "038 only beside auth plugin",
		"removed: replaced", "removed: excluded",
		"leg: missing Upstream", "leg: unsorted spec.upstreams", "leg: composition step",
		"chain: locked Gateway Policy runs", "attachment: missing Policy", "attachment: missing Plugin",
		"shared: equal removals in one Phase of two Routes", "shared: different removals in one Phase of two Routes",
		"RZ-CFG-018 with the first entry related at Gateway", "RZ-CFG-018 with the first entry related at Route",
		"RZ-CFG-018 with the first entry related at Upstream",
		"attachment: repeated name in Gateway policies", "attachment: repeated name in Route policies",
		"attachment: repeated name in Upstream policies", "exclusion: repeated name of a locked Gateway Policy",
		"RZ-CFG-064 at Upstream policies", "RZ-CFG-064 at Route upstreams",
		"RZ-CFG-005 at Route policies", "RZ-CFG-005 at Route excludePolicies",
		"064: another protocol", "064: session at policies", "064: session at excludePolicies",
		"064: gRPC stream at policies", "064: gRPC stream at excludePolicies",
		"gRPC: descriptors unary.binpb", "gRPC: descriptors stream.binpb", "gRPC: descriptors not at hand",
		"removed: not served", "removed: not served though locked",
		"chain: Gateway Policy joins for its protocol", "chain: Route Policy beside a missing Upstream",
		"leg: subgraph", "064: messages on a shared connection", "leg: messages on a WebSocket connection of one client",
		"chain: a transform on the upgrade of a session",
		"064: message to a broker at policies", "064: message to a broker at excludePolicies", "064: a signature for HTTP at a broker",
		"064: a body at a broker", "chain: a request body on the way to a broker",
		"064: message of a device at policies", "064: message of a device at excludePolicies",
		"064: message of an event source at policies", "064: message of an event source at excludePolicies",
		"removed: signed in", "removed: signed in though locked", "removed: signed in by a Policy of the Route",
		"chain: a Policy for messages without its response Phases", "chain: a Policy that a listener names and that signs nobody in",
	}
	laws = slices.AppendSeq(laws, maps.Values(messageReasons()))
	for p := range phase.Count {
		if p.ClientLeg() {
			laws = append(laws, orderLaw("client", p))
		}
		if p.UpstreamLeg() {
			laws = append(laws, orderLaw("leg", p))
		}
	}
	if len(laws) != 84 {
		t.Errorf("%d laws, want 84 (22 findings and inputs, 2 sharing, 3 related locations, 4 repeated names, 25 of protocols, 18 of messages, 6 client and 4 leg order laws)", len(laws))
	}
	for _, law := range laws {
		if !covered[law] {
			t.Errorf("no seed exercises %q", law)
		}
	}
}
