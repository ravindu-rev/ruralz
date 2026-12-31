// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgraph"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The Policies of a Route that takes GraphQL operations, validation.graphql above
// all, in the chain of a served Node
// (docs/architecture/07-multi-protocol.md "Depth, complexity and persisted
// queries").

// operationRules returns the validation.graphql Policy name with the JSON text
// config and the spec lines extra.
func operationRules(name, config, extra string) string {
	return policy(name, v1alpha1.PolicyTypeValidationGraphQL, config, extra)
}

// gqlText returns the operation of document in the text that a Node sends on.
func gqlText(t *testing.T, document string) string {
	t.Helper()
	o, err := (&gql.Request{Query: document}).Operation()
	if err != nil {
		t.Fatal(err)
	}
	return o.Text()
}

// nested returns a query of n levels, in normalized form.
func nested(n int) string { return "query" + strings.Repeat("{a", n) + strings.Repeat("}", n) }

// aliased returns a query with n aliases, in normalized form, and one more field.
func aliased(n int) string {
	var b strings.Builder
	for i := range n {
		b.WriteString("b" + strconv.Itoa(i) + ":a ")
	}
	return "query{" + b.String() + "a}"
}

// wide returns a query of n fields, in normalized form.
func wide(n int) string { return "query{" + strings.Repeat("a ", n-1) + "a}" }

// typesOfTypes returns a query for the types of a schema that goes on from a type to
// those of its fields n times, in normalized form.
func typesOfTypes(n int) string {
	return "query{__schema{types" + strings.Repeat("{fields{type", n) + "{name}" + strings.Repeat("}}", n) + "}}"
}

