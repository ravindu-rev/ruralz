// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"errors"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/composition"
	"github.com/ravindu-rev/ruralz/internal/gateway/graphql"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/graphql/restparam"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// shop is the text of a supergraph with the subgraphs "products" and "reviews", which
// the Bundles of the tests of this file have in the file shop.graphql.
func shop(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "graphql", "supergraph", "testdata", "v2-two.graphql"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// shopDoc returns the Route name on /name with the supergraph sdl, whose subgraphs the
// Upstreams of their names serve, the lines more of its spec.graphql, and the spec
// lines extra.
func shopDoc(name, sdl, more, extra string) string {
	return doc("Route", name, "  match:\n    path:\n      prefix: /"+name+"\n  graphql:\n"+
		"    supergraph:\n      file: shop.graphql\n      digest: \""+pinnedDigest(sdl)+"\"\n"+
		"    subgraphs:\n      - name: products\n        upstream: products\n      - name: reviews\n        upstream: reviews\n"+more+extra)
}

// shopOperation is a fixed operation on the shop, whose variable has the value of
// expression.
func shopOperation(expression string) string {
	return "    operation:\n      document: 'query($upc: String!) { product(upc: $upc) { name } }'\n      variables:\n        upc: '" + expression + "'\n      target: product\n"
}

// federationHarness is servingHarness for a Node that serves supergraphs.
func federationHarness(t *testing.T) *harness {
	t.Helper()
	h := servingHarness(t)
	h.deps.GraphQL = graphql.NewEngine(t.Context(), graphql.EngineConfig{Clock: h.clk})
	c, err := New(h.deps)
	if err != nil {
		t.Fatal(err)
	}
	h.comp = c
	return h
}

// TestServingFederation covers the Routes with a supergraph: one Federated reads the
// requests of clients before the first onRequestBody Policy, for which their bodies are
// gated, and runs them, those of a session too; a composition of one leg runs a fixed
// operation, serves no session, and reads a body only for a variable or a Policy that
// does. The Upstreams of the subgraphs are among those that the Node serves, with their
// Policies.
func TestServingFederation(t *testing.T) {
	sdl := shop(t)
	h := federationHarness(t)
	c := h.mustCompile(runPinning(t, h.tc.pipe, map[string]string{"shop.graphql": sdl},
		gateway(attach("limits")), graphQLDoc("products"), graphQLDoc("reviews")+attach("up-hdr"), graphQLDoc("idle"),
		shopDoc("graph", sdl, "", attach("rule")),
		shopDoc("path", sdl, shopOperation("request.path"), ""),
		shopDoc("body", sdl, shopOperation("request.body.id"), ""),
		policyDoc("limits", "validation.graphql", `{"maxDepth":3}`, ""),
		policyDoc("rule", "authz.cel", `{"rule":"request.body != null"}`, ""),
		policyDoc("up-hdr", "headers", headersConfig, ""),
	), nil)
	s := c.Snapshot
	rt := routeOf(t, s, "graph")
	f, ok := rt.Forward.(*graphql.Federated)
	if !ok || rt.Decoder != snapshot.Decoder(f) || rt.Upgrade == nil || rt.Calls != nil {
		t.Errorf("Route graph is served by Forward %T, Decoder %T, Upgrade %v, Calls %v; want one Federated and its sessions", rt.Forward, rt.Decoder, rt.Upgrade, rt.Calls)
	}
	if !snapshot.Composes(rt.Forward) {
		t.Error("the answers of Route graph are none of a composition")
	}
	if rt.Protocol != v1alpha1.UpstreamProtocolGraphQL || rt.Timeout != 15*time.Second || rt.StreamTimeout != time.Hour || len(rt.Chain.Policies) != 2 {
		t.Errorf("Route graph: protocol %s, timeouts %v and %v, %d Policies; want graphql, 15 s, an hour and 2", rt.Protocol, rt.Timeout, rt.StreamTimeout, len(rt.Chain.Policies))
	}
	if want := (snapshot.BodyNeeds{RequestGate: true, DecodedJSON: true}); rt.Body != want {
		t.Errorf("Route graph: Body = %+v, want %+v", rt.Body, want)
	}
	for name, want := range map[string]snapshot.BodyNeeds{"path": {}, "body": {RequestGate: true, StrictJSON: true}} {
		rt := routeOf(t, s, name)
		if _, ok := rt.Forward.(*composition.Composition); !ok || rt.Decoder != nil || rt.Upgrade != nil || rt.Protocol != v1alpha1.UpstreamProtocolGraphQL {
			t.Errorf("Route %s of the protocol %s is served by Forward %T, Decoder %T, Upgrade %v; want a composition", name, rt.Protocol, rt.Forward, rt.Decoder, rt.Upgrade)
		}
		if rt.Body != want {
			t.Errorf("Route %s: Body = %+v, want %+v", name, rt.Body, want)
		}
	}

	if got := h.runtimes(); !slices.Equal(got, []string{"products", "reviews"}) {
		t.Errorf("the Upstream runtimes are %v, want those of the subgraphs alone", got)
	}
	if n := len(h.buildsOf("up-hdr")); n != 1 || s.LegChains["reviews"] == nil {
		t.Errorf("the Policy of a subgraph's Upstream was built %d times, and its leg runs %v; want one that it runs", n, s.LegChains["reviews"])
	}
	// The retirer closes from the last to the first: the Filters, the supergraphs, and
	// then the Upstreams that these ask.
	var kinds []string
	for _, r := range s.Resources {
		switch r.(type) {
		case *graphql.Supergraph:
			kinds = append(kinds, "supergraph")
		case filter.Filter:
			kinds = append(kinds, "Filter")
		default:
			if r != io.Closer(c.Upstreams) {
				t.Errorf("a Resource is a %T", r)
			}
			kinds = append(kinds, "Upstreams")
		}
	}
	if want := []string{"Upstreams", "supergraph", "supergraph", "supergraph"}; len(kinds) < len(want) || !slices.Equal(kinds[:len(want)], want) || slices.Contains(kinds[len(want):], "supergraph") {
		t.Errorf("the Resources are %v, want %v and then the Filters", kinds, want)
	}
}

// TestMutatingFederation: of the Routes with a supergraph the one whose fixed operation is
// a mutation says that each of its requests changes something. One on which clients send
// their own operations does not, since only some of these do.
func TestMutatingFederation(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "graphql", "supergraph", "testdata", "v2-three.graphql"))
	if err != nil {
		t.Fatal(err)
	}
	sdl := string(b)
	library := func(name, document string) string {
		more := ""
		if document != "" {
			more = "    operation:\n      document: '" + document + "'\n"
		}
		return doc("Route", name, "  match:\n    path:\n      prefix: /"+name+"\n  graphql:\n"+
			"    supergraph:\n      file: library.graphql\n      digest: \""+pinnedDigest(sdl)+"\"\n"+
			"    subgraphs: [{name: books, upstream: books}, {name: loans, upstream: loans}, {name: people, upstream: people}]\n"+more)
	}
	h := federationHarness(t)
	s := h.mustCompile(runPinning(t, h.tc.pipe, map[string]string{"library.graphql": sdl},
		gateway(""), graphQLDoc("books"), graphQLDoc("loans"), graphQLDoc("people"),
		library("change", `mutation { lend(isbn: "2", to: "p1") { id } }`), library("read", "{ version }"), library("graph", ""),
	), nil).Snapshot
	for name, want := range map[string]bool{"change": true, "read": false, "graph": false} {
		if got := routeOf(t, s, name).Mutates; got != want {
			t.Errorf("Route %s: Mutates = %t, want %t", name, got, want)
		}
	}
}

