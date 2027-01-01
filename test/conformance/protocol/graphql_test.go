// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgraph"
	"github.com/ravindu-rev/ruralz/internal/testkit/otlpsink"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// Documents of the rules of GraphQL Routes.
const (
	graphQLDoc    = "docs/architecture/07-multi-protocol.md#graphql"
	graphQLForms  = "docs/architecture/07-multi-protocol.md#reading-a-request"
	graphQLText   = "docs/architecture/07-multi-protocol.md#reading-a-document"
	graphQLFixed  = "docs/architecture/07-multi-protocol.md#fixed-operations"
	graphQLSelect = "docs/architecture/07-multi-protocol.md#route-selection-by-operation"
	graphQLRules  = "docs/architecture/07-multi-protocol.md#depth-complexity-and-persisted-queries"
	signalsDoc    = "docs/architecture/10-observability.md#observability-principles"
	spansDoc      = "docs/architecture/10-observability.md#span-model"
)

// graphQLRoutes returns the item whose release serves GraphQL Routes.
func graphQLRoutes() milestone.Item {
	return milestone.Item{Milestone: 3, Track: milestone.GRPCGraphQL}
}

const (
	// trustedFile is the path under which the operations Bundle pins its trusted
	// documents.
	trustedFile = "trusted/documents.map"
	// routedBytes is how much of a body the Router reads for an operation, and
	// routedWait how long it waits for that.
	routedBytes = 64 << 10
	routedWait  = time.Second
	// maxPersisted is the longest document that a client may leave on a Node, and
	// persistedBytes how much of them the Node keeps.
	maxPersisted   = 64 << 10
	persistedBytes = 32 << 20
	// routeField is the field that names the Route of an answer, and changeField that of a
	// request that runs a mutation.
	routeField  = "X-Route"
	changeField = "X-Change"
	// nobodyAddress is the Endpoint of an Upstream that nobody answers for.
	nobodyAddress = "127.0.0.1:1"
)

// Media types of a GraphQL result, the second for a client that does not ask for
// the first.
const (
	resultType = "application/graphql-response+json"
	jsonType   = "application/json"
)

// operationSeen is what a GraphQL service reads of a request.
type operationSeen struct {
	Query         string          `json:"query"`
	OperationName string          `json:"operationName,omitempty"`
	Variables     json.RawMessage `json:"variables,omitempty"`
}

// result returns the result of the origin's GraphQL service for o: what it read,
// and the product of the variable id.
func (o operationSeen) result() string {
	var v struct{ ID any }
	_ = json.Unmarshal(o.Variables, &v)
	b, err := json.Marshal(map[string]any{"data": map[string]any{"read": o, "product": map[string]any{"id": v.ID, "name": "Tea"}}})
	if err != nil {
		return err.Error()
	}
	return string(b)
}

// Names of operations that the origin's GraphQL service gives another answer.
const (
	// partialOperation lacks a part of its data, failedOperation all of it,
	// refusedOperation is answered with 400, and textOperation with no result.
	partialOperation = "Partial"
	failedOperation  = "Failed"
	refusedOperation = "Refused"
	textOperation    = "Text"
)

