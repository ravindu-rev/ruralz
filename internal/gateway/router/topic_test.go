// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package router

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// topics is a compiled Router for topics and the names of its Routes by index.
type topics struct {
	r     *Topics
	sep   byte
	names []string
}

// newTopics compiles specs for topics whose levels sep separates.
func newTopics(tb testing.TB, sep byte, specs ...spec) *topics {
	tb.Helper()
	r, err := CompileTopics(sep, compileSpecs(tb, specs))
	if err != nil {
		tb.Fatalf("CompileTopics: %v", err)
	}
	f := &topics{r: r, sep: sep}
	for _, s := range specs {
		f.names = append(f.names, s.name)
	}
	return f
}

// topic returns the criteria of a Route with match.topic t alone.
func topic(t string) v1alpha1.RouteMatch { return v1alpha1.RouteMatch{Topic: t} }

// match runs Match for a message of topic with header h.
func (f *topics) match(tb testing.TB, topic string, h http.Header) got {
	tb.Helper()
	path, err := routematch.TopicPath(topic, f.sep)
	if err != nil {
		tb.Fatalf("TopicPath(%q): %v", topic, err)
	}
	q := matchRequest(http.MethodPost, "", path, h)
	res := f.r.Match(q, make([]expr.Param, 0, f.r.MaxParams()))
	if !slices.Equal(q.Vars.Request.PathParams, res.Params) {
		tb.Errorf("%s: request.pathParams = %v after Match, want the result's %v", topic, q.Vars.Request.PathParams, res.Params)
	}
	if res.Undecided || res.Err != nil && res.Route != -1 {
		tb.Errorf("%s: Match = %+v", topic, res)
	}
	g := got{params: res.Params, err: res.Err, code: errCode(res.Err)}
	if res.Route >= 0 {
		g.route = f.names[res.Route]
	}
	return g
}

// expect checks that a message of topic reaches route with params, "" for none.
func (f *topics) expect(tb testing.TB, topic, route string, params ...expr.Param) {
	tb.Helper()
	g := f.match(tb, topic, nil)
	if g.err != nil || g.route != route || !slices.Equal(g.params, params) && len(g.params)+len(params) > 0 {
		tb.Errorf("%q = %q %v (%v), want %q %v", topic, g.route, g.params, g.err, route, params)
	}
}

// TestTopicLevels: a {name} takes one level that is not empty, a {name...} one or more,
// which may be empty, and every other level is compared byte by byte, at the separator
// of the protocol.
func TestTopicLevels(t *testing.T) {
	for _, tc := range []struct {
		pattern string
		sep     byte
		topic   string
		match   bool
		params  []expr.Param
	}{
		{"orders.created", '.', "orders.created", true, nil},
		{"orders.created", '.', "orders.created.eu", false, nil},
		{"orders.created", '.', "orders", false, nil},
		{"orders.created", '.', "Orders.created", false, nil},
		{"orders.{event}", '.', "orders.created", true, []expr.Param{p("event", "created")}},
		{"orders.{event}", '.', "orders.created.eu", false, nil},
		{"orders.{event}", '.', "orders", false, nil},
		{"orders.{event}", '.', "orders/created", false, nil},
		{"{a}.{b}", '.', "x/y.ö", true, []expr.Param{pr("a", "x/y", "x%2Fy"), pr("b", "ö", "%C3%B6")}},
		{"orders.{rest...}", '.', "orders.created", true, []expr.Param{p("rest", "created")}},
		{"orders.{rest...}", '.', "orders.created.eu/1", true, []expr.Param{pr("rest", "created.eu/1", "created.eu%2F1")}},
		{"orders.{rest...}", '.', "orders", false, nil},
		{"{all...}", '.', "orders", true, []expr.Param{p("all", "orders")}},

		{"devices/{device}/state", '/', "devices/7/state", true, []expr.Param{p("device", "7")}},
		{"devices/{device}/state", '/', "devices//state", false, nil},
		{"devices/{device}/state", '/', "devices/7/state/", false, nil},
		{"devices/{device}/state", '/', "/devices/7/state", false, nil},
		{"devices//state", '/', "devices//state", true, nil},
		{"/devices/{d}", '/', "/devices/7", true, []expr.Param{p("d", "7")}},
		{"devices/", '/', "devices/", true, nil},
		{"devices/", '/', "devices", false, nil},
		{"devices/{rest...}", '/', "devices/", true, []expr.Param{p("rest", "")}},
		{"devices/{rest...}", '/', "devices", false, nil},
		{"devices/{rest...}", '/', "devices/7//a b/", true, []expr.Param{pr("rest", "7//a b/", "7//a%20b/")}},
		{"{all...}", '/', "/", true, []expr.Param{p("all", "/")}},
		{"a.b/{c}", '/', "a.b/c.d", true, []expr.Param{p("c", "c.d")}},
		{"load/100%/{x}", '/', "load/100%/50%25", true, []expr.Param{pr("x", "50%25", "50%2525")}},
		{"load/100%25/{x}", '/', "load/100%/1", false, nil},
	} {
		want := ""
		if tc.match {
			want = "r"
		}
		newTopics(t, tc.sep, spec{"r", topic(tc.pattern)}).expect(t, tc.topic, want, tc.params...)
	}
}