// TestInternalRequestsOfFixedOperations: a Route with a fixed operation, on an Upstream
// or on a supergraph, answers the internal requests of a Filter, and one on which clients
// send their own does not. The Filter learns what the requests of the former hold for the
// operation, once for all that ask, without what a Policy of the Route or of the Gateway
// writes, and nothing of any other Route.
func TestInternalRequestsOfFixedOperations(t *testing.T) {
	sdl := shop(t)
	var envs []filter.BuildEnv
	h := federationHarness(t)
	h.deps.Filters = filter.NewRegistry(map[v1alpha1.PolicyType]filter.Factory{
		v1alpha1.PolicyTypeAIMCP: toolFactory{add: []string{"graph"}, envs: &envs}, v1alpha1.PolicyTypeTransformRequest: plainFactory{},
	})
	c, err := New(h.deps)
	if err != nil {
		t.Fatal(err)
	}
	h.comp = c
	const operation = "  graphql:\n    operation:\n      document: 'mutation($id: ID!, $depth: Int, $tenant: ID, $region: ID) { move(id: $id, depth: $depth, tenant: $tenant, region: $region) { id } }'\n" +
		"      variables:\n        id: request.pathParams.id\n        depth: int(request.query.depth)\n        tenant: request.query.tenant\n        region: request.query.region\n"
	writes := func(name string) string {
		return `{"set":[{"target":"query","name":"` + name + `","valueExpression":"'x'"}]}`
	}
	s := h.mustCompile(runPinning(t, h.tc.pipe, map[string]string{"shop.graphql": sdl},
		gateway(attach("tenant")), graphQLDoc("shop"), graphQLDoc("products"), graphQLDoc("reviews"), upstreamDoc("web", "127.0.0.1:9000", ""),
		doc("Route", "mcp", "  match:\n    hosts: [mcp.example]\n    path: {exact: /mcp}\n"+attach("tools")),
		doc("Route", "move", "  match:\n    hosts: [api.example]\n    path:\n      template: /nodes/{id}\n  upstreams:\n    - name: shop\n"+operation+attach("region")),
		strings.Replace(shopDoc("product", sdl, shopOperation("request.query.upc"), ""), "  match:\n    path:\n      prefix: /product\n", "  match:\n    hosts: [api.example]\n    path:\n      exact: /product\n", 1),
		doc("Route", "pages", "  match:\n    hosts: [api.example]\n    path:\n      exact: /pages\n  upstreams:\n    - name: web\n"),
		routeDoc("graph", "/graph", "shop", ""),
		policyDoc("tenant", "transform.request", writes("tenant"), ""), policyDoc("region", "transform.request", writes("region"), "  slot: region\n"),
		policyDoc("tools", "ai.mcp", `{"serverName":"shop","tools":[`+
			`{"name":"move","route":"move","method":"POST","description":"Moves.","inputSchema":{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}},`+
			`{"name":"product","route":"product","method":"GET","description":"One.","inputSchema":{"type":"object"}},`+
			`{"name":"page","route":"pages","method":"GET","description":"One.","inputSchema":{"type":"object"}}]}`, ""),
	), nil).Snapshot
	want := map[string][]string{"move": {"Authorization"}, "product": {"Authorization"}, "pages": {"Authorization"}}
	if in := routeOf(t, s, "mcp").Internal; in == nil || !maps.EqualFunc(in.Targets, want, slices.Equal) {
		t.Errorf("the internal requests of the Route are %+v, want those for %v", in, want)
	}
	if len(envs) != 1 {
		t.Fatalf("%d Filters were built, want 1", len(envs))
	}
	names := func(ps []restparam.Parameter) string {
		var out []string
		for _, p := range ps {
			out = append(out, p.Name)
		}
		return strings.Join(out, " ")
	}
	for route, want := range map[string]struct {
		mutation    bool
		path, query string
	}{
		"move": {true, "id", "depth"}, "product": {false, "", "upc"},
	} {
		of, err := envs[0].Operation(route)
		if err != nil || of == nil || of.Mutation != want.mutation || names(of.Path) != want.path || names(of.Query) != want.query || of.Body != nil {
			t.Errorf("Operation of the Route %s = %+v, %v; want %+v", route, of, err, want)
		}
		if again, err := envs[0].Operation(route); again != of || err != nil {
			t.Errorf("Operation of the Route %s is another one the second time: %+v, %v", route, again, err)
		}
	}
	for _, route := range []string{"pages", "graph", "mcp", "nobody"} {
		if of, err := envs[0].Operation(route); of != nil || err != nil {
			t.Errorf("Operation of the Route %s = %+v, %v; want none", route, of, err)
		}
	}
}

