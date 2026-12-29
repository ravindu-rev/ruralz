// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/composition"
	"github.com/ravindu-rev/ruralz/internal/gateway/graphql"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// graphQLDoc returns the graphql Upstream name.
func graphQLDoc(name string) string {
	return doc("Upstream", name, "  protocol: graphql\n  endpoints:\n    - address: \"127.0.0.1:9300\"\n")
}

// TestServingGraphQL covers a Route to graphql Upstreams: one PassThrough reads
// its requests before the first onRequestBody Policy, for which their bodies are
// gated, and sends them on, and it serves the sessions of clients. The Decoder refuses a
// body that is no strict JSON itself, a subscription may take an hour, and the Route has
// the mirrors that it names, as one to http Upstreams has.
func TestServingGraphQL(t *testing.T) {
	h := servingHarness(t)
	s := h.mustCompile(h.validate(
		gateway(attach("limits")), graphQLDoc("shop"), graphQLDoc("stock"), upstreamDoc("orders", "127.0.0.1:9001", ""),
		routeDoc("graph", "/graph", "shop", "    - name: stock\n  mirrors:\n    - {upstream: stock, percent: 30, maxInFlight: 5}\n    - upstream: shop\n"+attach("rule")),
		routeDoc("web", "/web", "orders", "  mirrors:\n    - upstream: orders\n"+attach("rule")),
		policyDoc("limits", "validation.graphql", `{"maxDepth":3}`, ""),
		policyDoc("rule", "authz.cel", `{"rule":"request.body != null"}`, ""),
	), nil).Snapshot
	rt := routeOf(t, s, "graph")
	p, ok := rt.Forward.(*graphql.PassThrough)
	if !ok || rt.Decoder != snapshot.Decoder(p) || rt.Upgrade == nil || rt.Calls != nil {
		t.Errorf("Route graph is served by Forward %T, Decoder %T, Upgrade %v, Calls %v; want one PassThrough and its sessions", rt.Forward, rt.Decoder, rt.Upgrade, rt.Calls)
	}
	if rt.Protocol != v1alpha1.UpstreamProtocolGraphQL || rt.Timeout != 15*time.Second || rt.StreamTimeout != time.Hour {
		t.Errorf("Route graph: protocol %s, timeouts %v and %v; want graphql, 15 s and an hour", rt.Protocol, rt.Timeout, rt.StreamTimeout)
	}
	if want := (snapshot.BodyNeeds{RequestGate: true, DecodedJSON: true}); rt.Body != want {
		t.Errorf("Route graph: Body = %+v, want %+v", rt.Body, want)
	}
	web := routeOf(t, s, "web")
	if got, want := mirrorsOfRoute(rt), []string{"shop 100 1000", "stock 30 5"}; !slices.Equal(got, want) {
		t.Errorf("Route graph has the mirrors %q, want %q", got, want)
	}
	if got, want := mirrorsOfRoute(web), []string{"orders 100 1000"}; !slices.Equal(got, want) || !web.Body.StrictJSON {
		t.Errorf("Route web has the mirrors %q and Body %+v, want %q and strict JSON", got, web.Body, want)
	}
	for name, want := range map[string]int{"graph": 2, "web": 1} {
		if got := routeOf(t, s, name).Chain.Policies; len(got) != want {
			t.Errorf("Route %s runs %d Policies, want %d: that of the Gateway applies to Routes that serve GraphQL alone", name, len(got), want)
		}
	}
	if got := match(t, s, "http", http.MethodPost, "/graph"); got != "graph" {
		t.Errorf("matched %q, want graph", got)
	}
}