// TestTopicPrecedence: at the first level where two topics differ, a literal comes
// before a {name} and that before a {name...}, whatever stands behind; Routes with the
// same levels are ordered by how many of headers and when they set, then by their name.
func TestTopicPrecedence(t *testing.T) {
	gold := []v1alpha1.HeaderMatch{{Name: "x-tier", Present: present(false)}}
	f := newTopics(t, '.',
		spec{"all", topic("{all...}")},
		spec{"any-created", topic("{kind}.created")},
		spec{"orders-rest", topic("orders.{rest...}")},
		spec{"orders-any", topic("orders.{event}")},
		spec{"orders-created", topic("orders.created")},
		spec{"orders-any-eu", topic("orders.{event}.eu")},
		spec{"orders-created-rest", topic("orders.created.{rest...}")},
		spec{"b-plain", topic("billing.{x}")},
		spec{"a-plain", v1alpha1.RouteMatch{Topic: "billing.{y}", Headers: gold}},
		spec{"z-both", v1alpha1.RouteMatch{Topic: "billing.{z}", Headers: gold, When: `request.pathParams.z != "none"`}},
	)
	for topic, want := range map[string]string{
		"orders.created":       "orders-created",
		"orders.cancelled":     "orders-any",
		"orders.created.eu":    "orders-created-rest",
		"orders.cancelled.eu":  "orders-any-eu",
		"orders.cancelled.us":  "orders-rest",
		"orders":               "all",
		"carts.created":        "any-created",
		"carts.created.eu":     "all",
		"billing.paid":         "z-both",
		"billing.none":         "a-plain",
		"billing.paid.created": "all",
	} {
		if g := f.match(t, topic, nil); g.route != want || g.err != nil {
			t.Errorf("%q reaches %q (%v), want %q", topic, g.route, g.err, want)
		}
	}
	if g := f.match(t, "billing.paid", http.Header{"X-Tier": {"gold"}}); g.route != "b-plain" {
		t.Errorf("a message that meets no headers reaches %q, want b-plain", g.route)
	}
}

// TestTopicNamesAreTheRoutesOwn: two Routes with the same levels have names of their
// own for them, which their when sees and the winner keeps.
func TestTopicNamesAreTheRoutesOwn(t *testing.T) {
	f := newTopics(t, '/',
		spec{"a", v1alpha1.RouteMatch{Topic: "{site}/{device}", When: `request.pathParams.site == "hall 7" && request.rawPathParams.site == "hall%207" && !("x" in request.pathParams)`}},
		spec{"b", v1alpha1.RouteMatch{Topic: "{x}/{y}", When: `request.pathParams.x == "hall 8" && !("site" in request.pathParams)`}},
		spec{"c", topic("{p}/{q}")},
	)
	f.expect(t, "hall 7/door", "a", pr("site", "hall 7", "hall%207"), p("device", "door"))
	f.expect(t, "hall 8/door", "b", pr("x", "hall 8", "hall%208"), p("y", "door"))
	f.expect(t, "hall 9/door", "c", pr("p", "hall 9", "hall%209"), p("q", "door"))
	f.expect(t, "hall 9", "")
}