// graphQLService answers as a GraphQL service over HTTP, which reads a request with
// the JSON package and the query string reader of the standard library. A cache may
// keep its answers.
func graphQLService(w http.ResponseWriter, r *http.Request, body []byte) {
	var o operationSeen
	switch r.Method {
	case http.MethodPost:
		if err := json.Unmarshal(body, &o); err != nil {
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
			return
		}
	default:
		q := r.URL.Query()
		o = operationSeen{Query: q.Get("query"), OperationName: q.Get("operationName")}
		if v := q.Get("variables"); v != "" {
			o.Variables = json.RawMessage(v)
		}
	}
	w.Header().Set("Content-Type", resultType)
	w.Header().Set("Cache-Control", "max-age=60")
	switch o.OperationName {
	case partialOperation:
		_, _ = io.WriteString(w, `{"data":{"product":{"id":"7","name":null}},"errors":[{"message":"no name","path":["product","name"]}]}`)
	case failedOperation:
		_, _ = io.WriteString(w, `{"data":{"product":null},"errors":[{"message":"down"}]}`)
	case refusedOperation:
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"errors":[{"message":"no such field"}]}`)
	case textOperation:
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "ok")
	default:
		_, _ = io.WriteString(w, o.result())
	}
}

// operationNode is a Node on a Bundle with GraphQL Routes and the origin behind it.
type operationNode struct {
	*gateway
	pins pinned
	// telemetry is the telemetry of the Bundle's Gateway, empty for the default.
	telemetry string
}

// startOperations starts one Node on the operations Bundle with the origin behind
// it and documents as its trusted ones, or skips the test on a release that serves
// no GraphQL Routes.
func startOperations(t *testing.T, documents ...string) *operationNode {
	t.Helper()
	node.NeedServed(t, graphQLRoutes())
	n := &operationNode{pins: pinned{}}
	n.trust(t, documents...)
	n.start(t, newTopology(t, n.pins), n.bundle)
	return n
}

// start starts the Node in top on the Bundle that bundle renders for the origin behind
// it, which starts first, with env in the environment of the Node.
func (n *operationNode) start(t *testing.T, top *topology.Topology, bundle func() []byte, env ...string) {
	t.Helper()
	n.gateway = &gateway{top: top, origin: startOrigin(t, top), tls: top.ClientTLS()}
	nodes, err := top.AddNodes(t.Context(), 1, topology.NodeOptions{Bundle: bundle(), Pinned: n.pins, Secrets: listenerSecrets(t, top), Env: env})
	if err != nil {
		t.Fatal(err)
	}
	n.node = nodes[0]
}

// trust makes documents the trusted ones of the Bundle.
func (n *operationNode) trust(t testing.TB, documents ...string) {
	t.Helper()
	list := map[string]string{}
	for _, d := range documents {
		list[hashOf(d)] = d
	}
	b, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	n.pins[trustedFile] = b
}

// trustedConfig returns the config of a validation.graphql Policy that pins the trusted
// documents of the Bundle.
func (n *operationNode) trustedConfig() string {
	return fmt.Sprintf("{trustedDocuments: {file: %s, digest: %q}}", trustedFile, revision.Sum(n.pins[trustedFile]).String())
}

// graphQLBundle is the text of a Bundle with GraphQL Routes, one resource after the
// other.
type graphQLBundle struct{ text strings.Builder }

// gateway writes the Gateway name with the listeners web and secure and with further
// lines of its spec.
func (b *graphQLBundle) gateway(name, lines string) {
	fmt.Fprintf(&b.text, `apiVersion: ruralz/v1beta1
kind: Gateway
metadata:
  name: %s
spec:
  admin:
    port: 9901
  listeners:
    - name: web
      protocol: http
      port: 8080
    - name: secure
      protocol: https
      port: 8443%s
      tls:
        certificates:
          - name: main
            certificate: {secretRef: {provider: file, name: /etc/ruralz/tls/main.crt}}
            privateKey: {secretRef: {provider: file, name: /etc/ruralz/tls/main.key}}
%s`, name, http3Lines(), lines)
}

// once are the lines of an Upstream without retries.
const once = "\n  retries: {attempts: 0}"

// upstream writes an Upstream with one Endpoint and with further lines of its spec, each
// behind a line end.
func (b *graphQLBundle) upstream(name, protocol, address, more string) {
	fmt.Fprintf(&b.text, "---\napiVersion: ruralz/v1beta1\nkind: Upstream\nmetadata: {name: %s}\nspec:\n  protocol: %s\n  connectTimeout: %s\n  endpoints:\n    - address: %q%s\n",
		name, protocol, originConnectTimeout, address, more)
}

// policy writes a Policy.
func (b *graphQLBundle) policy(name, typ, config string) {
	fmt.Fprintf(&b.text, "---\napiVersion: ruralz/v1beta1\nkind: Policy\nmetadata: {name: %s}\nspec:\n  type: %s\n  config: %s\n", name, typ, config)
}

// route writes a Route with the lines of its spec that say what serves it, and with
// these Policies.
func (b *graphQLBundle) route(name, match, lines string, policies ...string) {
	fmt.Fprintf(&b.text, "---\napiVersion: ruralz/v1beta1\nkind: Route\nmetadata: {name: %s}\nspec:\n  match: {%s}\n%s", name, match, lines)
	if len(policies) > 0 {
		b.text.WriteString("  policies: [{name: " + strings.Join(policies, "}, {name: ") + "}]\n")
	}
}

// toUpstream returns the lines of a Route to one Upstream.
func toUpstream(upstream string) string { return "  upstreams: [{name: " + upstream + "}]\n" }

// bundle renders the operations Bundle: the listeners web and secure, a graphql
// Upstream per transport of the origin, one that nobody answers for and an http
// Upstream, a validation.graphql Policy on the Gateway that allows five levels, and
// the Routes that the cases address:
//
//   - /graphql/<transport>/ passes operations through to each transport, behind a
//     Policy that writes tenant into the query string, and /nobody/ to the
//     Upstream that nobody answers for;
//   - /plain/ goes to the http Upstream;
//   - /selected/graphql is that of six Routes on one path, five of which take
//     operations alone, each naming itself in routeField;
//   - /strict/graphql has a Policy of its own that allows neither introspection nor
//     persisted queries, /trusted/graphql one that pins documents, and
//     /cached/graphql the Response Cache;
//   - /products/, /partial/, /failed/, /refused/ and /text/ run a fixed operation
//     each;
//   - /orders/ is that of two Routes with the Response Cache, one with a fixed query and,
//     for the requests with changeField, one with a fixed mutation;
//   - /mirrored/graphql and /mirrored-product/, with a fixed operation, have a mirror;
//   - /repeated/graphql goes to an Upstream with the retries that every one has by
//     default, and so do /repeated-query/ and /repeated-change/, with a fixed query and a
//     fixed mutation.
func (n *operationNode) bundle() []byte {
	var b graphQLBundle
	b.gateway("operations", "  policies: [{name: shallow}]\n"+n.telemetry)
	b.policy("shallow", "validation.graphql", "{maxDepth: 5}")
	b.policy("strict", "validation.graphql", "{introspection: false, automaticPersistedQueries: false}")
	b.policy("documents", "validation.graphql", n.trustedConfig())
	b.policy("tenant", "transform.request", `{set: [{target: query, name: tenant, valueExpression: '"acme"'}]}`)
	b.policy("keep", "cache", "{}")
	b.upstream("plain", "http", n.origin.addr(upH1), once+upH1.spec())
	b.upstream("nobody", "graphql", nobodyAddress, once)
	for _, u := range upstreams() {
		if !u.served() {
			continue
		}
		b.upstream("graphql-"+u.String(), "graphql", n.origin.addr(u), once+u.spec())
		b.route("graphql-"+u.String(), "path: {prefix: /graphql/"+u.String()+"/}", toUpstream("graphql-"+u.String()), "tenant")
	}
	b.route("plain", "path: {prefix: /plain/}", toUpstream("plain"))
	b.route("nobody", "path: {prefix: /nobody/}", toUpstream("nobody"))
	for name, match := range map[string]string{
		"any":      "{}",
		"by-name":  "{operationName: Checkout}",
		"changes":  "{operationType: mutation}",
		"checkout": "{operationType: mutation, operationName: Checkout}",
		"queries":  "{operationType: query}",
		"rest":     "",
	} {
		b.policy("name-"+name, "headers", fmt.Sprintf("{response: {set: [{name: %s, value: %s}]}}", routeField, name))
		service, criteria := "graphql-h1", "path: {exact: /selected/graphql}, graphql: "+match
		switch match {
		case "":
			service, criteria = "plain", "path: {exact: /selected/graphql}"
		case "{}":
			service = "plain"
		}
		b.route(name, criteria, toUpstream(service), "name-"+name)
	}
	b.route("strict", "path: {exact: /strict/graphql}", toUpstream("graphql-h1"), "strict")
	b.route("trusted", "path: {exact: /trusted/graphql}", toUpstream("graphql-h1"), "documents")
	b.route("cached", "path: {exact: /cached/graphql}", toUpstream("graphql-h1"), "keep")
	runs := func(operation string) string {
		return fmt.Sprintf(`  graphql:
    operation:
      document: '%s($id: ID!) { product(id: $id) { id name } }'
      variables: {id: request.pathParams.id}
      target: product
`, operation)
	}
	fixed := func(path, name, more string) {
		b.route("fixed-"+path, `path: {template: "/`+path+`/{id}"}`, toUpstream("graphql-h1")+more+runs("query "+name))
	}
	for path, name := range map[string]string{"products": "Get", "partial": partialOperation, "failed": failedOperation, "refused": refusedOperation, "text": textOperation} {
		fixed(path, name, "")
	}
	b.route("mirrored", "path: {exact: /mirrored/graphql}", toUpstream("graphql-h1")+mirroredTo("graphql-h2"), "tenant")
	fixed("mirrored-product", "Get", mirroredTo("graphql-h2"))
	const orders = `path: {template: "/orders/{id}"}`
	b.route("orders", orders, toUpstream("graphql-h1")+runs("query Get"), "keep")
	b.route("changed-orders", orders+", headers: [{name: "+changeField+", present: true}]", toUpstream("graphql-h1")+runs("mutation Change"), "keep")
	// No leg counts as a failure, which would open the breaker.
	b.upstream("repeated", "graphql", n.origin.addr(upH1), "\n  circuitBreaker: {failureWhen: 'false'}")
	b.route("repeated", "path: {prefix: /repeated/}", toUpstream("repeated"))
	b.route("repeated-query", `path: {template: "/repeated-query/{id}"}`, toUpstream("repeated")+runs("query Get"))
	b.route("repeated-change", `path: {template: "/repeated-change/{id}"}`, toUpstream("repeated")+runs("mutation Change"))
	return []byte(b.text.String())
}

// hashOf returns the hash that names document.
func hashOf(document string) string {
	sum := sha256.Sum256([]byte(document))
	return hex.EncodeToString(sum[:])
}

// quoted returns s as a JSON string.
func quoted(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// operationBody returns the body of the operation document, with the further
// members given.
func operationBody(document string, members ...string) string {
	return `{` + strings.Join(append([]string{`"query":` + quoted(document)}, members...), ",") + `}`
}

// persistedBy returns the extensions member that names a document by its hash.
func persistedBy(hash string) string {
	return `"extensions":{"persistedQuery":{"version":1,"sha256Hash":"` + hash + `"}}`
}

// ask sends the GraphQL request body to target over p, with further fields.
func (n *operationNode) ask(t testing.TB, p proto, target, body string, header ...[2]string) *response {
	t.Helper()
	return n.post(t, p, target, jsonType, body, header...)
}

// post sends a body of a media type to target over p, with further fields.
func (n *operationNode) post(t testing.TB, p proto, target, mediaType, body string, header ...[2]string) *response {
	t.Helper()
	return n.do(t, p, request{Method: http.MethodPost, Target: target, Header: append([][2]string{{"Content-Type", mediaType}}, header...), Body: []byte(body)})
}

// wantResult fails t unless r is the result of the origin's GraphQL service for o.
func wantResult(t testing.TB, r *response, o operationSeen) {
	t.Helper()
	if r.Status != http.StatusOK || r.Header.Get(originHeader) == "" || string(r.Body) != o.result() || r.Header.Get("Content-Type") != resultType {
		t.Fatalf("response %v, want the result %s", r, o.result())
	}
}

// wantOperationError fails t unless r is a GraphQL result of the Node, under the
// media type given, with one error of code and no data.
func wantOperationError(t testing.TB, r *response, status int, code, mediaType string) {
	t.Helper()
	if r.Status != status || r.Header.Get("Content-Type") != mediaType || r.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("response %v (%s, %s), want a %d result as %s that no cache keeps", r, r.Header.Get("Content-Type"), r.Header.Get("Cache-Control"), status, mediaType)
	}
	wantOneError(t, r, r.Body, code)
}

// wantErrorEvents is wantOperationError for a client that takes nothing but an event
// stream: the result is one event of that, with status 200.
func wantErrorEvents(t testing.TB, r *response, code string) {
	t.Helper()
	text, begins := strings.CutPrefix(string(r.Body), "event: next\ndata: ")
	text, ends := strings.CutSuffix(text, "\n\n"+lastResult)
	if h := r.Header; !begins || !ends || r.Status != http.StatusOK || h.Get("Content-Type") != eventStreamType || h.Get("Cache-Control") != "no-store" || h.Get("Vary") != "Accept" {
		t.Fatalf("response %v with %v, want an event stream with one result that no cache keeps", r, r.Header)
	}
	wantOneError(t, r, []byte(text), code)
}

// wantOneError fails t unless text, the result in r, has one error of code and no data.
func wantOneError(t testing.TB, r *response, text []byte, code string) {
	t.Helper()
	var doc struct {
		Data   json.RawMessage
		Errors []struct {
			Message    string
			Extensions struct{ Code string }
		}
	}
	if err := json.Unmarshal(text, &doc); err != nil || len(doc.Errors) != 1 || doc.Errors[0].Extensions.Code != code || doc.Errors[0].Message == "" || doc.Data != nil {
		t.Fatalf("response %v (%v), want a result with one error of %s and no data", r, err, code)
	}
}

// TestOperations checks the Routes to one graphql Upstream
// (docs/architecture/07-multi-protocol.md "GraphQL") against one Node.
func TestOperations(t *testing.T) {
	t.Parallel()
	n := startOperations(t, trustedGet, trustedAll)
	for _, c := range []struct {
		rule, doc string
		run       func(t *testing.T, n *operationNode)
	}{
		{"the request that goes on", graphQLText, caseOperationPasses},
		{"the requests that do not", graphQLForms, caseOperationRefusals},
		{"the introspection of client tools", graphQLRules, caseIntrospection},
		{"introspection that goes on from type to type", graphQLRules, caseIntrospectionLists},
		{"an upgrade on a Route that serves no session", graphQLDoc, caseOperationUpgrade},
		{"the Policy of the Gateway on another Route", graphQLRules, caseNoOperation},
		{"the Route that an operation chooses", graphQLSelect, caseOperationRoute},
		{"a body whose beginning does not come", graphQLSelect, caseSlowOperation},
		{"fixed operations", graphQLFixed, caseFixedOperation},
		{"the Response Cache", graphQLDoc, caseCachedOperation},
		{"fixed mutations beside the Response Cache", graphQLFixed, caseCachedMutation},
		{"mirrors of operations", routesDoc + "#mirroring", caseMirroredOperations},
		{"the retries of a default Upstream", routesDoc + "#retries", caseRepeatedOperations},
		{"documents that clients leave on the Node", graphQLRules, casePersisted},
		{"clients that leave them at once", graphQLRules, casePersistedAtOnce},
		{"more documents than the Node keeps", graphQLRules, casePersistedOverflow},
		{"trusted documents and their Hot Reload", graphQLRules, caseTrustedOperations},
	} {
		t.Run(c.rule, func(t *testing.T) {
			t.Logf("rule: %s, %s", c.doc, c.rule)
			c.run(t, n)
		})
	}
}

// caseOperationPasses checks what a service gets of a request, for each client
// protocol and transport: the one operation that runs and the fragments that it
// uses, in the canonical text, with the variables of the client, in a POST or a GET
// as the client sent it. Beside it in the query string stands what a Policy wrote
// and nothing of the client's. The service's answer passes as it is.
func caseOperationPasses(t *testing.T, n *operationNode) {
	const document = "# every product\nquery Get($id: ID!, $n: Int = 1) {\n  product(id: $id, first: $n) { name, ...Rest }\n}\nfragment Rest on Product { id }\nquery Other { a }\nfragment Unused on Product { b }"
	want := operationSeen{Query: "query Get($id:ID!$n:Int=1){product(id:$id first:$n){name ...Rest}}fragment Rest on Product{id}", OperationName: "Get", Variables: json.RawMessage(`{"id":"7"}`)}
	variables := `{ "id" : "7" }`
	eachPairing(t, protos(), func(t *testing.T, p proto, u upstream) {
		path := "/graphql/" + u.String() + "/" + bGraphQL
		id := n.origin.newCase()
		body := operationBody(document, `"operationName":"Get"`, `"variables":`+variables)
		wantResult(t, n.ask(t, p, path+"?tenant=evil&debug=1", body, [2]string{caseHeader, id}, [2]string{"Accept", resultType}), want)
		s := n.origin.only(t, id)
		if sent := operationBody(want.Query, `"operationName":"Get"`, `"variables":{"id":"7"}`); s.Method != http.MethodPost || s.RequestURI != path+"?tenant=acme" || string(s.Body) != sent ||
			s.Header.Get("Content-Type") != jsonType || s.Header.Get("Accept") != resultType {
			t.Errorf("the service got %s %s with %s and the fields %v, want %s", s.Method, s.RequestURI, s.Body, s.Header, sent)
		}

		id = n.origin.newCase()
		query := url.Values{"query": {document}, "operationName": {"Get"}, "variables": {variables}, "debug": {"1"}}
		wantResult(t, n.do(t, p, request{Target: path + "?" + query.Encode(), Header: withCase(id)}), want)
		s = n.origin.only(t, id)
		sent := "?query=" + url.QueryEscape(want.Query) + "&operationName=Get&variables=" + url.QueryEscape(`{"id":"7"}`) + "&tenant=acme"
		if s.Method != http.MethodGet || s.RequestURI != path+sent || len(s.Body) != 0 || s.Header.Get("Content-Type") != "" {
			t.Errorf("the service got %s %s with %q and the fields %v, want %s", s.Method, s.RequestURI, s.Body, s.Header, sent)
		}
	})
}

// caseOperationRefusals checks the answer to each request that carries no operation,
// or not one alone, or one past a limit: a GraphQL result with one error, in the
// media type that the client takes, and nothing of it reaches the service.
func caseOperationRefusals(t *testing.T, n *operationNode) {
	const path = "/graphql/h1/" + bGraphQL
	type fields = [][2]string
	deep := "{a{a{a{a{a{a}}}}}}"
	me := operationBody("{me}")
	json := fields{{"Content-Type", jsonType}}
	eachProto(t, protos(), func(t *testing.T, p proto) {
		for i, c := range []struct {
			name   string
			r      request
			status int
			code   string
		}{
			{"an operation past the limit of the Gateway", request{Method: "POST", Target: path, Header: json, Body: []byte(operationBody(deep))}, 400, "RZ-RT-033"},
			{"the same in a GET", request{Target: path + "?query=" + deep}, 400, "RZ-RT-033"},
			{"no JSON", request{Method: "POST", Target: path, Header: json, Body: []byte("{me}")}, 400, "RZ-RT-028"},
			{"a member twice", request{Method: "POST", Target: path, Header: json, Body: []byte(`{"query":"{me}","query":"{all}"}`)}, 400, "RZ-RT-028"},
			{"a list of requests", request{Method: "POST", Target: path, Header: json, Body: []byte("[" + me + "]")}, 400, "RZ-RT-033"},
			{"one operation as JSON and one in the query string", request{Method: "POST", Target: path + "?query={all}", Header: json, Body: []byte(me)}, 400, "RZ-RT-033"},
			{"a GET with a body", request{Target: path + "?query={all}", Header: json, Body: []byte(me)}, 400, "RZ-RT-033"},
			{"a parameter twice", request{Target: path + "?query={me}&query={all}"}, 400, "RZ-RT-033"},
			{"a form", request{Method: "POST", Target: path, Header: fields{{"Content-Type", "application/x-www-form-urlencoded"}}, Body: []byte("query={me}")}, 400, "RZ-RT-033"},
			{"an upload", request{Method: "POST", Target: path, Header: fields{{"Content-Type", "multipart/form-data; boundary=b"}}, Body: []byte("--b--\r\n")}, 400, "RZ-RT-033"},
			{"another charset", request{Method: "POST", Target: path, Header: fields{{"Content-Type", jsonType + "; charset*=UTF-8''utf-7"}}, Body: []byte(me)}, 400, "RZ-RT-033"},
			{"a content coding", request{Method: "POST", Target: path, Header: append(fields{{"Content-Encoding", "gzip"}}, json...), Body: []byte(me)}, 400, "RZ-RT-033"},
			{"a mutation in a GET", request{Target: path + "?query=mutation{pay}"}, 400, "RZ-RT-033"},
			{"a subscription", request{Method: "POST", Target: path, Header: json, Body: []byte(operationBody("subscription{s}"))}, 400, "RZ-RT-033"},
			{"a PUT", request{Method: "PUT", Target: path, Header: json, Body: []byte(me)}, 400, "RZ-RT-033"},
			{"introspection where the Route allows none", request{Method: "POST", Target: "/strict/" + bGraphQL, Header: json, Body: []byte(operationBody("{__schema{types{name}}}"))}, 400, "RZ-RT-033"},
			{"a hash where the Route takes none", request{Method: "POST", Target: "/strict/" + bGraphQL, Header: json, Body: []byte("{" + persistedBy(hashOf("{me}")) + "}")}, 200, "PERSISTED_QUERY_NOT_SUPPORTED"},
			{"a hash that nobody knows", request{Method: "POST", Target: path, Header: json, Body: []byte("{" + persistedBy(hashOf("{nobody}")) + "}")}, 200, "PERSISTED_QUERY_NOT_FOUND"},
		} {
			id := n.origin.newCase()
			mediaType := jsonType
			c.r.Header = withCase(id, c.r.Header...)
			if i%2 == 1 {
				mediaType = resultType
				c.r.Header = append(c.r.Header, [2]string{"Accept", resultType + ", " + jsonType + ";q=0.9"})
			}
			t.Log(c.name)
			wantOperationError(t, n.do(t, p, c.r), c.status, c.code, mediaType)
			if got := n.origin.requests(id); len(got) != 0 {
				t.Errorf("%s: the service got %+v", c.name, got)
			}
		}
	})
}

// caseIntrospection checks the operation that the tools of clients send to read a whole
// schema. It goes on to the service, though the Policy of the Gateway allows five levels
// and this one has 15: those below __schema are up to the schema, and count toward none.
func caseIntrospection(t *testing.T, n *operationNode) {
	const path = "/graphql/h1/" + bGraphQL
	document := mockgraph.Introspection(9)
	// The canonical text has a space between two words alone.
	text := regexp.MustCompile(`\s*([(){}:])\s*`).ReplaceAllString(document, "$1")
	want := operationSeen{Query: strings.Join(strings.Fields(text), " "), OperationName: "IntrospectionQuery"}
	eachProto(t, protos(), func(t *testing.T, p proto) {
		wantResult(t, n.ask(t, p, path, operationBody(document)), want)
		wantResult(t, n.do(t, p, request{Target: path + "?" + url.Values{"query": {document}}.Encode()}), want)
	})
}

// caseIntrospectionLists checks the limit that no Policy sets: the fields that lead from
// a type to others nest two deep below __schema and __type. A third one is refused at its
// place, in a POST as in a GET, and nothing of the operation reaches the service.
func caseIntrospectionLists(t *testing.T, n *operationNode) {
	const (
		path  = "/graphql/h1/" + bGraphQL
		two   = `{__type(name:"A"){fields{type{interfaces{name}}}}}`
		three = `{__type(name:"A"){fields{type{interfaces{possibleTypes{name}}}}}}`
	)
	post := func(document string) request {
		return request{Method: http.MethodPost, Target: path, Header: [][2]string{{"Content-Type", jsonType}}, Body: []byte(operationBody(document))}
	}
	get := func(document string) request {
		return request{Target: path + "?" + url.Values{"query": {document}}.Encode()}
	}
	place := fmt.Sprintf(`"locations":[{"line":1,"column":%d}]`, strings.Index(three, "possibleTypes")+1)
	eachProto(t, protos(), func(t *testing.T, p proto) {
		for how, as := range map[string]func(string) request{"POST": post, "GET": get} {
			wantResult(t, n.do(t, p, as(two)), operationSeen{Query: "query" + two})
			id := n.origin.newCase()
			refused := as(three)
			refused.Header = withCase(id, refused.Header...)
			r := n.do(t, p, refused)
			wantOperationError(t, r, http.StatusBadRequest, "RZ-RT-033", jsonType)
			if !strings.Contains(string(r.Body), place) {
				t.Errorf("a %s is refused with %s, want %s in it", how, r.Body, place)
			}
			if got := n.origin.requests(id); len(got) != 0 {
				t.Errorf("the service got %+v of a %s", got, how)
			}
		}
	})
}

// caseRepeatedOperations checks the retries that an Upstream has by default, which go by
// what an operation does: a query whose first request gets a 503 is sent once more, in a
// POST as in a GET, and that of a fixed operation as well. A mutation is not, so its client
// gets that answer, and for a fixed one an error of the Node, though it asked with a GET.
func caseRepeatedOperations(t *testing.T, n *operationNode) {
	const path, answer = "/repeated/" + bGraphQL, `{"data":{"product":{"id":"7"}}}`
	post := func(document string) request {
		return request{Method: http.MethodPost, Target: path, Header: [][2]string{{"Content-Type", jsonType}}, Body: []byte(operationBody(document))}
	}
	eachProto(t, protos(), func(t *testing.T, p proto) {
		ctx := guard(t, exchangeGuard)
		for _, c := range []struct {
			name          string
			r             request
			status, asked int
		}{
			{"a query in a POST", post("{me}"), http.StatusOK, 2},
			{"a query in a GET", request{Target: path + "?query={me}"}, http.StatusOK, 2},
			{"a mutation", post("mutation{pay}"), http.StatusServiceUnavailable, 1},
			{"a fixed query", request{Target: "/repeated-query/7"}, http.StatusOK, 2},
			{"a fixed mutation", request{Target: "/repeated-change/7"}, http.StatusBadGateway, 1},
		} {
			id := n.origin.newCase()
			n.origin.answers(id, given{flaky: true, status: http.StatusOK, header: http.Header{"Content-Type": {resultType}}, body: answer})
			c.r.Header = withCase(id, c.r.Header...)
			var r *response
			// A retry waits for its backoff on the Node clock.
			if err := advancing(ctx, n.top, func() error { r = n.do(t, p, c.r); return nil }); err != nil {
				t.Fatal(err)
			}
			got := n.origin.requests(id)
			if r.Status != c.status || len(got) != c.asked {
				t.Errorf("%s: response %v after %d requests to the service, want %d after %d", c.name, r, len(got), c.status, c.asked)
			}
			for _, s := range got {
				if s.Method != got[0].Method || s.RequestURI != got[0].RequestURI || !bytes.Equal(s.Body, got[0].Body) {
					t.Errorf("%s: the service got %s %s with %s, want the request %s %s with %s again", c.name, s.Method, s.RequestURI, s.Body, got[0].Method, got[0].RequestURI, got[0].Body)
				}
			}
		}
	})
}

// caseOperationUpgrade checks a WebSocket handshake on a Route with a fixed operation,
// which has no session for others: 400 RZ-RT-023, and no request to the service.
func caseOperationUpgrade(t *testing.T, n *operationNode) {
	eachProto(t, h1Protos(), func(t *testing.T, p proto) {
		id := n.origin.newCase()
		r := n.do(t, p, request{Target: "/products/7", Header: withCase(id,
			[2]string{"Connection", "Upgrade"}, [2]string{"Upgrade", "websocket"}, [2]string{"Sec-WebSocket-Version", "13"},
			[2]string{"Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ=="}, [2]string{"Sec-WebSocket-Protocol", "graphql-transport-ws"})})
		wantProblem(t, r, http.StatusBadRequest, "RZ-RT-023")
		if got := n.origin.requests(id); len(got) != 0 {
			t.Errorf("the service got %+v", got)
		}
	})
}

// caseNoOperation checks a Route to an http Upstream on a Gateway with a
// validation.graphql Policy, which is for GraphQL Routes alone: what looks like an
// operation goes on as it came, past the limit too.
func caseNoOperation(t *testing.T, n *operationNode) {
	body := `{ "query": "{a{a{a{a{a{a}}}}}}" }`
	eachProto(t, protos(), func(t *testing.T, p proto) {
		id := n.origin.newCase()
		target := "/plain/" + bOK + "?query=subscription{s}"
		wantOK(t, n.ask(t, p, target, body, [2]string{caseHeader, id}))
		if s := n.origin.only(t, id); string(s.Body) != body || s.RequestURI != target {
			t.Errorf("the origin got %s with %s", s.RequestURI, s.Body)
		}
	})
}

// caseOperationRoute checks which of six Routes on one path takes a request, by the
// type and the name of its operation: the one that has both before the ones that have the
// name or the type alone, and those before the one for any operation, although by their
// names "any" and "by-name" come first. The operation is found before the match in the
// first 64 KiB of the body, however long that is, or by the hash of a document that the
// Node knows.
// Where neither says it, the request gets no Route, and one that carries no operation
// that of any request.
func caseOperationRoute(t *testing.T, n *operationNode) {
	const target = "/selected/" + bGraphQL
	fill := strings.Repeat("x", routedBytes)
	routed := func(t *testing.T, what string, r *response, route string) {
		t.Helper()
		if r.Header.Get(originHeader) == "" || r.Header.Get(routeField) != route {
			t.Errorf("%s: response %v of Route %q, want the origin's of %s", what, r, r.Header.Get(routeField), route)
		}
	}
	eachProto(t, protos(), func(t *testing.T, p proto) {
		for _, c := range []struct{ name, contentType, body, route string }{
			{"an anonymous query", jsonType, operationBody("{me}"), "queries"},
			{"a query of another name", jsonType, operationBody("query Me{me}"), "queries"},
			{"a query of a Route's name", jsonType, operationBody("query Checkout{me}"), "by-name"},
			{"an anonymous mutation", jsonType, operationBody("mutation{pay}"), "changes"},
			{"a mutation of a Route's name", jsonType, operationBody("mutation Checkout{pay}"), "checkout"},
			{"the one of two that operationName names", jsonType, operationBody("mutation Refund{a}mutation Checkout{pay}", `"operationName":"Checkout"`), "checkout"},
			{"a subscription", jsonType, operationBody("subscription{s}"), "any"},
			{"a form", "application/x-www-form-urlencoded", "query=mutation{pay}", "rest"},
			{"64 KiB of variables behind the document", jsonType, operationBody("mutation Checkout($x:String){pay(x:$x)}", `"variables":{"x":"`+fill+`"}`), "checkout"},
		} {
			id := n.origin.newCase()
			routed(t, c.name, n.post(t, p, target, c.contentType, c.body, [2]string{caseHeader, id}), c.route)
			if s := n.origin.only(t, id); string(s.Body) != c.body && (c.route == "any" || c.route == "rest") {
				t.Errorf("%s: the origin got %d bytes, want the %d of the client", c.name, len(s.Body), len(c.body))
			}
		}
		routed(t, "a query in a GET", n.do(t, p, request{Target: target + "?query={me}"}), "queries")
		routed(t, "a browser that opens the page", n.do(t, p, request{Target: target, Header: [][2]string{{"Accept", "text/html,*/*;q=0.8"}}}), "rest")
		routed(t, "a GET with parameters of the page", n.do(t, p, request{Target: target + "?tenant=1&query="}), "rest")

		noRoute := func(what string, r *response, status int, code string) {
			t.Helper()
			wantOperationError(t, r, status, code, jsonType)
			if got := r.Header.Get(routeField); got != "" {
				t.Errorf("%s: Route %s answered", what, got)
			}
		}
		noRoute("a document behind 64 KiB of variables", n.ask(t, p, target, `{"variables":{"x":"`+fill+`"},"query":"mutation{pay}"}`), http.StatusRequestEntityTooLarge, "RZ-RT-032")
		noRoute("a name behind 64 KiB of variables",
			n.ask(t, p, target, operationBody("mutation Refund{a}mutation Checkout{pay}", `"variables":{"x":"`+fill+`"}`, `"operationName":"Checkout"`)), http.StatusRequestEntityTooLarge, "RZ-RT-032")
		noRoute("a document that does not parse", n.ask(t, p, target, operationBody("{me")), http.StatusBadRequest, "RZ-RT-033")
		noRoute("a POST without an operation", n.ask(t, p, target, `{}`), http.StatusBadRequest, "RZ-RT-033")
		noRoute("a GET with a name alone", n.do(t, p, request{Target: target + "?operationName=Checkout"}), http.StatusBadRequest, "RZ-RT-033")

		document := "mutation Checkout{pay(by:" + quoted("a client over "+p.String()) + ")}"
		alone := "{" + persistedBy(hashOf(document)) + "}"
		noRoute("a hash that nobody knows", n.ask(t, p, target, alone), http.StatusOK, "PERSISTED_QUERY_NOT_FOUND")
		routed(t, "a document with its hash", n.ask(t, p, target, operationBody(document, persistedBy(hashOf(document)))), "checkout")
		routed(t, "the hash alone", n.ask(t, p, target, alone), "checkout")
	})
}

// caseSlowOperation checks a body whose first 64 KiB, or end, does not come, on a
// path whose Route depends on it: 408 RZ-RT-031 after a second.
func caseSlowOperation(t *testing.T, n *operationNode) {
	begun := []byte(`{"variables":{},`)
	req := request{Method: http.MethodPost, Target: "/selected/" + bGraphQL, Header: [][2]string{{"Content-Type", jsonType}}, Body: make([]byte, 100)}
	eachProto(t, protos(), func(t *testing.T, p proto) {
		ctx := guard(t, exchangeGuard)
		var answer func() *response
		start := time.Now()
		switch {
		case p.isH1():
			c := n.dialH1(t, p)
			defer c.close()
			c.write(append(req.h1Head(n.addr(p)), begun...))
			answer = func() *response { return c.read(ctx, req.method()) }
		case p.isH2():
			c := n.dialH2(t, p)
			defer c.close()
			id := c.newStream()
			if err := errors.Join(c.writeHeaders(id, req.fieldList(p, n.addr(p)), false), c.writeData(id, false, begun)); err != nil {
				t.Fatal(err)
			}
			answer = func() *response { return c.collect(ctx, id) }
		default:
			c := n.dialH3(t)
			defer c.close()
			s := c.mustOpen(ctx)
			s.must(s.writeHead(req))
			s.must(s.writeFrame(h3FrameData, begun))
			answer = func() *response { return s.collect(ctx) }
		}
		var r *response
		if err := advancing(ctx, n.top, func() error { r = answer(); return nil }); err != nil {
			t.Fatal(err)
		}
		wantProblem(t, r, http.StatusRequestTimeout, "RZ-RT-031")
		wantExpiry(t, "the wait for an operation", time.Since(start), routedWait)
	})
}

// caseFixedOperation checks a Route that sends an operation of the Bundle for a
// client that speaks plain HTTP: the request that the service gets, and the answer
// for each kind of result.
func caseFixedOperation(t *testing.T, n *operationNode) {
	document := func(name string) string { return "query " + name + "($id:ID!){product(id:$id){id name}}" }
	eachProto(t, protos(), func(t *testing.T, p proto) {
		id := n.origin.newCase()
		r := n.do(t, p, request{Target: "/products/7?debug=1", Header: withCase(id, [2]string{"Accept", "text/html"})})
		if r.Status != http.StatusOK || string(r.Body) != `{"id":"7","name":"Tea"}` || r.Header.Get("Content-Type") != jsonType || r.Header.Get("Ruralz-Partial") != "" {
			t.Errorf("response %v with the fields %v, want the product alone", r, r.Header)
		}
		s := n.origin.only(t, id)
		if want := operationBody(document("Get"), `"operationName":"Get"`, `"variables":{"id":"7"}`); s.Method != http.MethodPost || s.RequestURI != "/graphql" || string(s.Body) != want || s.Header.Get("Content-Type") != jsonType {
			t.Errorf("the service got %s %s with %s, want a POST of %s to /graphql", s.Method, s.RequestURI, s.Body, want)
		}
	})
	r := n.do(t, h1, request{Target: "/partial/7"})
	if r.Status != http.StatusOK || string(r.Body) != `{"id":"7","name":null}` || r.Header.Get("Ruralz-Partial") != "true" {
		t.Errorf("a result with errors beside its data: response %v with the fields %v, want the data and ruralz-partial", r, r.Header)
	}
	for path, code := range map[string]string{"failed": "RZ-RT-015", "refused": "RZ-UP-011", "text": "RZ-RT-015"} {
		t.Log(path)
		wantProblem(t, n.do(t, h1, request{Target: "/" + path + "/7"}), http.StatusBadGateway, code)
	}
}

// caseCachedOperation checks the Response Cache on a GraphQL Route: a GET with the
// hash of its document is answered from it the next time, and no other request is.
func caseCachedOperation(t *testing.T, n *operationNode) {
	const target = "/cached/" + bGraphQL
	document := "{cached}"
	hashed := target + "?" + url.Values{"query": {document}, "extensions": {strings.TrimPrefix(persistedBy(hashOf(document)), `"extensions":`)}}.Encode()
	want := operationSeen{Query: "query{cached}"}
	r := n.do(t, h1, request{Target: hashed})
	wantResult(t, r, want)
	if got := r.Header.Get("Cache-Status"); !strings.Contains(got, "fwd=uri-miss") {
		t.Errorf("the first answer has Cache-Status %q, want a miss", got)
	}
	// The Node keeps an answer behind its response.
	ctx := guard(t, exchangeGuard)
	for {
		id := n.origin.newCase()
		r = n.do(t, h1, request{Target: hashed, Header: withCase(id)})
		wantResult(t, r, want)
		if strings.Contains(r.Header.Get("Cache-Status"), "hit") {
			if got := n.origin.requests(id); len(got) != 0 {
				t.Errorf("the service got %+v beside a hit", got)
			}
			break
		}
		if ctx.Err() != nil {
			t.Fatalf("the answer to a GET with a hash is never kept: %q", r.Header.Get("Cache-Status"))
		}
	}
	for range 2 {
		id := n.origin.newCase()
		r = n.do(t, h1, request{Target: target + "?query=" + document, Header: withCase(id)})
		wantResult(t, r, want)
		if got := r.Header.Get("Cache-Status"); !strings.Contains(got, "fwd=bypass") {
			t.Errorf("a GET without a hash has Cache-Status %q, want a bypass", got)
		}
		n.origin.only(t, id)
		id = n.origin.newCase()
		wantResult(t, n.ask(t, h1, target, operationBody(document, persistedBy(hashOf(document))), [2]string{caseHeader, id}), want)
		n.origin.only(t, id)
	}
}

// caseCachedMutation checks a Route whose fixed operation is a mutation, beside one with a
// query at the same address: each request on the former runs the mutation, a GET and one
// that asks for a stored answer alone too, and a success ends the answer that the latter
// has in the Response Cache. The answer to a mutation is for no cache in front of the Node.
func caseCachedMutation(t *testing.T, n *operationNode) {
	eachProto(t, protos(), func(t *testing.T, p proto) {
		target := "/orders/" + p.String()
		// cached reports whether the query is answered from the cache.
		cached := func() bool {
			r := n.do(t, p, request{Target: target})
			if r.Status != http.StatusOK || r.Header.Get("Cache-Status") == "" {
				t.Fatalf("the query has the response %v with the fields %v, want one by the cache Policy", r, r.Header)
			}
			return strings.Contains(r.Header.Get("Cache-Status"), "hit")
		}
		ctx := guard(t, exchangeGuard)
		for !cached() {
			if ctx.Err() != nil {
				t.Fatal("the answer to the query is never kept")
			}
		}
		for _, method := range []string{http.MethodGet, http.MethodGet, http.MethodHead} {
			id := n.origin.newCase()
			r := n.do(t, p, request{Method: method, Target: target, Header: withCase(id, [2]string{changeField, "1"}, [2]string{"Cache-Control", "only-if-cached"})})
			if r.Status != http.StatusOK || r.Header["Cache-Status"] != nil {
				t.Errorf("a %s that runs the mutation has the response %v with Cache-Status %q, want 200 and none", method, r, r.Header["Cache-Status"])
			}
			if got := r.Header["Cache-Control"]; !slices.Equal(got, []string{"no-store"}) {
				t.Errorf("a %s that runs the mutation has Cache-Control %q, want no-store", method, got)
			}
			if s := n.origin.only(t, id); !strings.HasPrefix(string(s.Body), `{"query":"mutation Change(`) {
				t.Errorf("the service got %s, want the mutation", s.Body)
			}
		}
		for cached() {
			if ctx.Err() != nil {
				t.Fatal("a mutation that succeeded has left the answer to the query in the cache")
			}
		}
	})
}