// TestFederationReadsBody: a Route with a supergraph reads the body of the client's
// request as JSON where one of its Policies does, or one of the Upstream of a subgraph,
// which reads that of its own request.
func TestFederationReadsBody(t *testing.T) {
	const reads = `{"set":[{"target":"header","name":"x-query","valueExpression":"string(request.body.query)"}]}`
	sdl := shop(t)
	for _, tc := range []struct {
		name, products, reviews, route string
		want                           bool
	}{
		{name: "nothing"},
		{name: "a Policy of the Route", route: attach("edit"), want: true},
		{name: "one of the first subgraph", products: attach("edit"), want: true},
		{name: "one of the last subgraph", reviews: attach("edit"), want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := federationHarness(t)
			s := h.mustCompile(runPinning(t, h.tc.pipe, map[string]string{"shop.graphql": sdl},
				gateway(""), graphQLDoc("products")+tc.products, graphQLDoc("reviews")+tc.reviews,
				shopDoc("graph", sdl, "", tc.route), policyDoc("edit", "transform.request", reads, ""),
			), nil).Snapshot
			if got, want := routeOf(t, s, "graph").Body, (snapshot.BodyNeeds{RequestGate: true, DecodedJSON: tc.want}); got != want {
				t.Errorf("Body = %+v, want %+v", got, want)
			}
		})
	}
}