// TestTopicWhenFails: a match.when that fails is RZ-RT-006, and no Route behind it gets
// the message.
func TestTopicWhenFails(t *testing.T) {
	f := newTopics(t, '.',
		spec{"guard", v1alpha1.RouteMatch{Topic: "orders.{event}", When: `request.headers["x-tenant"] == "acme"`}},
		spec{"open", topic("orders.{event...}")},
	)
	if g := f.match(t, "orders.created", nil); g.code != "RZ-RT-006" || g.route != "" || len(g.params) != 0 {
		t.Errorf("Match = %+v, want RZ-RT-006 and no Route", g)
	}
	if g := f.match(t, "orders.created", http.Header{"X-Tenant": {"other"}}); g.route != "open" {
		t.Errorf("a false when leads to %q, want open", g.route)
	}
	if g := f.match(t, "orders.created", http.Header{"X-Tenant": {"acme"}}); g.route != "guard" {
		t.Errorf("a true when leads to %q, want guard", g.route)
	}
}

// TestDeepTopics: topics with more levels than the matcher remembers the ends of match
// as the others do, also where a walk comes back from a deep branch to another one.
func TestDeepTopics(t *testing.T) {
	deep := func(last ...string) string {
		levels := make([]string, 2*knownLevels)
		for i := range levels {
			levels[i] = fmt.Sprintf("l%d", i)
		}
		return strings.Join(append(levels, last...), "/")
	}
	named := strings.Replace(deep("{b}", "right"), "l3/", "{a}/", 1)
	f := newTopics(t, '/',
		spec{"literal", topic(deep("x", "wrong"))},
		spec{"named", topic(named)},
		spec{"rest", topic("l0/{rest...}")},
	)
	f.expect(t, deep("x", "wrong"), "literal")
	f.expect(t, deep("x", "right"), "named", p("a", "l3"), p("b", "x"))
	f.expect(t, deep("x", "other"), "rest", p("rest", strings.TrimPrefix(deep("x", "other"), "l0/")))
	f.expect(t, deep(), "rest", p("rest", strings.TrimPrefix(deep(), "l0/")))
}

// TestCompileTopicsRejects checks the criteria that CompileTopics refuses, and their
// codes: what no message has, a topic in no valid form, and two Routes that take the
// same messages.
func TestCompileTopicsRejects(t *testing.T) {
	prg := celtest.Program(t, celtest.At(expr.PlaceRouteMatchWhen), "true")
	route := func(m v1alpha1.RouteMatch) []Route { return []Route{{Name: "r", Match: &m}} }
	for _, tc := range []struct {
		name   string
		routes []Route
		code   string
		text   string
	}{
		{"no topic", route(v1alpha1.RouteMatch{Headers: []v1alpha1.HeaderMatch{{Name: "x", Exact: "a"}}}), "RZ-CFG-005", "the topic is empty"},
		{"no criteria", []Route{{Name: "r"}}, "RZ-CFG-005", "the topic is empty"},
		{"hosts", route(v1alpha1.RouteMatch{Topic: "a", Hosts: []string{"a.example"}}), "RZ-CFG-005", "match.hosts beside match.topic"},
		{"path", route(v1alpha1.RouteMatch{Topic: "a", Path: exactPath("/a")}), "RZ-CFG-005", "match.path beside"},
		{"methods", route(v1alpha1.RouteMatch{Topic: "a", Methods: []string{"POST"}}), "RZ-CFG-005", "match.methods beside"},
		{"grpc", route(v1alpha1.RouteMatch{Topic: "a", GRPC: &v1alpha1.GRPCMatch{Service: "a.B"}}), "RZ-CFG-005", "match.grpc beside"},
		{"graphql", route(v1alpha1.RouteMatch{Topic: "a", GraphQL: &v1alpha1.GraphQLMatch{}}), "RZ-CFG-005", "match.graphql beside"},
		{"a name twice", route(topic("{a}.{a}")), "RZ-CFG-005", "twice"},
		{"a header without a form", route(v1alpha1.RouteMatch{Topic: "a", Headers: []v1alpha1.HeaderMatch{{Name: "x"}}}), "RZ-CFG-005", `header "x"`},
		{"identical criteria", []Route{
			{Name: "b", Match: &v1alpha1.RouteMatch{Topic: "orders.{event}"}},
			{Name: "a", Match: &v1alpha1.RouteMatch{Topic: "orders.{kind}"}},
		}, "RZ-CFG-023", `routes "a" and "b"`},
		{"match.when without a program", route(v1alpha1.RouteMatch{Topic: "a", When: "true"}), "", "no compiled program"},
		{"program without match.when", []Route{{Name: "r", Match: &v1alpha1.RouteMatch{Topic: "a"}, When: prg}}, "", "without match.when"},
	} {
		r, err := CompileTopics('.', tc.routes)
		code, _ := errcode.CodeOf(err)
		if err == nil || r != nil || code != tc.code || !strings.Contains(err.Error(), tc.text) {
			t.Errorf("%s: CompileTopics = %v, %v; want code %q and %q", tc.name, r, err, tc.code, tc.text)
		}
	}
}