// TestOperationLimits covers the limits of a Route's operations: the defaults
// without a Policy, those of a Policy on the Route or on the Gateway, and of both.
// An operation at a limit goes on, one past it is refused with RZ-RT-033, in a
// POST as in a GET.
func TestOperationLimits(t *testing.T) {
	const introspection = "query{__schema{types{name}}}"
	// What the tools of clients read a schema with, in normalized form and without the
	// name that they give it.
	ofTools := gqlText(t, strings.Replace(mockgraph.Introspection(9), "query IntrospectionQuery", "query", 1))
	for _, tt := range []struct {
		name string
		// gateway and route are the configs of a Policy there, "" for none, and
		// lines further spec lines of the one of the Route.
		gateway, route, lines string
		exclude               bool
		at, over, text        string
	}{
		{name: "the depth by default", at: nested(12), over: nested(13), text: "13 levels deep, over the limit of 12"},
		{name: "the aliases by default", at: aliased(30), over: aliased(31), text: "31 aliases, over the limit of 30"},
		{name: "the fields by default", at: wide(1000), over: wide(1001), text: "1001 fields, over the limit of 1000"},
		{name: "introspection by default", at: introspection},
		{name: "what client tools read a schema with", at: ofTools},
		{name: "the levels beside introspection", route: `{maxDepth: 1}`, at: introspection, over: "query{__schema{types{name}}a{b}}", text: "2 levels deep, over the limit of 1"},
		{name: "the aliases of introspection", route: `{maxAliases: 1}`, at: "query{__schema{t:types{name}}}", over: "query{__schema{t:types{n:name}}}", text: "2 aliases, over the limit of 1"},
		{name: "the fields of introspection", route: `{maxFields: 3}`, at: introspection, over: "query{__schema{types{name kind}}}", text: "4 fields, over the limit of 3"},
		{name: "the lists of introspection by default", at: typesOfTypes(2), over: typesOfTypes(3), text: "3 deep, over the limit of 2"},
		{name: "the lists of introspection, which no Policy lets in", route: `{maxDepth: 100, maxFields: 5000}`, at: typesOfTypes(2), over: typesOfTypes(3), text: "3 deep, over the limit of 2"},
		{name: "maxDepth of the Route", route: `{maxDepth: 3}`, at: nested(3), over: nested(4), text: "4 levels deep, over the limit of 3"},
		{name: "maxDepth past the default", route: `{maxDepth: 20}`, at: nested(20), over: nested(21), text: "21 levels deep, over the limit of 20"},
		{name: "maxAliases of the Route", route: `{maxAliases: 0}`, at: aliased(0), over: aliased(1), text: "1 alias, over the limit of 0"},
		{name: "maxFields of the Route", route: `{maxFields: 4}`, at: wide(4), over: wide(5), text: "5 fields, over the limit of 4"},
		{name: "introspection off", route: `{introspection: false}`, at: "query{__typename}", over: introspection, text: "introspection"},
		{name: "a limit that needs a schema", route: `{maxComplexity: 1, defaultListSize: 1}`, at: nested(12)},
		{name: "another limit than the Policy sets", route: `{maxAliases: 0}`, at: nested(12), over: nested(13), text: "over the limit of 12"},
		{name: "maxDepth of the Gateway", gateway: `{maxDepth: 3}`, at: nested(3), over: nested(4), text: "over the limit of 3"},
		{name: "the Route in the place of the Gateway", gateway: `{maxDepth: 3}`, route: `{maxDepth: 5}`, at: nested(5), over: nested(6), text: "over the limit of 5"},
		{name: "the Gateway beside a Route Policy of another slot", gateway: `{maxDepth: 3}`, route: `{maxDepth: 5}`, lines: "  slot: own\n", at: nested(3), over: nested(4), text: "over the limit of 3"},
		{name: "a Route Policy of another slot beside the Gateway", gateway: `{maxDepth: 5}`, route: `{maxDepth: 3}`, lines: "  slot: own\n", at: nested(3), over: nested(4), text: "over the limit of 3"},
		{name: "a Route without the Policy of the Gateway", gateway: `{maxDepth: 3}`, exclude: true, at: nested(12), over: nested(13), text: "over the limit of 12"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newServed(t, nil, answered)
			gateway, route := "", ""
			docs := []string{graphUpstream("shop", "")}
			if tt.gateway != "" {
				gateway = attached("of-gateway")
				docs = append(docs, operationRules("of-gateway", tt.gateway, ""))
			}
			if tt.route != "" {
				route = attached("of-route")
				docs = append(docs, operationRules("of-route", tt.route, tt.lines))
			}
			if tt.exclude {
				route += "  excludePolicies:\n    - name: of-gateway\n"
			}
			n.apply(nil, append(docs, edge(gateway), graphRoute("graphql", route))...)

			if res := n.ask("/graphql", operation(tt.at, "")); res.Code != http.StatusOK {
				t.Fatalf("a POST at the limit answered %d %s", res.Code, res.Body)
			} else if got := n.one(); got.body != operation(tt.at, "") {
				t.Errorf("a POST at the limit went on as %s", got.body)
			}
			if res := n.get("/graphql?query=" + url.QueryEscape(tt.at)); res.Code != http.StatusOK {
				t.Fatalf("a GET at the limit answered %d %s", res.Code, res.Body)
			} else if got := n.one(); got.uri != "/graphql?query="+url.QueryEscape(tt.at) {
				t.Errorf("a GET at the limit went on as %s", got.uri)
			}
			if tt.over == "" {
				return
			}
			for how, res := range map[string]result{"POST": n.ask("/graphql", operation(tt.over, "")), "GET": n.get("/graphql?query=" + url.QueryEscape(tt.over))} {
				if message := n.wantRefused(res, http.StatusBadRequest, "RZ-RT-033"); !strings.Contains(message, tt.text) {
					t.Errorf("a %s past the limit is refused with %q, want %q in it", how, message, tt.text)
				}
			}
			if last := n.last(); last.Route != "graphql" || last.Code != "RZ-RT-033" {
				t.Errorf("the access record has Route %s and code %s", last.Route, last.Code)
			}
		})
	}
}

// TestOperationPolicyOfTheGateway covers a validation.graphql Policy on the
// Gateway of a Node that serves other Routes too: only the Routes with a graphql
// Upstream have it in their chain, so the body of another one goes on as it came,
// one that looks like an operation too, and so does a fixed operation, which is
// none of a client's.
func TestOperationPolicyOfTheGateway(t *testing.T) {
	n := newServed(t, nil, func(sent) reply { return jsonReply(`{"data":{"product":{"name":"Tea"}}}`) })
	n.apply(nil, edge(attached("strict")), operationRules("strict", `{maxDepth: 2, introspection: false, automaticPersistedQueries: false}`, ""),
		graphUpstream("shop", ""), webUpstream(), graphRoute("graphql", ""), fixedRoute(byID(), "", ""),
		resource("Route", "web", "  match:\n    path:\n      exact: /web\n  upstreams:\n    - name: web\n"))
	deep := `{"query": "{ a { b { c } } }"}`
	n.wantRefused(n.ask("/graphql", deep), http.StatusBadRequest, "RZ-RT-033")
	for _, tt := range []struct{ name, contentType, body string }{
		{"an operation past the limits", "application/json", deep},
		{"no operation", "application/json", `{ "a" : 1 }`},
		{"a list of operations", "application/json", `[` + deep + `]`},
		{"text", "text/plain", "{ a { b } }"},
	} {
		if res := n.ask("/web?query={a{b}}", tt.body, "Content-Type", tt.contentType); res.Code != http.StatusOK {
			t.Fatalf("%s: answered %d %s", tt.name, res.Code, res.Body)
		}
		if got := n.one(); got.body != tt.body || got.uri != "/web?query={a{b}}" {
			t.Errorf("%s: the http Upstream got %s with %s", tt.name, got.uri, got.body)
		}
	}
	if res := n.get("/products/7"); res.Code != http.StatusOK {
		t.Errorf("the fixed operation answered %d %s", res.Code, res.Body)
	}
}