// TestServingFederationRefusals covers what keeps a Route with a supergraph from being
// compiled: a finding at its own field for a fixed operation, and a fault of the Node
// for anything that validation has refused or a release provides. Neither leaves
// anything open.
func TestServingFederationRefusals(t *testing.T) {
	sdl := shop(t)
	routes := []string{shopDoc("graph", sdl, "", ""), shopDoc("rest", sdl, shopOperation("request.path"), "")}
	for _, tt := range []struct {
		name string
		// edit changes the typed view of both Routes past validation, and node what the
		// Node has.
		edit func(o *v1alpha1.RouteGraphQL)
		node func(d *Deps)
		// finding is the one of the fixed operation, and fault that of the Node.
		finding, fault string
	}{
		{name: "a Node without an engine", node: func(d *Deps) { d.GraphQL = nil }, fault: errNoGraphQL.Error()},
		{name: "a subgraph without an Upstream", edit: func(o *v1alpha1.RouteGraphQL) { o.Subgraphs = o.Subgraphs[:1] }, fault: `has no Upstream for the subgraph "reviews"`},
		{name: "a subgraph whose Upstream is not there", edit: func(o *v1alpha1.RouteGraphQL) { o.Subgraphs[1].Upstream = "none" }, fault: `has no Upstream for the subgraph "reviews"`},
		{
			name: "an expression", edit: func(o *v1alpha1.RouteGraphQL) {
				if o.Operation != nil {
					o.Operation.Variables["upc"] = "request.none"
				}
			}, finding: "error RZ-CFG-014 Route/rest spec.graphql.operation.variables.upc: ",
		},
		{
			name: "a Policy whose Filter has no rules", node: func(d *Deps) {
				d.Filters = filter.NewRegistry(map[v1alpha1.PolicyType]filter.Factory{v1alpha1.PolicyTypeValidationGraphQL: plainFactory{}})
			}, fault: "which has no rules for operations",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := federationHarness(t)
			if tt.node != nil {
				tt.node(&h.deps)
				c, err := New(h.deps)
				if err != nil {
					t.Fatal(err)
				}
				h.comp = c
			}
			res := runPinning(t, h.tc.pipe, map[string]string{"shop.graphql": sdl}, append(routes,
				gateway(attach("limits")), graphQLDoc("products"), graphQLDoc("reviews"), policyDoc("limits", "validation.graphql", `{"maxDepth":3}`, ""))...)
			if tt.edit != nil {
				for _, rt := range res.Validated.Bundle.Routes() {
					tt.edit(rt.Spec.GraphQL)
				}
			}
			c, ds, err := h.compile(res, nil)
			switch {
			case c != nil:
				t.Error("the Revision was compiled")
			case tt.finding != "" && (err != nil || len(ds) != 1 || !strings.Contains(text(ds), tt.finding)):
				t.Errorf("Compile has the findings %s and the fault %v, want %q alone", text(ds), err, tt.finding)
			case tt.fault != "" && (err == nil || len(ds) != 0 || !strings.Contains(err.Error(), tt.fault)):
				t.Errorf("Compile has the findings %s and the fault %v, want %q alone", text(ds), err, tt.fault)
			default:
			}
			if got := h.runtimes(); len(got) != 0 || !h.released() {
				t.Errorf("the Upstream runtimes %v stay, or the State Store handles do", got)
			}
		})
	}
}