// casePersisted checks the documents that clients leave on the Node: the Node asks
// for one that it does not know, takes it with its hash, and then runs it by the
// hash alone. It takes none under the hash of another one, none that a check
// refuses, and none past 64 KiB, which runs all the same.
func casePersisted(t *testing.T, n *operationNode) {
	eachProto(t, protos(), func(t *testing.T, p proto) {
		target := "/graphql/h1/" + bGraphQL
		document := "{ me(by: " + quoted(p.String()) + ") }"
		want := operationSeen{Query: "query{me(by:" + quoted(p.String()) + ")}"}
		alone := "{" + persistedBy(hashOf(document)) + "}"
		unknown := func(what string) {
			t.Helper()
			t.Log(what)
			wantOperationError(t, n.ask(t, p, target, alone), http.StatusOK, "PERSISTED_QUERY_NOT_FOUND", jsonType)
		}
		unknown("before anybody sent the document")
		wantOperationError(t, n.ask(t, p, target, operationBody("{other}", persistedBy(hashOf(document)))), http.StatusBadRequest, "RZ-RT-033", jsonType)
		unknown("after another document under its hash")
		wantResult(t, n.ask(t, p, target, operationBody(document)), want)
		unknown("after the document without its hash")
		wantResult(t, n.ask(t, p, target, operationBody(document, persistedBy(hashOf(document)))), want)
		wantResult(t, n.ask(t, p, target, alone), want)
		wantResult(t, n.do(t, p, request{Target: target + "?extensions=" + url.QueryEscape(strings.TrimPrefix(persistedBy(hashOf(document)), `"extensions":`))}), want)
		wantOperationError(t, n.ask(t, p, "/strict/"+bGraphQL, alone), http.StatusOK, "PERSISTED_QUERY_NOT_SUPPORTED", jsonType)

		deep := "{a{a{a{a{a{a(by:" + quoted(p.String()) + ")}}}}}}"
		wantOperationError(t, n.ask(t, p, target, operationBody(deep, persistedBy(hashOf(deep)))), http.StatusBadRequest, "RZ-RT-033", jsonType)
		wantOperationError(t, n.ask(t, p, target, "{"+persistedBy(hashOf(deep))+"}"), http.StatusOK, "PERSISTED_QUERY_NOT_FOUND", jsonType)

		long := padded(p.String(), maxPersisted+1)
		wantResult(t, n.ask(t, p, target, operationBody(long, persistedBy(hashOf(long)))), operationSeen{Query: "query{me}"})
		wantOperationError(t, n.ask(t, p, target, "{"+persistedBy(hashOf(long))+"}"), http.StatusOK, "PERSISTED_QUERY_NOT_FOUND", jsonType)
	})
}