// TestOperationPolicyWhen covers a request that the when of the Route's only
// validation.graphql Policy leaves out: the default limits hold for it, and the
// rules for persisted queries are the defaults.
func TestOperationPolicyWhen(t *testing.T) {
	const applies = "  when: \"'x-partner' in request.headers\"\n"
	hashOnly := "{" + persisted("{unknown}") + "}"
	for _, tt := range []struct {
		name, config string
		with, body   string // a header field name and the request body
		status       int
		code, text   string // "" for an operation that goes on
	}{
		{"a stricter Policy that applies", `{maxDepth: 3}`, "X-Partner", operation(nested(4), ""), 400, "RZ-RT-033", "limit of 3"},
		{"a stricter Policy that does not", `{maxDepth: 3}`, "X-Other", operation(nested(12), ""), 200, "", ""},
		{"the default limit in its place", `{maxDepth: 3}`, "X-Other", operation(nested(13), ""), 400, "RZ-RT-033", "limit of 12"},
		{"a laxer Policy that applies", `{maxDepth: 20}`, "X-Partner", operation(nested(20), ""), 200, "", ""},
		{"a laxer Policy that does not", `{maxDepth: 20}`, "X-Other", operation(nested(13), ""), 400, "RZ-RT-033", "limit of 12"},
		{"introspection where the Policy does not apply", `{introspection: false}`, "X-Other", operation("{__schema{types{name}}}", ""), 200, "", ""},
		{"a hash where the Policy applies", `{automaticPersistedQueries: false}`, "X-Partner", hashOnly, 200, gql.CodeQueryNotSupported, "PersistedQueryNotSupported"},
		{"a hash where it does not", `{automaticPersistedQueries: false}`, "X-Other", hashOnly, 200, gql.CodeQueryNotFound, "PersistedQueryNotFound"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newServed(t, nil, answered)
			n.apply(nil, edge(""), graphUpstream("shop", ""), operationRules("rules", tt.config, applies), graphRoute("graphql", attached("rules")))
			res := n.ask("/graphql", tt.body, tt.with, "1")
			if tt.code == "" {
				if got := n.ups.take(); res.Code != tt.status || len(got) != 1 {
					t.Fatalf("answered %d %s after %d requests, want %d after one", res.Code, res.Body, len(got), tt.status)
				}
				return
			}
			if message := n.wantRefused(res, tt.status, tt.code); !strings.Contains(message, tt.text) {
				t.Errorf("the message is %q, want %q in it", message, tt.text)
			}
		})
	}
}