// TestSupergraphNotRead covers a release whose Pipeline has no hook for the supergraph:
// a fault of it, and no Route that answers nothing.
func TestSupergraphNotRead(t *testing.T) {
	sdl := shop(t)
	h := newHarnessOf(t, previewToolchain, func(d *Deps) { d.GraphQL = graphql.NewEngine(t.Context(), graphql.EngineConfig{}) })
	res := runPinning(t, h.tc.pipe, map[string]string{"shop.graphql": sdl},
		gateway(""), graphQLDoc("products"), graphQLDoc("reviews"), shopDoc("graph", sdl, "", ""))
	if c, ds, err := h.compile(res, nil); c != nil || len(ds) != 0 || !errors.Is(err, errNoGraph) {
		t.Errorf("Compile = %v, %s, %v; want the fault %v alone", c, text(ds), err, errNoGraph)
	}
}

// TestSupergraphsReleased covers who closes the supergraphs of a snapshot that is never
// served: a compile that fails, and Discard, once, after the Filters. Those of a served
// snapshot are the retirer's.
func TestSupergraphsReleased(t *testing.T) {
	var closed []string
	closing := func(name string) io.Closer {
		return closerFunc(func() error {
			closed = append(closed, name)
			return nil
		})
	}
	r := resources{
		filters: []io.Closer{closing("a Filter"), closing("another Filter")}, graphs: []io.Closer{closing("a supergraph"), closing("another supergraph")},
		models: []io.Closer{closing("a credential")}, log: slog.New(slog.DiscardHandler),
	}
	r.release()
	r.release()
	if want := []string{"another Filter", "a Filter", "a supergraph", "another supergraph", "a credential"}; !slices.Equal(closed, want) {
		t.Errorf("closed %q, want %q", closed, want)
	}

	sdl := shop(t)
	h := federationHarness(t)
	compiled := func() *Compiled {
		c := h.mustCompile(runPinning(t, h.tc.pipe, map[string]string{"shop.graphql": sdl},
			gateway(""), graphQLDoc("products"), graphQLDoc("reviews"), shopDoc("graph", sdl, "", "")), nil)
		if len(c.opened.graphs) != 1 {
			t.Fatalf("the compile has opened %d supergraphs, want that of the Route", len(c.opened.graphs))
		}
		c.opened.graphs = append(c.opened.graphs, closing("one more"))
		return c
	}
	closed = nil
	c := compiled()
	c.Discard()
	c.Discard()
	if !slices.Equal(closed, []string{"one more"}) {
		t.Errorf("Discard closed %q, want the supergraphs once", closed)
	}
	closed = nil
	c = compiled()
	c.Activate()
	c.Discard()
	if len(closed) != 0 {
		t.Errorf("Discard closed %q of a served snapshot", closed)
	}
}

// closerFunc is an io.Closer that calls itself.
type closerFunc func() error

// Close implements io.Closer.
func (f closerFunc) Close() error { return f() }

// TestSupergraphsShareWhatWasRead covers two Routes that pin one text: the Pipeline
// reads it once, for both, and for the Revision after it.
func TestSupergraphsShareWhatWasRead(t *testing.T) {
	sdl := shop(t)
	h := federationHarness(t)
	run := func(extra string) *pipeline.Result {
		return runPinning(t, h.tc.pipe, map[string]string{"shop.graphql": sdl},
			gateway(extra), graphQLDoc("products"), graphQLDoc("reviews"), shopDoc("a", sdl, "", ""), shopDoc("b", sdl, "", ""))
	}
	first, second := run(""), run("  limits:\n    maxResponseBodyBytes: 1024\n")
	pins := append(first.Validated.Bundle.Pins(), second.Validated.Bundle.Pins()...)
	if len(pins) != 4 {
		t.Fatalf("the two Bundles have %d pins, want 4", len(pins))
	}
	want, ok := first.Validated.Bundle.PinnedValue(pins[0].Field, pins[0].Content)
	if !ok {
		t.Fatal("the supergraph has no value")
	}
	for i, p := range pins {
		b := first.Validated.Bundle
		if i >= 2 {
			b = second.Validated.Bundle
		}
		if got, _ := b.PinnedValue(p.Field, p.Content); got != want {
			t.Errorf("Route %s has another value than the first", p.Resource.Name)
		}
	}
	if first.Validated.Revision.Digest == second.Validated.Revision.Digest {
		t.Error("the two Bundles are one Revision")
	}
	h.mustCompile(first, nil)
	h.mustCompile(second, nil)
}