// TestServingGraphQLRefusals covers what keeps a Route to graphql Upstreams from
// being compiled: the refusal of its forwarder, at the Route; and a
// validation.graphql Policy whose Filter has no rules for operations, a fault of
// the release.
func TestServingGraphQLRefusals(t *testing.T) {
	h := servingHarness(t)
	docs := []string{
		gateway(""), graphQLDoc("shop"), routeDoc("a", "/a", "shop", attach("limits")),
		policyDoc("limits", "validation.graphql", `{}`, ""),
	}
	res := h.validate(docs...)
	// Edit the typed view the compiler reads, past validation.
	a, _ := res.Validated.Bundle.Route("a")
	a.Spec.Upstreams = append(a.Spec.Upstreams, a.Spec.Upstreams[0])
	if got := h.rejects(res); len(got) != 1 || !strings.Contains(got[0], `error RZ-CFG-005 Route/a spec.upstreams: Route "a": upstreams names Upstream "shop" twice`) {
		t.Errorf("findings %q, want RZ-CFG-005 at the Route", got)
	}

	d := h.deps
	d.Filters = filter.NewRegistry(map[v1alpha1.PolicyType]filter.Factory{v1alpha1.PolicyTypeValidationGraphQL: plainFactory{}})
	c, err := New(d)
	if err != nil {
		t.Fatal(err)
	}
	h.comp = c
	if c, ds, err := h.compile(h.validate(docs...), nil); c != nil || len(ds) != 0 || err == nil || !strings.Contains(err.Error(), `the Filter of Policy "limits" is a compile.plainFilter, which has no rules for operations`) {
		t.Errorf("Compile = %v, %s, %v; want a fault that names the Policy", c, text(ds), err)
	}
}

// operationDoc returns the Route name on /name to the graphql Upstream shop, with a
// fixed operation whose variable id has the value of expression.
func operationDoc(name, expression, extra string) string {
	return routeDoc(name, "/"+name, "shop", "  graphql:\n    operation:\n      document: 'query($id: ID) { node(id: $id) { id } }'\n      variables:\n        id: '"+expression+"'\n      target: node.id\n"+extra)
}

// TestServingFixedOperation covers a Route with a fixed operation: a composition of
// one leg answers it, and nothing reads the client's request as GraphQL. Its body is
// gated, and held to strict JSON, for a variable or a Policy that reads it, and for
// no other reason: the validation.graphql Policies have checked the operation when
// the Bundle was validated. The Route has the mirrors that it names, for the one
// request that the operation becomes, and says so where that changes something.
func TestServingFixedOperation(t *testing.T) {
	h := servingHarness(t)
	s := h.mustCompile(h.validate(
		gateway(attach("limits")), graphQLDoc("shop"), graphQLDoc("stock"),
		operationDoc("path", `request.path`, "  mirrors:\n    - upstream: stock\n"+attach("own")),
		operationDoc("body", `request.body.id`, ""),
		operationDoc("rule", `request.path`, attach("rule")),
		strings.Replace(operationDoc("change", `request.path`, ""), "'query($id: ID)", "'mutation($id: ID)", 1),
		policyDoc("limits", "validation.graphql", `{"maxDepth":3}`, ""), policyDoc("own", "validation.graphql", `{"maxDepth":4}`, "  slot: own\n"),
		policyDoc("rule", "authz.cel", `{"rule":"request.body != null"}`, ""),
	), nil).Snapshot
	for name, want := range map[string]snapshot.BodyNeeds{
		"path":   {},
		"body":   {RequestGate: true, StrictJSON: true},
		"rule":   {RequestGate: true, StrictJSON: true},
		"change": {},
	} {
		rt := routeOf(t, s, name)
		if _, ok := rt.Forward.(*composition.Composition); !ok || rt.Decoder != nil || rt.Upgrade != nil || rt.Calls != nil {
			t.Errorf("Route %s is served by Forward %T, Decoder %T, Upgrade %v, Calls %v; want a composition", name, rt.Forward, rt.Decoder, rt.Upgrade, rt.Calls)
		}
		if rt.Body != want {
			t.Errorf("Route %s: Body = %+v, want %+v", name, rt.Body, want)
		}
		if rt.Protocol != v1alpha1.UpstreamProtocolGraphQL {
			t.Errorf("Route %s: protocol %s, want graphql", name, rt.Protocol)
		}
		if want := name == "change"; rt.Mutates != want {
			t.Errorf("Route %s: Mutates = %t, want %t", name, rt.Mutates, want)
		}
	}
	if got, want := mirrorsOfRoute(routeOf(t, s, "path")), []string{"stock 100 1000"}; !slices.Equal(got, want) {
		t.Errorf("Route path has the mirrors %q, want %q", got, want)
	}
}