// TestOperationRefusalOrder covers which of several Policies answers a request
// that more than one refuses: those of onRequestHeaders before anybody reads the
// operation, by their class, then the request that is none, then the types of
// onRequestBody in the order of the chain. Fields that a Policy adds to every
// response are on the answer of each.
func TestOperationRefusalOrder(t *testing.T) {
	const deep = `{"query":"{a{b}}","variables":{}}`
	docs := []string{
		edge(attached("origins")), graphUpstream("shop", ""),
		policy("origins", v1alpha1.PolicyTypeCORS, `{allowOrigins: ["https://shop.example"], allowMethods: [POST]}`, ""),
		policy("keys", v1alpha1.PolicyTypeAuthAPIKey, `{header: x-api-key}`, ""),
		policy("partners", v1alpha1.PolicyTypeAuthzCEL, `{rule: "'x-partner' in request.headers"}`, ""),
		policy("rate", v1alpha1.PolicyTypeRateLimit, `{limits: [{requests: 1, window: 1h, burst: 1}], localOnly: true}`, ""),
		operationRules("rules", `{maxDepth: 1}`, ""),
		policy("shape", v1alpha1.PolicyTypeValidationJSONSchema, `{schema: {required: [operationName]}}`, ""),
		policy("mark", v1alpha1.PolicyTypeHeaders, `{response: {set: [{name: X-Served-By, value: ruralz}]}}`, ""),
	}
	for _, tt := range []struct {
		name     string
		policies []string
		body     string
		before   int // requests that the Rate Limit has let through
		status   int
		code     string
	}{
		{"no credential", []string{"rules", "rate", "partners", "keys"}, `{`, 1, 401, "RZ-AUTH-001"},
		{"not authorized", []string{"rules", "rate", "partners"}, `{`, 1, 403, "RZ-AUTH-010"},
		{"over the Rate Limit", []string{"rules", "rate"}, `{`, 1, 429, "RZ-RL-001"},
		{"no request", []string{"shape", "rules", "rate"}, `{`, 0, 400, "RZ-RT-028"},
		{"no operation", []string{"shape", "rules", "rate"}, `{"query":"{a"}`, 0, 400, "RZ-RT-033"},
		{"an operation past a limit, first in the chain", []string{"rules", "shape"}, deep, 0, 400, "RZ-RT-033"},
		{"an operation past a limit, second in the chain", []string{"shape", "rules"}, deep, 0, 400, "RZ-RT-009"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newServed(t, nil, answered)
			n.apply(nil, append(docs, graphRoute("graphql", attached(append(tt.policies, "mark")...)))...)
			ask := func(body string) result {
				return n.ask("/graphql", body, "Origin", "https://shop.example")
			}
			for range tt.before {
				ask(`{"query":"{a}"}`)
			}
			n.ups.take()
			res := ask(tt.body)
			if got := n.last(); res.Code != tt.status || got.Code != tt.code || got.Route != "graphql" {
				t.Errorf("answered %d with %s on Route %s, want %d with %s: %s", res.Code, got.Code, got.Route, tt.status, tt.code, res.Body)
			}
			if got := n.ups.take(); len(got) != 0 {
				t.Errorf("a refused request reached the Upstream: %+v", got)
			}
			if h := res.Header(); h.Get("Access-Control-Allow-Origin") != "https://shop.example" || h.Get("X-Served-By") != "ruralz" {
				t.Errorf("the answer has the fields %v, want those of the cors and the headers Policy", h)
			}
		})
	}
}

// TestRefusedOperationsCount covers what an operation that the checks refuse costs
// its client: a token of the Rate Limit, as any other request.
func TestRefusedOperationsCount(t *testing.T) {
	n := newServed(t, nil, answered)
	n.apply(nil, edge(""), graphUpstream("shop", ""), graphRoute("graphql", attached("rate")),
		policy("rate", v1alpha1.PolicyTypeRateLimit, `{limits: [{requests: 2, window: 1h, burst: 2}], localOnly: true}`, ""))
	n.wantRefused(n.ask("/graphql", operation(nested(13), "")), http.StatusBadRequest, "RZ-RT-033")
	if res := n.ask("/graphql", operation("{a}", "")); res.Code != http.StatusOK {
		t.Fatalf("the second request answered %d %s", res.Code, res.Body)
	}
	wantProblem(t, n.ask("/graphql", operation("{a}", "")), http.StatusTooManyRequests, "RZ-RL-001")
}

// pinnedDocuments returns the file of the trusted documents and the config of a
// validation.graphql Policy that pins it.
func pinnedDocuments(t *testing.T, documents ...string) (files map[string]string, config string) {
	t.Helper()
	list := map[string]string{}
	for _, d := range documents {
		list[gql.Hash(d)] = d
	}
	b, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{"trusted.documents": string(b)}, `{trustedDocuments: {file: trusted.documents, digest: "` + revision.Sum(b).String() + `"}}`
}