// TestTopicsAllocateNothing: matching allocates nothing for a topic whose names stand
// for nothing percent-encoded, however long it is and however many levels it has, and
// for one that no Route takes.
func TestTopicsAllocateNothing(t *testing.T) {
	if raceEnabled {
		t.Skip("allocation counts are meaningless under -race")
	}
	f := newTopics(t, '/',
		spec{"exact", topic("devices/hall 7/state")},
		spec{"named", topic("devices/{device}/state")},
		spec{"tier", v1alpha1.RouteMatch{Topic: "devices/{device}/{part}", Headers: []v1alpha1.HeaderMatch{{Name: "x-tier", Exact: "gold"}}}},
		spec{"rest", topic("logs/{rest...}")},
		spec{"deep", topic("a/b/c/d/e/f/g/h/i/j/k/l/m/n/o/p/q/r/s/{t}")},
	)
	for _, tc := range []struct{ name, topic, want string }{
		{"a literal that is percent-encoded", "devices/hall 7/state", "exact"},
		{"a name", "devices/7/state", "named"},
		{"headers", "devices/7/door", "tier"},
		{"the rest", "logs/a/b/c", "rest"},
		{"the longest topic", "logs/" + strings.Repeat("a", 65530), "rest"},
		{"the most levels", "logs" + strings.Repeat("/", 65531), "rest"},
		{"more levels than the matcher remembers", "a/b/c/d/e/f/g/h/i/j/k/l/m/n/o/p/q/r/s/t", "deep"},
		{"no Route", "devices", ""},
		{"no Route and many levels", strings.Repeat("devices/", 8000), ""},
	} {
		if g := f.match(t, tc.topic, http.Header{"X-Tier": {"gold"}}); g.route != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, g.route, tc.want)
		}
		path, err := routematch.TopicPath(tc.topic, '/')
		if err != nil {
			t.Fatal(err)
		}
		q, params := matchRequest("POST", "", path, http.Header{"X-Tier": {"gold"}}), make([]expr.Param, 0, f.r.MaxParams())
		if n := testing.AllocsPerRun(100, func() { f.r.Match(q, params) }); n != 0 {
			t.Errorf("%s: %v allocations per Match, want 0", tc.name, n)
		}
	}
}

// TestConcurrentTopics runs Match from several goroutines on one Router, each with its
// own activation and storage.
func TestConcurrentTopics(t *testing.T) {
	f := newTopics(t, '.', spec{"a", v1alpha1.RouteMatch{Topic: "{x}.{y}", When: `request.pathParams.x == "a"`}}, spec{"b", topic("{rest...}")})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				f.expect(t, "a.1", "a", p("x", "a"), p("y", "1"))
				f.expect(t, "b.1", "b", p("rest", "b.1"))
			}
		})
	}
	wg.Wait()
}

// The reference for topics is the oracle of their fuzz target. It reads
// docs/architecture/07-multi-protocol.md "Routes of an event source" and
// docs/architecture/03-data-plane.md "Precedence" literally, on the topic as it came and
// not on its path: every Route whose levels take those of the topic is ordered by the
// kinds of its levels, its constraints and its name, and the first whose headers and
// when hold wins.

// refTopic is a Route as the reference sees it, its topic in levels.
type refTopic struct {
	index  int32
	name   string
	levels []string
	m      v1alpha1.RouteMatch
	when   expr.Program
}