// TestSessionRoutes covers the Routes that get the label sets of the operations of GraphQL
// sessions: those with the operations of clients, in either mode, which a GET can open a
// session on.
func TestSessionRoutes(t *testing.T) {
	sdl := shop(t)
	on := func(name, methods string) string {
		return doc("Route", name, "  match:\n    path:\n      prefix: /"+name+"\n"+methods+"  upstreams:\n    - name: shop\n")
	}
	h := federationHarness(t)
	h.mustCompile(runPinning(t, h.tc.pipe, map[string]string{"shop.graphql": sdl},
		gateway(""), graphQLDoc("shop"), graphQLDoc("products"), graphQLDoc("reviews"), upstreamDoc("orders", "127.0.0.1:9001", ""),
		on("any", ""), on("both", "    methods: [POST, GET]\n"), on("posts", "    methods: [POST]\n"), operationDoc("fixed", "request.path", ""),
		shopDoc("federated", sdl, "", ""), shopDoc("composed", sdl, shopOperation("request.path"), ""),
		routeDoc("web", "/web", "orders", ""), redirectRouteDoc("    prefix: /v2\n"),
	), nil)
	got := h.meter.lastShape(t).SessionRoutes
	slices.Sort(got)
	if want := []string{"any", "both", "federated"}; !slices.Equal(got, want) {
		t.Errorf("SessionRoutes = %v, want %v", got, want)
	}
}

// TestOperationRoutes: validation and the Router read match.graphql alike. Routes that
// differ in it alone stand beside each other in every combination of its members, and an
// operation goes to the one that says most of it, whatever the names of the Routes are. Two
// Routes with the same members are RZ-CFG-023, so no Router ever has to choose between them
// (docs/architecture/03-data-plane.md "Precedence").
func TestOperationRoutes(t *testing.T) {
	h := servingHarness(t)
	route := func(name, match string) string {
		if match != "" {
			match = "    graphql: " + match + "\n"
		}
		return doc("Route", name, "  match:\n    path:\n      exact: /graphql\n"+match+"  upstreams:\n    - name: shop\n")
	}
	// The Routes in their order, the first highest.
	matches := []string{"{operationType: query, operationName: Orders}", "{operationName: Orders}", "{operationType: query}", "{}", ""}
	for _, names := range []string{"abcde", "edcba"} {
		docs := []string{gateway(""), graphQLDoc("shop")}
		for i, m := range matches {
			docs = append(docs, route(names[i:i+1], m))
		}
		s := h.mustCompile(h.validate(docs...), nil).Snapshot
		for i, op := range []snapshot.Operation{
			{Selector: gql.Selector{Type: syntax.Query, Name: "Orders"}},
			{Selector: gql.Selector{Type: syntax.Mutation, Name: "Orders"}},
			{Selector: gql.Selector{Type: syntax.Query, Name: "Items"}},
			{Selector: gql.Selector{Type: syntax.Mutation}},
			{None: true},
		} {
			op.Read, op.Known = true, gql.Needs{Type: true, Name: true}
			header := http.Header{}
			res := s.Routers["http"].Match(&snapshot.MatchRequest{
				Host: "shop.example", Path: "/graphql", Method: http.MethodPost, Header: header, Operation: op,
				Vars: &expr.Vars{Request: &expr.Request{Method: http.MethodPost, Host: "shop.example", Path: "/graphql", Header: header}, Now: t0},
			}, nil)
			if res.Route < 0 || s.Routes[res.Route].Name != names[i:i+1] || res.Err != nil {
				t.Errorf("with the names %s operation %+v gets %+v, want the Route with match.graphql %q", names, op.Selector, res, matches[i])
			}
		}
	}
	for _, m := range matches {
		bundle := strings.Join([]string{gateway(""), graphQLDoc("shop"), route("a", m), route("b", m)}, "---\n")
		res, err := h.tc.pipe.Run(t.Context(), pipeline.Request{Source: loader.Source{FS: fstest.MapFS{"ruralz.yaml": {Data: []byte(bundle)}}, Path: "."}})
		if err != nil {
			t.Fatal(err)
		}
		if ds := res.Diagnostics; res.Validated != nil || len(ds) != 1 || ds[0].Code != "RZ-CFG-023" {
			t.Errorf("two Routes with match.graphql %q give %q, want RZ-CFG-023 alone", m, lines(ds))
		}
	}
}