// TestTrustedDocuments covers a Route whose Policy pins the documents that run:
// each by its hash or by its exact text, and no other one, whatever a client or a
// Policy makes of it. A Hot Reload brings another list.
func TestTrustedDocuments(t *testing.T) {
	const get, all = "query Get($id: ID!) {\n  product(id: $id) { name }\n}", "{ products { name } }"
	const sent = `{"query":"query Get($id:ID!){product(id:$id){name}}","operationName":"Get","variables":{"id":"7"}}`
	const variables = `"variables":{"id":"7"}`
	n := newServed(t, nil, answered)
	serve := func(documents ...string) {
		t.Helper()
		files, config := pinnedDocuments(t, documents...)
		n.apply(files, edge(""), graphUpstream("shop", ""), operationRules("pinned", config, ""),
			policy("rename", v1alpha1.PolicyTypeTransformRequest, `{set: [{target: body, name: query, valueExpression: "\"{secrets}\""}]}`, "  when: \"'x-rename' in request.headers\"\n"),
			graphRoute("graphql", attached("pinned", "rename")), graphRoute("open", ""))
	}
	serve(get, all)
	for _, tt := range []struct{ name, body string }{
		{"by its hash", `{` + persisted(get) + `,` + variables + `}`},
		{"by its text", operation(get, `,`+variables)},
		{"by both", operation(get, `,`+variables+`,`+persisted(get))},
	} {
		if res := n.ask("/graphql", tt.body); res.Code != http.StatusOK {
			t.Fatalf("a trusted document %s answered %d %s", tt.name, res.Code, res.Body)
		}
		if got := n.one(); got.body != sent {
			t.Errorf("a trusted document %s went on as %s, want %s", tt.name, got.body, sent)
		}
	}
	extensions := func(document string) string {
		return url.QueryEscape(strings.TrimPrefix(persisted(document), `"extensions":`))
	}
	if res := n.get("/graphql?variables=" + url.QueryEscape(`{"id":"7"}`) + "&extensions=" + extensions(get)); res.Code != http.StatusOK {
		t.Fatalf("a trusted document by its hash in a GET answered %d %s", res.Code, res.Body)
	}
	if got, _ := url.ParseQuery(strings.TrimPrefix(n.one().uri, "/graphql?")); got.Get("query") != "query Get($id:ID!){product(id:$id){name}}" || got.Get("extensions") != "" {
		t.Errorf("a trusted document by its hash in a GET went on as %v", got)
	}

	for _, tt := range []struct{ name, body, text string }{
		{"another document", operation("{secrets}", ""), "trusted"},
		{"the document in other blanks", operation("{products{name}}", ""), "trusted"},
		{"the hash of another document", `{` + persisted("{secrets}") + `}`, "trusted"},
		{"another document with its hash", operation("{secrets}", `,`+persisted("{secrets}")), "trusted"},
	} {
		if message := n.wantRefused(n.ask("/graphql", tt.body), http.StatusBadRequest, "RZ-RT-033"); !strings.Contains(message, tt.text) {
			t.Errorf("%s is refused with %q, want %q in it", tt.name, message, tt.text)
		}
	}
	n.wantRefused(n.ask("/graphql", operation(all, ""), "X-Rename", "1"), http.StatusBadRequest, "RZ-RT-033")
	// Nothing that a client sent registered, on a Route that would take it either.
	for _, document := range []string{get, "{secrets}"} {
		n.wantRefused(n.ask("/open", `{`+persisted(document)+`}`), http.StatusOK, gql.CodeQueryNotFound)
	}

	serve(all)
	n.wantRefused(n.ask("/graphql", `{`+persisted(get)+`,`+variables+`}`), http.StatusBadRequest, "RZ-RT-033")
	n.wantRefused(n.ask("/graphql", operation(get, `,`+variables)), http.StatusBadRequest, "RZ-RT-033")
	if res := n.ask("/graphql", `{`+persisted(all)+`}`); res.Code != http.StatusOK {
		t.Errorf("a document of the new list answered %d %s", res.Code, res.Body)
	}
}