// padded returns the document {me} in size bytes, no two of the same name alike.
func padded(name string, size int) string {
	document := "{me}#" + name
	return document + strings.Repeat("x", size-len(document))
}

// postWith sends the GraphQL request body to url with c, with further fields, and
// returns the body of its answer, for clients at work at once.
func postWith(ctx context.Context, c *http.Client, url, body string, header ...[2]string) (string, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		return "", err
	}
	r.Header.Set("Content-Type", jsonType)
	for _, f := range header {
		r.Header.Set(f[0], f[1])
	}
	res, err := c.Do(r)
	if err != nil {
		return "", err
	}
	defer func() { _ = res.Body.Close() }()
	var b bytes.Buffer
	if _, err := io.Copy(&b, res.Body); err != nil {
		return "", err
	}
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("answered %d %s", res.StatusCode, b.String())
	}
	return b.String(), nil
}

// atOnce runs work in clients goroutines, each with its number and with
// connections that all share, and returns once all are done.
func atOnce(t *testing.T, clients int, work func(ctx context.Context, c *http.Client, client int) error) {
	t.Helper()
	ctx := guard(t, holdWait)
	transport := &http.Transport{MaxIdleConnsPerHost: clients}
	defer transport.CloseIdleConnections()
	c := &http.Client{Transport: transport}
	done := make(chan error, clients)
	for i := range clients {
		go func() { done <- work(ctx, c, i) }()
	}
	for range clients {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
}

// casePersistedAtOnce checks clients that leave the same documents at the same
// time, each in an order of its own: whatever the others do, each gets the result of
// the document that it sent or named.
func casePersistedAtOnce(t *testing.T, n *operationNode) {
	const clients, documents = 16, 12
	url := "http://" + n.addr(h1) + "/graphql/h1/" + bGraphQL
	atOnce(t, clients, func(ctx context.Context, c *http.Client, client int) error {
		for i := range documents {
			number := strconv.Itoa((client + i) % documents)
			document := "{ race(n: " + number + ") }"
			want := operationSeen{Query: "query{race(n:" + number + ")}"}.result()
			for _, body := range []string{operationBody(document, persistedBy(hashOf(document))), "{" + persistedBy(hashOf(document)) + "}"} {
				got, err := postWith(ctx, c, url, body)
				if err != nil {
					return fmt.Errorf("client %d: %s: %w", client, body, err)
				}
				if got != want {
					return fmt.Errorf("client %d: %s has the result %s, want %s", client, body, got, want)
				}
			}
		}
		return nil
	})
}

// casePersistedOverflow checks clients that leave more documents than the Node
// keeps: the ones used last stay, and a client that names one that is gone is asked
// for it and leaves it anew.
func casePersistedOverflow(t *testing.T, n *operationNode) {
	const target, clients = "/graphql/h1/" + bGraphQL, 8
	const each = persistedBytes/maxPersisted/clients + 1
	want := operationSeen{Query: "query{me}"}
	first := padded("first", maxPersisted)
	whole, alone := operationBody(first, persistedBy(hashOf(first))), "{"+persistedBy(hashOf(first))+"}"
	wantResult(t, n.ask(t, h1, target, whole), want)
	wantResult(t, n.ask(t, h1, target, alone), want)
	atOnce(t, clients, func(ctx context.Context, c *http.Client, client int) error {
		for i := range each {
			document := padded(strconv.Itoa(client)+"-"+strconv.Itoa(i)+"-", maxPersisted)
			for _, body := range []string{operationBody(document, persistedBy(hashOf(document))), "{" + persistedBy(hashOf(document)) + "}"} {
				if got, err := postWith(ctx, c, "http://"+n.addr(h1)+target, body); err != nil || got != want.result() {
					return fmt.Errorf("client %d, document %d: %q, %w", client, i, got, err)
				}
			}
		}
		return nil
	})
	wantOperationError(t, n.ask(t, h1, target, alone), http.StatusOK, "PERSISTED_QUERY_NOT_FOUND", jsonType)
	wantResult(t, n.ask(t, h1, target, whole), want)
	wantResult(t, n.ask(t, h1, target, alone), want)
}

// Trusted documents of the operations Bundle.
const (
	trustedGet = "query Get($id: ID!) {\n  product(id: $id) { name }\n}"
	trustedAll = "{ products { name } }"
	trustedNew = "{ products { name price } }"
)

// caseTrustedOperations checks a Route that runs the documents of a pinned file
// alone, each by its hash or its exact text, and a Hot Reload that pins others.
func caseTrustedOperations(t *testing.T, n *operationNode) {
	const target = "/trusted/" + bGraphQL
	get := operationSeen{Query: "query Get($id:ID!){product(id:$id){name}}", OperationName: "Get", Variables: json.RawMessage(`{"id":"7"}`)}
	all := operationSeen{Query: "query{products{name}}"}
	eachProto(t, protos(), func(t *testing.T, p proto) {
		wantResult(t, n.ask(t, p, target, `{"variables":{"id":"7"},`+persistedBy(hashOf(trustedGet))+`}`), get)
		wantResult(t, n.ask(t, p, target, operationBody(trustedAll)), all)
		wantResult(t, n.do(t, p, request{Target: target + "?extensions=" + url.QueryEscape(strings.TrimPrefix(persistedBy(hashOf(trustedAll)), `"extensions":`))}), all)
		for what, body := range map[string]string{
			"another document":                  operationBody("{secrets}"),
			"another document with its hash":    operationBody("{secrets}", persistedBy(hashOf("{secrets}"))),
			"the hash of another document":      "{" + persistedBy(hashOf("{secrets}")) + "}",
			"a trusted one in other blanks":     operationBody("{products{name}}"),
			"one that a later Bundle will pin":  operationBody(trustedNew),
			"another one under a trusted hash":  operationBody("{secrets}", persistedBy(hashOf(trustedAll))),
			"a trusted one beside another one":  operationBody(trustedGet+"{secrets}", `"operationName":"Get"`),
			"a trusted one with more behind it": operationBody(trustedAll + " "),
		} {
			t.Log(what)
			wantOperationError(t, n.ask(t, p, target, body), http.StatusBadRequest, "RZ-RT-033", jsonType)
		}
	})
	n.trust(t, trustedAll, trustedNew)
	if err := n.node.WritePinned(n.pins); err != nil {
		t.Fatal(err)
	}
	n.reload(t, n.bundle())
	wantResult(t, n.ask(t, h1, target, operationBody(trustedNew)), operationSeen{Query: "query{products{name price}}"})
	wantResult(t, n.ask(t, h1, target, "{"+persistedBy(hashOf(trustedAll))+"}"), all)
	wantOperationError(t, n.ask(t, h1, target, `{"variables":{"id":"7"},`+persistedBy(hashOf(trustedGet))+`}`), http.StatusBadRequest, "RZ-RT-033", jsonType)
}

// traced is a request or a session whose trace is sampled. says is what its server span says of
// an operation, and legs what the span of each of its attempts at an Upstream does: the type
// and the name with a space in between, "" for nothing.
type traced struct{ name, trace, says, legs string }

// saidBy returns what s says of an operation.
func saidBy(s otlpsink.Span) string {
	return strings.TrimSpace(s.AttrString(catalog.AttrGraphQLOperationType) + " " + s.AttrString(catalog.AttrGraphQLOperationName))
}

// theirSpan is the span of the client of a traced request.
const theirSpan = "00f067aa0ba902b7"

// waitTrace waits for the server span of a request, which ends behind every other one of its
// trace, and returns it and those of the attempts at Upstreams.
func waitTrace(ctx context.Context, t *testing.T, top *topology.Topology, sink *otlpsink.Sink, r traced) (server otlpsink.Span, attempts []otlpsink.Span) {
	t.Helper()
	var spans []otlpsink.Span
	if err := advancing(ctx, top, func() (err error) {
		spans, err = sink.WaitSpans(ctx, 1, func(s otlpsink.Span) bool { return s.TraceID() == r.trace && s.ParentSpanID() == theirSpan })
		return err
	}); err != nil {
		t.Fatalf("%s: the server span of trace %s: %v", r.name, r.trace, err)
	}
	for _, s := range sink.Trace(r.trace) {
		if strings.HasPrefix(s.Name(), catalog.SpanUpstreamPrefix) {
			attempts = append(attempts, s)
		}
	}
	return spans[0], attempts
}

// wantOnSpans checks what the spans of each of the requests say of an operation.
func wantOnSpans(t *testing.T, top *topology.Topology, sink *otlpsink.Sink, requests []traced) {
	t.Helper()
	ctx := guard(t, spanWait)
	for _, r := range requests {
		server, attempts := waitTrace(ctx, t, top, sink, r)
		if got := saidBy(server); got != r.says {
			t.Errorf("%s: the server span says %q of the operation, want %q", r.name, got, r.says)
		}
		if r.legs != "" && len(attempts) == 0 {
			t.Errorf("%s: no attempt has a span, want some that say %q", r.name, r.legs)
		}
		for _, s := range attempts {
			if got := saidBy(s); got != r.legs {
				t.Errorf("%s: the span %s says %q of the operation, want %q", r.name, s.Name(), got, r.legs)
			}
		}
	}
}

// TestOperationText checks that no signal of a Node holds a word of a client's operation
// but its type and its name, which the server span of the request alone has once the Node
// has read the operation: not the text of the document, any other name in it, the values of the
// variables or the query string, whether the request goes on or not. All of these are
// canaries here, for which the harness searches the output of the Node, its spans and
// the answers of its admin listener at the end of the test
// (internal/testkit/topology "Secret leaks"), and what the Node itself answers, which
// quotes none of it either.
func TestOperationText(t *testing.T) {
	t.Parallel()
	node.NeedServed(t, graphQLRoutes())
	t.Logf("rules: %s, %s", signalsDoc, spansDoc)
	n := &operationNode{pins: pinned{}}
	n.trust(t, trustedAll)
	top := newTopology(t, n.pins)
	sink, err := top.StartOTLPSink(otlpsink.Config{})
	if err != nil {
		t.Fatal(err)
	}
	n.telemetry = fmt.Sprintf("  telemetry:\n    otlp: {endpoint: %q}\n    traceSampling: 1\n", sink.URL())
	n.start(t, top, n.bundle, "RURALZ_LOG_LEVEL=debug")

	const (
		target = "/graphql/h1/" + bGraphQL
		nobody = "/nobody/" + bGraphQL
		// shown is what the span of a request says that has the operation Shown.
		shown = "query Shown"
	)
	value := top.Canary()
	name := strings.ReplaceAll(value, "-", "_")
	top.Secret("a name in the operation", name)
	document := shown + "($" + name + ":String){me(by:" + quoted(value) + ",x:$" + name + "){" + name + ":id}}#" + value
	broken := "query " + name + "{" + name + "(by:" + quoted(value) + "]"
	variables := `{` + quoted(name) + `:` + quoted(value) + `}`
	members := []string{`"operationName":"Shown"`, `"variables":` + variables}
	another := []string{`"operationName":` + quoted(name), members[1]}
	whole := operationBody(document, members...)
	persisted := func(hash string) string { return operationBody(document, append(members, persistedBy(hash))...) }
	get := func(target string) request {
		return request{Target: target + "?" + url.Values{"query": {document}, "operationName": {"Shown"}, "variables": {variables}, name: {value}}.Encode()}
	}
	post := func(target, body string, header ...[2]string) request {
		return request{Method: http.MethodPost, Target: target, Header: append([][2]string{{"Content-Type", jsonType}}, header...), Body: []byte(body)}
	}
	var requests []traced
	for _, c := range []struct {
		name   string
		r      request
		status int
		// says is what the server span says of the operation.
		says string
		// repeats says that the service answers, which repeats what it read.
		repeats bool
	}{
		{"a POST that goes on", post(target, whole), http.StatusOK, shown, true},
		{"a GET that goes on", get(target), http.StatusOK, shown, true},
		{"a request that its operation brings to a Route", post("/selected/"+bGraphQL, whole), http.StatusOK, shown, true},
		{"a document that the Node keeps", post(target, persisted(hashOf(document))), http.StatusOK, shown, true},
		{"its hash alone", post(target, "{"+strings.Join(append(members, persistedBy(hashOf(document))), ",")+"}"), http.StatusOK, shown, true},
		{"a mutation", post(target, operationBody("mutation Pay{pay(by:"+quoted(value)+")}")), http.StatusOK, "mutation Pay", true},
		{"a POST to a service that nobody answers for", post(nobody, whole), http.StatusBadGateway, shown, false},
		{"a GET to one", get(nobody), http.StatusBadGateway, shown, false},
		{"an operation past a limit", post(target, operationBody("{"+name+"{a{a{a{a{a(by:"+quoted(value)+")}}}}}}")), http.StatusBadRequest, "query", false},
		{"a document that does not parse", post(target, operationBody(broken)), http.StatusBadRequest, "", false},
		{"one that does not parse before the match", post("/selected/"+bGraphQL, operationBody(broken)), http.StatusBadRequest, "", false},
		{"an operation that is not there", post(target, operationBody("query A{a}query B{b}", another...)), http.StatusBadRequest, "", false},
		{"a body that is no strict JSON", post(target, `{`+quoted(value)+`:1,`+quoted(value)+`:2}`), http.StatusBadRequest, "", false},
		{"variables that are none", post(target, operationBody("{me}", `"variables":`+quoted(value))), http.StatusBadRequest, "", false},
		{"a part of the request in the query string of a POST", post(target+"?query="+value, whole), http.StatusBadRequest, "", false},
		{"a hash that nobody knows", post(target, "{"+strings.Join(append(another, persistedBy(hashOf(value))), ",")+"}"), http.StatusOK, "", false},
		{"a hash that is none", post(target, persisted(value)), http.StatusBadRequest, "", false},
		{"the hash of another document", post(target, persisted(hashOf(value))), http.StatusBadRequest, "", false},
		{"a document that the Route does not trust", post("/trusted/"+bGraphQL, whole), http.StatusBadRequest, shown, false},
		{"a charset", request{Method: http.MethodPost, Target: target, Header: [][2]string{{"Content-Type", jsonType + ";charset=" + value}}, Body: []byte(whole)}, http.StatusBadRequest, "", false},
		{"a content coding", post(target, whole, [2]string{"Content-Encoding", value}), http.StatusBadRequest, "", false},
		{"a fixed operation", request{Target: "/products/7?" + name + "=" + value}, http.StatusOK, "", false},
		{"a fixed operation that fails", request{Target: "/failed/7?" + name + "=" + value}, http.StatusBadGateway, "", false},
	} {
		trace := newTraceID(t)
		c.r.Header = withCase(n.origin.newCase(), append(c.r.Header, [2]string{"Traceparent", "00-" + trace + "-" + theirSpan + "-01"})...)
		conn := n.dialH1(t, h1)
		r := conn.exchange(guard(t, exchangeGuard), c.r.method(), c.r.h1Bytes(n.addr(h1)))
		conn.close()
		if r.Status != c.status {
			t.Errorf("%s: response %v, want %d", c.name, r, c.status)
		}
		if c.repeats {
			if !bytes.Contains(r.Body, []byte(value)) {
				t.Errorf("%s: response %v, want one of the service, which repeats what it read", c.name, r)
			}
			r.Body = nil
		}
		n.capture(r)
		n.record(t, trace)
		requests = append(requests, traced{name: c.name, trace: trace, says: c.says})
	}
	wantOnSpans(t, top, sink, requests)
}