// TestServingFixedOperationRefusals covers what keeps a fixed operation from being
// compiled, each at its own field.
func TestServingFixedOperationRefusals(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(o *v1alpha1.GraphQLOperation)
		want string
	}{
		{"an expression", func(o *v1alpha1.GraphQLOperation) { o.Variables["id"] = "request.none" }, "error RZ-CFG-014 Route/a spec.graphql.operation.variables.id: "},
		{"the document", func(o *v1alpha1.GraphQLOperation) { o.Document = "query{" }, "spec.graphql.operation.document: "},
		{"the target", func(o *v1alpha1.GraphQLOperation) { o.Target = "a..b" }, "spec.graphql.operation.target: "},
		{"a variable that is not declared", func(o *v1alpha1.GraphQLOperation) { o.Document = "{me{id}}" }, `spec.graphql.operation.variables: graphql: the operation of Route "a" declares no variable "id"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := servingHarness(t)
			res := h.validate(gateway(""), graphQLDoc("shop"), operationDoc("a", `request.path`, ""))
			// Edit the typed view the compiler reads, past validation.
			a, _ := res.Validated.Bundle.Route("a")
			tt.edit(a.Spec.GraphQL.Operation)
			c, ds, err := h.compile(res, nil)
			got := text(ds)
			if err != nil {
				got += err.Error()
			}
			if c != nil || !strings.Contains(got, tt.want) {
				t.Errorf("Compile = %v, %s; want %q", c, got, tt.want)
			}
		})
	}
}

// TestMatchDocuments covers where a Node finds the document of a hash before it
// knows the Route (snapshot.Snapshot.Documents): what clients registered and every
// map of trusted documents that a Route has, each once, but only where a Route
// matches by the operation. Nobody asks elsewhere.
func TestMatchDocuments(t *testing.T) {
	const here, there, unused, registered = "query Here{me{id}}", "query There{me{id}}", "query Unused{me{id}}", "query Registered{me{id}}"
	files, pins := map[string]string{}, map[string]string{}
	for name, document := range map[string]string{"here": here, "there": there, "unused": unused} {
		list, err := json.Marshal(map[string]string{gql.Hash(document): document})
		if err != nil {
			t.Fatal(err)
		}
		files[name+".documents"] = string(list)
		pins[name] = `{"trustedDocuments":{"file":"` + name + `.documents","digest":"` + pinnedDigest(string(list)) + `"}}`
	}
	compiled := func(h *harness, match string) *snapshot.Snapshot {
		return h.mustCompile(runPinning(t, h.tc.pipe, files,
			gateway(attach("all")), graphQLDoc("shop"),
			doc("Route", "a", "  match:\n    path:\n      prefix: /\n"+match+"  upstreams:\n    - name: shop\n"+attach("same", "own", "limits")),
			doc("Route", "b", "  match:\n    path:\n      prefix: /b\n  upstreams:\n    - name: shop\n"),
			policyDoc("all", "validation.graphql", pins["here"], ""), policyDoc("same", "validation.graphql", pins["here"], "  slot: same\n"),
			policyDoc("own", "validation.graphql", pins["there"], "  slot: own\n"), policyDoc("limits", "validation.graphql", `{"maxDepth":9}`, "  slot: limits\n"),
			policyDoc("nowhere", "validation.graphql", pins["unused"], ""),
		), nil).Snapshot
	}
	h := servingHarness(t)
	if s := compiled(h, ""); s.Documents != nil {
		t.Errorf("without match.graphql the documents are %v, want none", s.Documents)
	}
	s := compiled(h, "    graphql: {operationName: Here}\n")
	docs, ok := s.Documents.(gql.AnyOf)
	if !ok || len(docs) != 3 || docs[0] != gql.Documents(h.comp.documents) {
		t.Fatalf("the documents are %v, want those of the Node's clients and two maps", s.Documents)
	}
	if err := h.comp.documents.Register(t.Context(), gql.Hash(registered), registered); err != nil {
		t.Fatal(err)
	}
	for document, want := range map[string]bool{here: true, there: true, registered: true, unused: false} {
		if got, known, err := s.Documents.Document(t.Context(), gql.Hash(document)); known != want || err != nil || want && got != document {
			t.Errorf("Document(hash of %q) = %q, %t, %v; want it known: %t", document, got, known, err, want)
		}
	}
}