// refLevels matches the levels of rt with those of a topic. kinds has 0 for a literal, 1
// for a name and 2 for one that takes the rest.
func refLevels(rt *refTopic, levels []string, sep string) (kinds []int, params []expr.Param, ok bool) {
	for i, l := range rt.levels {
		switch {
		case i >= len(levels):
			return nil, nil, false
		case strings.HasSuffix(l, "...}"):
			return append(kinds, 2), append(params, expr.Param{Name: l[1 : len(l)-4], Value: strings.Join(levels[i:], sep)}), true
		case strings.HasPrefix(l, "{"):
			if levels[i] == "" {
				return nil, nil, false
			}
			kinds, params = append(kinds, 1), append(params, expr.Param{Name: l[1 : len(l)-1], Value: levels[i]})
		case l != levels[i]:
			return nil, nil, false
		default:
			kinds = append(kinds, 0)
		}
	}
	return kinds, params, len(rt.levels) == len(levels)
}

// referenceTopic answers one message.
func referenceTopic(routes []refTopic, sep, topic, path string, h http.Header) refResult {
	type candidate struct {
		rt          *refTopic
		kinds       []int
		constraints int
		params      []expr.Param
	}
	var cands []candidate
	for i := range routes {
		rt := &routes[i]
		kinds, params, ok := refLevels(rt, strings.Split(topic, sep), sep)
		if !ok {
			continue
		}
		n := 0
		if len(rt.m.Headers) > 0 {
			n++
		}
		if rt.m.When != "" {
			n++
		}
		cands = append(cands, candidate{rt, kinds, n, params})
	}
	slices.SortFunc(cands, func(a, b candidate) int {
		return cmp.Or(slices.Compare(a.kinds, b.kinds), cmp.Compare(b.constraints, a.constraints), strings.Compare(a.rt.name, b.rt.name))
	})
	for _, c := range cands {
		if cr := routematch.CriteriaOf(&c.rt.m); !refHeaders(cr.Headers, h) {
			continue
		}
		if c.rt.when != nil {
			ok, err := c.rt.when.EvalBool(&expr.Vars{Request: &expr.Request{Method: http.MethodPost, Path: path, Header: h, PathParams: c.params}})
			if err != nil {
				return refResult{route: -1, code: "RZ-RT-006"}
			}
			if !ok {
				continue
			}
		}
		return refResult{route: c.rt.index, params: c.params}
	}
	return refResult{route: -1}
}

// topicWhens are the match.when sources of generated Routes; the last two fail where the
// Route has no such name, or the message no such header.
func topicWhens() []string {
	return []string{
		`size(request.pathParams) > 1`,
		`request.path.startsWith("/orders")`,
		`request.pathParams.p0 == "a b"`,
		`request.headers["x-err"] == "1"`,
	}
}

// topicLevels are the levels of generated topics, and the literals of generated Routes.
func topicLevels(sep byte) []string {
	out := []string{"orders", "a b", "ö", "100%", "%2F", "Orders"}
	if sep == '/' {
		return append(out, "", "a.b")
	}
	return append(out, "a/b", "/")
}