// TestPersistedQueries covers the documents that clients leave on a Node: asked for
// where the Node does not know one, taken with a request that the chain lets
// through, and run by its hash from then on, on every Route that takes them, under
// the limits of that Route, across a Hot Reload.
func TestPersistedQueries(t *testing.T) {
	const document, sent = "{ me { id name } }", `{"query":"query{me{id name}}"}`
	hashOnly, whole := `{`+persisted(document)+`}`, operation(document, `,`+persisted(document))
	n := newServed(t, nil, answered)
	serve := func() {
		n.apply(nil, edge(""), graphUpstream("shop", ""),
			policy("partners", v1alpha1.PolicyTypeAuthzCEL, `{rule: "'x-partner' in request.headers"}`, ""),
			policy("late", v1alpha1.PolicyTypeValidationJSONSchema, `{schema: {required: [operationName]}}`, ""),
			operationRules("off", `{automaticPersistedQueries: false}`, ""), operationRules("flat", `{maxDepth: 1}`, ""),
			graphRoute("graphql", ""), graphRoute("partners", attached("partners")), graphRoute("late", attached("late")),
			graphRoute("off", attached("off")), graphRoute("flat", attached("flat")))
	}
	serve()
	runs := func(how string, res result) {
		t.Helper()
		if res.Code != http.StatusOK {
			t.Fatalf("%s: answered %d %s", how, res.Code, res.Body)
		}
		if got := n.one(); got.body != sent {
			t.Errorf("%s: the Upstream got %s, want %s", how, got.body, sent)
		}
	}
	unknown := func(how string) {
		t.Helper()
		res := n.ask("/graphql", hashOnly)
		if message := n.wantRefused(res, http.StatusOK, gql.CodeQueryNotFound); message != "PersistedQueryNotFound" {
			t.Errorf("%s: the message is %q", how, message)
		}
		if got := res.Header().Get("Cache-Control"); got != noStore {
			t.Errorf("%s: Cache-Control = %q, want %s", how, got, noStore)
		}
	}
	unknown("before anybody sent it")

	// A document registers with a request that nothing refuses, and with its hash.
	if res := n.ask("/partners", whole); res.Code != http.StatusForbidden {
		t.Fatalf("a client that is not authorized: answered %d %s", res.Code, res.Body)
	}
	unknown("after a client that is not authorized")
	n.wantRefused(n.ask("/flat", whole), http.StatusBadRequest, "RZ-RT-033")
	unknown("after a request past a limit")
	if res := n.ask("/late", whole); res.Code != http.StatusBadRequest {
		t.Fatalf("a request that a Policy behind the checks refuses: answered %d %s", res.Code, res.Body)
	}
	unknown("after a Policy behind the checks")
	runs("a document on a Route that registers none", n.ask("/off", whole))
	unknown("after a Route that registers none")
	runs("a document without its hash", n.ask("/graphql", operation(document, "")))
	unknown("after a document without its hash")
	n.wantRefused(n.ask("/graphql", operation("{other}", `,`+persisted(document))), http.StatusBadRequest, "RZ-RT-033")
	unknown("after another document under its hash")

	runs("a document with its hash", n.ask("/graphql", whole))
	runs("the hash alone", n.ask("/graphql", hashOnly))
	runs("the hash alone on another Route", n.ask("/partners", hashOnly, "X-Partner", "1"))
	if res := n.get("/graphql?extensions=" + url.QueryEscape(strings.TrimPrefix(persisted(document), `"extensions":`))); res.Code != http.StatusOK {
		t.Fatalf("the hash alone in a GET: answered %d %s", res.Code, res.Body)
	} else if got := n.one(); got.uri != "/graphql?query="+url.QueryEscape("query{me{id name}}") {
		t.Errorf("the hash alone in a GET went on as %s", got.uri)
	}
	n.wantRefused(n.ask("/flat", hashOnly), http.StatusBadRequest, "RZ-RT-033")
	if message := n.wantRefused(n.ask("/off", hashOnly), http.StatusOK, gql.CodeQueryNotSupported); message != "PersistedQueryNotSupported" {
		t.Errorf("the message is %q", message)
	}

	serve()
	n.clk.Advance(time.Hour)
	runs("the hash alone after a Hot Reload", n.ask("/graphql", hashOnly))
}

// TestLongPersistedQuery covers the bound of what a client may leave on the Node: a
// document of 64 KiB registers, and one of a byte more runs without.
func TestLongPersistedQuery(t *testing.T) {
	n := newServed(t, nil, answered)
	n.apply(nil, edge(""), graphUpstream("shop", ""), graphRoute("graphql", ""))
	for _, over := range []int{0, 1} {
		document := "{ a }#"
		document += strings.Repeat("x", gql.MaxRegisteredBytes+over-len(document))
		if res := n.ask("/graphql", operation(document, `,`+persisted(document))); res.Code != http.StatusOK {
			t.Fatalf("a document of %d bytes answered %d %s", len(document), res.Code, res.Body)
		}
		if got := n.one(); got.body != `{"query":"query{a}"}` {
			t.Errorf("a document of %d bytes went on as %s", len(document), got.body)
		}
		res := n.ask("/graphql", `{`+persisted(document)+`}`)
		if over > 0 {
			n.wantRefused(res, http.StatusOK, gql.CodeQueryNotFound)
		} else if got := n.ups.take(); res.Code != http.StatusOK || len(got) != 1 {
			t.Errorf("the hash of a document of %d bytes answered %d %s", len(document), res.Code, res.Body)
		}
	}
}