// checkTopics builds a Router from data and compares Match with the reference on
// generated messages. progs holds the compiled topicWhens.
func checkTopics(t *testing.T, progs map[string]expr.Program, data []byte) {
	t.Helper()
	g := &gen{b: data}
	sep := byte('.')
	if g.n(2) == 1 {
		sep = '/'
	}
	pool := topicLevels(sep)
	var (
		routes []Route
		refs   []refTopic
		idx    int32
	)
	for range 1 + g.n(10) {
		ref := refTopic{index: idx, name: fmt.Sprintf("%c-%d", 'a'+g.n(3), idx)}
		prefix := g.pick([]string{"p", "q"})
		n := 1 + g.n(4)
		for i := range n {
			switch kind := g.n(5); {
			case kind == 1 && i == n-1:
				ref.levels = append(ref.levels, fmt.Sprintf("{%s%d...}", prefix, i))
			case kind >= 3:
				ref.levels = append(ref.levels, fmt.Sprintf("{%s%d}", prefix, i))
			default:
				ref.levels = append(ref.levels, g.pick(pool))
			}
		}
		if slices.Equal(ref.levels, []string{""}) {
			ref.levels[0] = "orders" // There is no empty topic.
		}
		ref.m = topic(strings.Join(ref.levels, string(rune(sep))))
		switch g.n(4) {
		case 1:
			ref.m.Headers = []v1alpha1.HeaderMatch{{Name: "x-tier", Exact: "gold"}}
		case 2:
			ref.m.Headers = []v1alpha1.HeaderMatch{{Name: "X-Tier", Present: present(false)}}
		}
		if i := g.n(len(topicWhens()) + 3); i < len(topicWhens()) {
			ref.m.When = topicWhens()[i]
		}
		ref.when = progs[ref.m.When]
		routes = append(routes, Route{Index: idx, Name: ref.name, Match: &ref.m, When: ref.when})
		refs = append(refs, ref)
		idx++
	}
	r, err := CompileTopics(sep, routes)
	if err != nil {
		if errCode(err) != "RZ-CFG-023" {
			t.Fatalf("CompileTopics: %v", err)
		}
		return
	}
	for range 1 + g.n(6) {
		levels := make([]string, 1+g.n(4))
		for i := range levels {
			levels[i] = g.pick(pool)
		}
		if rt := refs[g.n(len(refs))]; g.n(2) == 1 {
			// Aim at a Route: its literals, and any level where a name stands.
			for i, l := range rt.levels {
				if i == len(levels) {
					levels = append(levels, g.pick(pool))
				}
				if !strings.HasPrefix(l, "{") {
					levels[i] = l
				}
			}
		}
		topic := strings.Join(levels, string(rune(sep)))
		path, err := routematch.TopicPath(topic, sep)
		if err != nil {
			t.Fatalf("TopicPath(%q): %v", topic, err)
		}
		h := http.Header{}
		if g.n(2) == 1 {
			h["X-Tier"] = []string{"gold"}
		}
		if g.n(3) > 0 {
			h["X-Err"] = []string{"1"}
		}
		want := referenceTopic(refs, string(rune(sep)), topic, path, h)
		res := r.Match(matchRequest(http.MethodPost, "", path, h), make([]expr.Param, 0, r.MaxParams()))
		same := slices.EqualFunc(res.Params, want.params, func(a, b expr.Param) bool {
			return a.Name == b.Name && a.Value == b.Value && routematch.DecodeParam(a.Raw) == b.Value && strings.Contains(path, a.Raw)
		})
		if code := errCode(res.Err); res.Route != want.route || code != want.code || !same {
			t.Fatalf("Routes %+v:\n%q %v: Match = %d %+v %q, reference %d %+v %q", refs, topic, h, res.Route, res.Params, code, want.route, want.params, want.code)
		}
	}
}

// TestTopicsMatchReference compares Match with the reference on 5,000 generated Routers;
// the inputs come from a fixed seed, so every run checks the same cases.
func TestTopicsMatchReference(t *testing.T) {
	progs := compileWhens(t, topicWhens()...)
	rng := rand.New(rand.NewPCG(3, 4)) //nolint:gosec // G404: a fixed seed makes every run check the same cases; nothing is secret.
	data := make([]byte, 256)
	for range 5000 {
		for i := 0; i < len(data); i += 8 {
			binary.LittleEndian.PutUint64(data[i:], rng.Uint64())
		}
		checkTopics(t, progs, data)
	}
}

// FuzzTopicsMatchReference is the target of the Router for topics: on every generated
// Router and message, Match equals the reference.
func FuzzTopicsMatchReference(f *testing.F) {
	progs := compileWhens(f, topicWhens()...)
	for _, seed := range [][]byte{
		nil,
		[]byte("topics"),
		{1, 5, 0, 0, 3, 0, 1, 3, 2, 1, 0, 4, 4, 1, 1, 6, 2, 1, 0, 3, 1, 1, 2, 5, 0, 3, 2, 1},
		{0, 9, 1, 1, 2, 4, 3, 1, 0, 0, 2, 1, 3, 3, 1, 2, 0, 4, 1, 5, 2, 0, 1, 1, 4, 3, 0, 2, 6, 1},
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		checkTopics(t, progs, data)
	})
}
