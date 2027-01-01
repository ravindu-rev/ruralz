// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestForwardedRequest checks what the Upstream gets for each form of a request:
// the normalized request in the form it came in, and nothing else that the client
// said about it.
func TestForwardedRequest(t *testing.T) {
	const document = "# a comment\nquery Get($id: ID!, $n: Int = 1) {\n  product(id: $id, first: $n) { ...Parts, name }\n}\nfragment Parts on Product { id }\nfragment Unused on Product { price }"
	const canonical = "query Get($id:ID!$n:Int=1){product(id:$id first:$n){...Parts name}}fragment Parts on Product{id}"
	extensions := `{"trace": true, ` + strings.TrimPrefix(persisted(document), "{")
	for _, tt := range []struct {
		name string
		r    *http.Request
		want sent
	}{
		{
			"a POST", post(`{"query":` + quoted(document) + `,"variables":{"id": "a b", "id2": [1.50]},"other":1}`),
			sent{method: http.MethodPost, body: `{"query":` + quoted(canonical) + `,"operationName":"Get","variables":{"id":"a b","id2":[1.50]}}`},
		},
		{
			"a POST with extensions", post(`{"extensions":` + extensions + `,"operationName":"Get","query":` + quoted(document) + `}`),
			sent{method: http.MethodPost, body: `{"query":` + quoted(canonical) + `,"operationName":"Get","extensions":{"trace":true}}`},
		},
		{
			"a POST with parameters of its own in the query string",
			arrival(http.MethodPost, "/graphql?documentId=1&tenant=a", `{"query":"{a}"}`, http.Header{"Content-Type": {"application/json; charset=utf-8"}}),
			sent{method: http.MethodPost, body: `{"query":"query{a}"}`, header: http.Header{"Content-Type": {"application/json; charset=utf-8"}}},
		},
		{
			"a GET", get("query", document, "variables", `{"id": "a b"}`, "extensions", extensions, "operationName", "Get", "documentId", "1", "tenant", "a"),
			sent{method: http.MethodGet, query: "query=" + url.QueryEscape(canonical) + "&operationName=Get&variables=" + url.QueryEscape(`{"id":"a b"}`) + "&extensions=" + url.QueryEscape(`{"trace":true}`)},
		},
		{
			"a GET with a Content-Type", arrival(http.MethodGet, "/graphql?query={a}", "", http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}),
			sent{method: http.MethodGet, query: "query=" + url.QueryEscape("query{a}"), header: http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newNode(t, 1<<20)
			p, l := n.passThrough()
			got, refused := n.run(p, l, tt.r)
			if refused != nil {
				t.Fatalf("the request is answered %d %s %q", refused.Status, refused.Code, refused.Body)
			}
			if got.method != tt.want.method || got.query != tt.want.query || got.body != tt.want.body {
				t.Errorf("the leg sends %s ?%s %s\nwant %s ?%s %s", got.method, got.query, got.body, tt.want.method, tt.want.query, tt.want.body)
			}
			if tt.want.header == nil && tt.want.method == http.MethodPost {
				tt.want.header = http.Header{"Content-Type": {"application/json"}}
			}
			if got, want := got.header["Content-Type"], tt.want.header["Content-Type"]; len(got) != len(want) || len(got) > 0 && got[0] != want[0] {
				t.Errorf("Content-Type is %q, want %q", got, want)
			}
			if length, there := got.header["Content-Length"]; there && tt.want.method == http.MethodGet {
				t.Errorf("a GET without a body has a Content-Length of %q", length)
			}
		})
	}
}

// TestPoliciesReadNormalizedRequest checks what an onRequestBody Policy sees of a
// request, for a GET as for a POST: the normalized request as its body, under a
// JSON media type, whatever the client named it.
func TestPoliciesReadNormalizedRequest(t *testing.T) {
	const want = `{"query":"query Q($a:Int){f(x:$a)}","operationName":"Q","variables":{"a":1}}`
	for _, tt := range []struct {
		name string
		r    *http.Request
	}{
		{"a POST", post(`{"query":"query Q($a: Int) { f(x: $a) }","variables":{"a":1}}`)},
		{"a GET", get("query", "query Q($a: Int) { f(x: $a) }", "variables", `{"a":1}`)},
		{"a GET with another Content-Type", arrival(http.MethodGet, "/graphql?query=query+Q($a:Int){f(x:$a)}&variables={%22a%22:1}", "", http.Header{"Content-Type": {"text/plain"}})},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newNode(t, 1<<20)
			p, l := n.passThrough()
			reads := celtest.Program(t, expr.Site{Place: expr.PlacePolicyWhen, FirstPhase: phase.OnRequestBody, GatesBody: true}, `request.body.operationName == "Q" && request.body.variables.a == 1 && request.body.query.startsWith("query Q")`)
			read := false
			if _, refused := n.run(p, l, tt.r, func(x filter.Exchange) error {
				read = true
				b, err := x.Message().Body(t.Context())
				if err != nil || string(b) != want {
					t.Errorf("the body is %q with %v, want %q", b, err, want)
				}
				if h := x.Header(); h.Get("Content-Type") != gql.MediaTypeJSON || h.Get("Content-Length") == "" {
					t.Errorf("the body stands under %q of length %q", h.Get("Content-Type"), h.Get("Content-Length"))
				}
				if holds, err := reads.EvalBool(x.Vars()); err != nil || !holds {
					t.Errorf("CEL reads the operation as %v with %v", holds, err)
				}
				return nil
			}); refused != nil {
				t.Fatalf("the request is answered %d %s", refused.Status, refused.Body)
			}
			if !read {
				t.Error("no Policy ran")
			}
		})
	}
}

// TestFiltersSeeOnlyTheChecks checks that the value which Filters read of a
// request gives them its checks alone: what else it holds may point into a body
// whose memory another request has by then.
func TestFiltersSeeOnlyTheChecks(t *testing.T) {
	n := newNode(t, 1<<20)
	p, l := n.passThrough()
	if _, refused := n.run(p, l, post(`{"query":"{a}"}`), func(x filter.Exchange) error {
		if _, ok := x.Protocol().(gql.Checker); !ok {
			t.Errorf("Protocol is a %T, which checks nothing", x.Protocol())
		}
		if _, ok := x.Protocol().(interface{ Operation() *gql.Operation }); ok {
			t.Error("a Filter reaches the operation")
		}
		return nil
	}); refused != nil {
		t.Fatalf("the request is answered %s", refused.Body)
	}
}

// TestQueryStringBesideRequest checks which parameters go to the Upstream beside
// the request, for a GET and a POST: those that Policies wrote, whatever the client
// sent under the same name, and none that only the client sent
// (docs/architecture/07-multi-protocol.md "Reading a document").
func TestQueryStringBesideRequest(t *testing.T) {
	edit := func(edits ...httpfield.QueryEdit) func(filter.Exchange) error {
		return func(x filter.Exchange) error { x.Message().EditQuery(edits...); return nil }
	}
	replace := func(q string) func(filter.Exchange) error {
		return func(x filter.Exchange) error { x.Message().SetRawQuery(q); return nil }
	}
	const operation = "query=" + "query%7Ba%7D"
	for _, tt := range []struct {
		name, client string
		policy       func(filter.Exchange) error
		want         string // beside the request, or the message of a refusal
		refused      bool
	}{
		{"nobody touches the client's", "tenant=acme", edit(), "", false},
		{"set to the value that the client sent", "tenant=acme", edit(httpfield.SetParam("tenant", "acme")), "tenant=acme", false},
		{"set to another value", "tenant=acme", edit(httpfield.SetParam("tenant", "b c")), "tenant=b%20c", false},
		{"set where the client sent none", "x=1", edit(httpfield.SetParam("tenant", "acme")), "tenant=acme", false},
		{"added beside the client's own", "tenant=evil", edit(httpfield.AddParam("tenant", "acme")), "tenant=acme", false},
		{"added with the value that the client sent", "tenant=acme", edit(httpfield.AddParam("tenant", "acme")), "tenant=acme", false},
		{"removed", "tenant=acme&x=1", edit(httpfield.RemoveParam("tenant")), "", false},
		{"written and removed by a later Policy", "", edit(httpfield.SetParam("tenant", "acme"), httpfield.RemoveParam("tenant")), "", false},
		{"a part of the request in another spelling", "", edit(httpfield.SetParam("Query", "{b}")), "another spelling", true},
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			t.Run(method+" "+tt.name, func(t *testing.T) {
				n := newNode(t, 1<<20)
				p, l := n.passThrough()
				r := arrival(method, "/graphql?"+tt.client, `{"query":"{a}"}`, http.Header{"Content-Type": {"application/json"}})
				if method == http.MethodGet {
					r = arrival(method, "/graphql?query={a}&"+tt.client, "", nil)
				}
				got, refused := n.run(p, l, r, tt.policy)
				if tt.refused {
					if message := wantError(t, refused, http.StatusBadRequest, gql.CodeRefused); !strings.Contains(message, tt.want) {
						t.Errorf("the message is %q, want %q in it", message, tt.want)
					}
					return
				}
				if refused != nil {
					t.Fatalf("the request is answered %d %s", refused.Status, refused.Body)
				}
				want := tt.want
				if method == http.MethodGet {
					want = strings.TrimSuffix(operation+"&"+tt.want, "&")
				}
				if got.query != want {
					t.Errorf("the leg sends the query string %q, want %q", got.query, want)
				}
			})
		}
	}
	t.Run("a POST whose whole query string a Filter replaces", func(t *testing.T) {
		n := newNode(t, 1<<20)
		p, l := n.passThrough()
		got, refused := n.run(p, l, arrival(http.MethodPost, "/graphql?tenant=evil", `{"query":"{a}"}`, http.Header{"Content-Type": {"application/json"}}), replace("tenant=evil&key=1"))
		if refused != nil || got.query != "tenant=evil&key=1" {
			t.Errorf("the leg sends %+v, answered %v, want all that the Filter wrote", got, refused)
		}
	})
	t.Run("a GET whose whole query string a Filter replaces", func(t *testing.T) {
		n := newNode(t, 1<<20)
		p, l := n.passThrough()
		got, refused := n.run(p, l, arrival(http.MethodGet, "/graphql?tenant=evil&query={a}", "", nil), replace("query={a}&tenant=evil&key=1"))
		if refused != nil || got.query != operation+"&tenant=evil&key=1" {
			t.Errorf("the leg sends %+v, answered %v, want all that the Filter wrote", got, refused)
		}
	})
	for name, q := range map[string]string{"changes": "query={b}", "drops": "tenant=a", "adds to": "query={a}&operationName=a"} {
		t.Run("a GET in whose query string a Filter "+name+" the request", func(t *testing.T) {
			n := newNode(t, 1<<20)
			p, l := n.passThrough()
			_, refused := n.run(p, l, get("query", "{a}"), replace(q))
			if message := wantError(t, refused, http.StatusBadRequest, gql.CodeRefused); !strings.Contains(message, "not the one that was read") {
				t.Errorf("the message is %q", message)
			}
		})
	}
}

// TestContentTypeOfGet checks that a Content-Type which a Policy gives a GET goes
// to the Upstream, the very one that the Policies read the request under too.
func TestContentTypeOfGet(t *testing.T) {
	for _, value := range []string{gql.MediaTypeJSON, "text/plain"} {
		t.Run(value, func(t *testing.T) {
			n := newNode(t, 1<<20)
			p, l := n.passThrough()
			got, refused := n.run(p, l, get("query", "{a}"), func(x filter.Exchange) error {
				x.Header().Set("Content-Type", value)
				return nil
			})
			if refused != nil || got.header.Get("Content-Type") != value {
				t.Errorf("the leg sends %+v, answered %v, want the Content-Type %q", got, refused, value)
			}
		})
	}
}

// TestChangedRequest checks what becomes of a request whose body a Policy changed
// after the checks: it is read once more, and another operation than the client's
// is held to the same rules.
func TestChangedRequest(t *testing.T) {
	const client = `{"query":"query Q($a:Int){f(x:$a)}","variables":{"a":1}}`
	deep := "{a" + strings.Repeat("{a", 12) + strings.Repeat("}", 13)
	body := func(b string) func(filter.Exchange) error {
		return func(x filter.Exchange) error { return x.Message().SetBody(t.Context(), []byte(b)) }
	}
	for _, tt := range []struct {
		name, body string
		want       string // the body that goes on, or empty
		status     int
		code, text string
	}{
		{"other variables", `{"query":"query Q($a:Int){f(x:$a)}","operationName":"Q","variables":{"a": 2}}`, `{"query":"query Q($a:Int){f(x:$a)}","operationName":"Q","variables":{"a":2}}`, 0, "", ""},
		{"another operation within the limits", `{"query":"{ b }"}`, `{"query":"query{b}"}`, 0, "", ""},
		{"an operation past a limit", `{"query":"` + deep + `"}`, "", http.StatusBadRequest, gql.CodeRefused, "deep"},
		{"a subscription", `{"query":"subscription{a}"}`, "", http.StatusBadRequest, gql.CodeRefused, "subscription"},
		{"no JSON", `{"query":`, "", http.StatusBadRequest, gql.CodeNotJSON, "not strict JSON"},
		{"nothing", ``, "", http.StatusBadRequest, gql.CodeNotJSON, "not strict JSON"},
		{"a member in other letters", `{"query":"{a}","Query":"{b}"}`, "", http.StatusBadRequest, gql.CodeRefused, "other letters"},
	} {
		for _, method := range []string{http.MethodPost, http.MethodGet} {
			t.Run(method+" "+tt.name, func(t *testing.T) {
				n := newNode(t, 1<<20)
				p, l := n.passThrough()
				r := post(client)
				if method == http.MethodGet {
					r = get("query", "query Q($a:Int){f(x:$a)}", "variables", `{"a":1}`)
				}
				got, refused := n.run(p, l, r, body(tt.body))
				if tt.code != "" {
					if message := wantError(t, refused, tt.status, tt.code); !strings.Contains(message, tt.text) {
						t.Errorf("the message is %q, want %q in it", message, tt.text)
					}
					return
				}
				if refused != nil {
					t.Fatalf("the request is answered %d %s", refused.Status, refused.Body)
				}
				want, is := tt.want, got.body
				if method == http.MethodGet {
					o, err := gql.DecodeBody([]byte(tt.want), nil)
					if err != nil {
						t.Fatal(err)
					}
					want, is = o.Query, ""
					if v, err := url.ParseQuery(got.query); err == nil && got.body == "" {
						is = v.Get("query")
					}
				}
				if is != want {
					t.Errorf("the leg sends %s ?%s, want %s", got.body, got.query, want)
				}
			})
		}
	}
	t.Run("a mutation in a GET", func(t *testing.T) {
		n := newNode(t, 1<<20)
		p, l := n.passThrough()
		_, refused := n.run(p, l, get("query", "{a}"), body(`{"query":"mutation{a}"}`))
		if message := wantError(t, refused, http.StatusBadRequest, gql.CodeRefused); !strings.Contains(message, "mutation") {
			t.Errorf("the message is %q", message)
		}
	})
	t.Run("a POST whose media type is JSON no longer", func(t *testing.T) {
		n := newNode(t, 1<<20)
		p, l := n.passThrough()
		_, refused := n.run(p, l, post(client), func(x filter.Exchange) error {
			x.Header().Set("Content-Type", "application/x-www-form-urlencoded")
			return nil
		})
		if message := wantError(t, refused, http.StatusBadRequest, gql.CodeRefused); !strings.Contains(message, "JSON media type") {
			t.Errorf("the message is %q", message)
		}
	})
}

// TestIdempotentOperations checks which operations an Upstream may get twice at the same
// time: a query, by POST as well, and never a mutation. That is the type of the operation
// that goes out, whatever the client had sent before a Policy changed it
// (docs/architecture/09-traffic-management-and-resilience.md "Hedging").
func TestIdempotentOperations(t *testing.T) {
	const query, mutation = `{"query":"{a}"}`, `{"query":"mutation{a}"}`
	body := func(b string) func(filter.Exchange) error {
		return func(x filter.Exchange) error { return x.Message().SetBody(t.Context(), []byte(b)) }
	}
	same := func(filter.Exchange) error { return nil }
	events := func(r *http.Request) *http.Request {
		r.Header.Set("Accept", gql.MediaTypeEvents)
		return r
	}
	for _, tt := range []struct {
		name   string
		r      *http.Request
		policy func(filter.Exchange) error
		want   snapshot.Idempotency
	}{
		{"a query by POST", post(query), same, snapshot.Idempotent},
		{"a query by GET", get("query", "{a}"), same, snapshot.Idempotent},
		{"a query whose client takes events alone", events(post(query)), same, snapshot.Idempotent},
		{"a mutation", post(mutation), same, snapshot.NotIdempotent},
		{"the mutation among two operations", post(`{"query":"query Q{a} mutation M{a}","operationName":"M"}`), same, snapshot.NotIdempotent},
		{"the query among two operations", post(`{"query":"query Q{a} mutation M{a}","operationName":"Q"}`), same, snapshot.Idempotent},
		{"a query that a Policy made another one", post(query), body(`{"query":"{b}"}`), snapshot.Idempotent},
		{"a query by GET that a Policy made another one", get("query", "{a}"), body(`{"query":"{b}"}`), snapshot.Idempotent},
		{"a query that a Policy made a mutation", post(query), body(mutation), snapshot.NotIdempotent},
		{"a mutation that a Policy made a query", post(mutation), body(query), snapshot.Idempotent},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newNode(t, 1<<20)
			p, l := n.passThrough()
			got, refused := n.run(p, l, tt.r, tt.policy)
			if refused != nil {
				t.Fatalf("the request is answered %d %s", refused.Status, refused.Body)
			}
			if got.idempotency != tt.want {
				t.Errorf("the leg of %s ?%s %s has the idempotency %d, want %d", got.method, got.query, got.body, got.idempotency, tt.want)
			}
		})
	}
}

// TestRefusedBeforePolicies checks the requests that no Policy sees, since they
// have no operation that runs here, each in the words of GraphQL and in the media
// type that its client takes.
func TestRefusedBeforePolicies(t *testing.T) {
	type fields = map[string][]string
	const a = `{"query":"{a}"}`
	for _, tt := range []struct {
		name                    string
		method, target, payload string
		h                       fields
		code, text              string
	}{
		{"not JSON", "POST", "/graphql", `{"query":"{a}"`, nil, gql.CodeNotJSON, "not strict JSON"},
		{"a member twice", "POST", "/graphql", `{"query":"{a}","query":"{b}"}`, nil, gql.CodeNotJSON, "not strict JSON"},
		{"no body", "POST", "/graphql", "", nil, gql.CodeNotJSON, "not strict JSON"},
		{"a batch", "POST", "/graphql", "[" + a + "]", nil, gql.CodeRefused, "is a list"},
		{"a form", "POST", "/graphql", "query={a}", fields{"Content-Type": {"application/x-www-form-urlencoded"}}, gql.CodeRefused, "JSON media type"},
		{"a multipart body", "POST", "/graphql", "--b\r\n", fields{"Content-Type": {"multipart/form-data; boundary=b"}}, gql.CodeRefused, "JSON media type"},
		{"another charset", "POST", "/graphql", a, fields{"Content-Type": {"application/json; charset=utf-7"}}, gql.CodeRefused, "another charset"},
		{"another charset in the extended form", "POST", "/graphql", a, fields{"Content-Type": {"application/json; charset*=UTF-8''utf-7"}}, gql.CodeRefused, "another charset"},
		{"two Content-Type fields", "POST", "/graphql", a, fields{"Content-Type": {"application/json", "text/plain"}}, gql.CodeRefused, "JSON media type"},
		{"one operation as JSON and one in the query string", "POST", "/graphql?query={b}", a, nil, gql.CodeRefused, "query string of a POST"},
		{"neither a document nor a hash", "POST", "/graphql", `{"variables":{}}`, nil, gql.CodeRefused, "neither a document"},
		{"a document that is not GraphQL", "POST", "/graphql", `{"query":"{a"}`, nil, gql.CodeRefused, ""},
		{"a document with the hash of another", "POST", "/graphql", `{"query":"{a}","extensions":` + persisted("{b}") + `}`, nil, gql.CodeRefused, "names by its hash"},
		{"a subscription", "POST", "/graphql", `{"query":"subscription{a}"}`, nil, gql.CodeRefused, "subscription"},
		{"a GET with a body", "GET", "/graphql?query={a}", a, nil, gql.CodeRefused, "has a body too"},
		{"a mutation in a GET", "GET", "/graphql?query=mutation{a}", "", nil, gql.CodeRefused, "runs no mutation"},
		{"a subscription in a GET", "GET", "/graphql?query=subscription{a}", "", nil, gql.CodeRefused, "subscription"},
		{"a HEAD", "HEAD", "/graphql?query={a}", "", nil, gql.CodeRefused, "is a GET or a POST"},
	} {
		if tt.h == nil {
			tt.h = fields{"Content-Type": {"application/json"}}
		}
		for accept, want := range map[string]string{
			"": gql.MediaTypeJSON, "application/json": gql.MediaTypeJSON, "application/graphql-response+json, application/json;q=0.9": gql.MediaTypeResult,
		} {
			t.Run(tt.name+" for "+accept, func(t *testing.T) {
				n := newNode(t, 1<<20)
				p, l := n.passThrough(limits(gql.DefaultRules()))
				r := arrival(tt.method, tt.target, tt.payload, tt.h)
				if accept != "" {
					r.Header.Set("Accept", accept)
				}
				_, refused := n.run(p, l, r, func(filter.Exchange) error {
					t.Error("a Policy sees the request")
					return nil
				})
				if message := wantError(t, refused, http.StatusBadRequest, tt.code); !strings.Contains(message, tt.text) {
					t.Errorf("the message is %q, want %q in it", message, tt.text)
				}
				if got := refused.Header.Get("Content-Type"); got != want {
					t.Errorf("the answer is %q, want %q", got, want)
				}
			})
		}
	}
}

// shown is a span that keeps its attributes.
type shown map[string]string

func (s shown) SetAttr(key string, v slog.Value) { s[key] = v.String() }
func (shown) Event(string, string)               {}
func (shown) SpanID() [8]byte                    { return [8]byte{} }
func (shown) End(int, string, string)            {}

// TestDescribed covers what the server span says of a request
// (docs/architecture/10-observability.md "Span model"): the type of the operation that it
// has read, and its name as far as an attribute holds one, whether the request is refused
// after that or not.
func TestDescribed(t *testing.T) {
	const known = "query Known{a}"
	long := strings.Repeat("Long", 65)
	live := post(`{"query":"subscription News{a}"}`)
	live.Header.Set("Accept", "text/event-stream")
	for _, tt := range []struct {
		name      string
		r         *http.Request
		refused   bool
		typ, says string
	}{
		{"a query", post(`{"query":"query Get{a}"}`), false, "query", "Get"},
		{"an anonymous query", post(`{"query":"{a}"}`), false, "query", ""},
		{"a mutation", post(`{"query":"mutation Pay{a}"}`), false, "mutation", "Pay"},
		{"a subscription", live, false, "subscription", "News"},
		{"one of two operations", post(`{"query":"query Get{a}mutation Pay{a}","operationName":"Pay"}`), false, "mutation", "Pay"},
		{"a GET", get("query", "query Get{a}"), false, "query", "Get"},
		{"a document that the Node has", post(`{"extensions":` + persisted(known) + `}`), false, "query", "Known"},
		{"a long name", post(`{"query":"query ` + long + `{a}"}`), false, "query", long[:256]},
		{"a subscription for one result", post(`{"query":"subscription News{a}"}`), true, "subscription", "News"},
		{"an operation past a limit", post(`{"query":"query Deep` + strings.Repeat("{a", 13) + strings.Repeat("}", 13) + `"}`), true, "query", "Deep"},
		{"a document that does not parse", post(`{"query":"query Get{a"}`), true, "", ""},
		{"an operation that is not there", post(`{"query":"query Get{a}","operationName":"Pay"}`), true, "", ""},
		{"a hash that nobody knows", post(`{"operationName":"Get","extensions":` + persisted("{b}") + `}`), true, "", ""},
		{"no operation", post(`{}`), true, "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newNode(t, 1<<20)
			if err := n.cache.Register(t.Context(), gql.Hash(known), known); err != nil {
				t.Fatal(err)
			}
			p, _ := n.passThrough()
			x := n.begin(tt.r)
			x.Enter(nil, phase.OnRequestBody, nil)
			v, refused := p.Decode(t.Context(), x.Exchange())
			if (refused != nil) != tt.refused {
				t.Fatalf("Decode refuses the request with %+v, want a refusal: %t", refused, tt.refused)
			}
			if tt.typ == "" {
				if v != nil {
					t.Errorf("Decode = %+v, want nothing", v)
				}
				return
			}
			d, ok := v.(snapshot.Described)
			if !ok {
				t.Fatalf("Decode = %T, which says nothing on a span", v)
			}
			got, want := shown{}, shown{"graphql.operation.type": tt.typ}
			if tt.says != "" {
				want["graphql.operation.name"] = tt.says
			}
			if d.Describe(got); !maps.Equal(got, want) {
				t.Errorf("the span says %v, want %v", got, want)
			}
		})
	}
}

// TestUnknownDocument checks the answers to a hash that nobody knows, which the
// Policies give that apply to the request.
func TestUnknownDocument(t *testing.T) {
	trusted, findings := gql.ParseTrusted([]byte(`{"` + gql.Hash("{a}") + `":"{a}"}`))
	if findings != nil {
		t.Fatal(findings)
	}
	off := gql.Rules{Limits: gql.DefaultLimits()}
	pinned := gql.Rules{Limits: gql.DefaultLimits(), Automatic: true, Trusted: trusted}
	when := func(p *snapshot.Policy, source string, mode v1alpha1.FailureMode) *snapshot.Policy {
		p.When, p.FailureMode = celtest.Program(t, celtest.At(expr.PlacePolicyWhen), source), mode
		return p
	}
	const holds, fails, breaks = `request.method == "POST"`, `request.method == "PUT"`, `request.headers["x-none"] == "a"`
	for _, tt := range []struct {
		name     string
		policies []*snapshot.Policy
		status   int
		code     string
	}{
		{"no Policy", nil, http.StatusOK, gql.CodeQueryNotFound},
		{"a Policy with the defaults", []*snapshot.Policy{limits(gql.DefaultRules())}, http.StatusOK, gql.CodeQueryNotFound},
		{"no automatic persisted queries", []*snapshot.Policy{limits(off)}, http.StatusOK, gql.CodeQueryNotSupported},
		{"no automatic persisted queries in one of two", []*snapshot.Policy{limits(gql.DefaultRules()), limits(off)}, http.StatusOK, gql.CodeQueryNotSupported},
		{"trusted documents", []*snapshot.Policy{limits(pinned)}, http.StatusBadRequest, gql.CodeRefused},
		{"trusted documents in one of two", []*snapshot.Policy{limits(off), limits(pinned)}, http.StatusBadRequest, gql.CodeRefused},
		{"a when that holds", []*snapshot.Policy{when(limits(off), holds, v1alpha1.FailureModeClosed)}, http.StatusOK, gql.CodeQueryNotSupported},
		{"a when that does not", []*snapshot.Policy{when(limits(off), fails, v1alpha1.FailureModeClosed)}, http.StatusOK, gql.CodeQueryNotFound},
		{"a when that fails, closed", []*snapshot.Policy{when(limits(off), breaks, v1alpha1.FailureModeClosed)}, http.StatusOK, gql.CodeQueryNotSupported},
		{"a when that fails, open", []*snapshot.Policy{when(limits(off), breaks, v1alpha1.FailureModeOpen)}, http.StatusOK, gql.CodeQueryNotFound},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newNode(t, 1<<20)
			p, l := n.passThrough(tt.policies...)
			_, refused := n.run(p, l, post(`{"extensions":`+persisted("{unknown}")+`}`))
			wantError(t, refused, tt.status, tt.code)
		})
	}
}

// TestKnownDocuments checks that a hash alone runs its document, one that a client
// registered and one that a Policy trusts.
func TestKnownDocuments(t *testing.T) {
	trusted, findings := gql.ParseTrusted([]byte(`{"` + gql.Hash("{a}") + `":"{a}"}`))
	if findings != nil {
		t.Fatal(findings)
	}
	n := newNode(t, 1<<20)
	if err := n.cache.Register(t.Context(), gql.Hash("{ b }"), "{ b }"); err != nil {
		t.Fatal(err)
	}
	pinned := limits(gql.Rules{Limits: gql.DefaultLimits(), Automatic: true, Trusted: trusted})
	for _, tt := range []struct {
		name     string
		policies []*snapshot.Policy
		r        *http.Request
		want     string
	}{
		{"registered, in a POST", nil, post(`{"extensions":` + persisted("{ b }") + `}`), `{"query":"query{b}"}`},
		{"registered, in a GET", nil, get("extensions", persisted("{ b }")), "query=" + url.QueryEscape("query{b}")},
		{"trusted, in a POST", []*snapshot.Policy{pinned}, post(`{"extensions":` + persisted("{a}") + `}`), `{"query":"query{a}"}`},
		{"trusted, in a GET", []*snapshot.Policy{pinned}, get("extensions", persisted("{a}")), "query=" + url.QueryEscape("query{a}")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, l := n.passThrough(tt.policies...)
			got, refused := n.run(p, l, tt.r)
			if refused != nil || got.body+got.query != tt.want {
				t.Errorf("the leg sends %+v, answered %v, want %q", got, refused, tt.want)
			}
		})
	}
}

// TestRegistration checks which documents a client leaves on the Node: one that it
// sent with its hash, on a request that every Policy let through, unless one of
// those that checked it keeps clients from it.
func TestRegistration(t *testing.T) {
	const document = "{ a }"
	with := `{"query":"` + document + `","extensions":` + persisted(document) + `}`
	off := gql.Rules{Limits: gql.DefaultLimits()}
	no := errors.New("refused")
	for _, tt := range []struct {
		name   string
		body   string
		policy *snapshot.Policy
		check  bool
		after  error
		want   bool
	}{
		{"with its hash", with, nil, false, nil, true},
		{"without", `{"query":"{ a }"}`, nil, false, nil, false},
		{"a Policy that lets clients", with, limits(gql.DefaultRules()), true, nil, true},
		{"a Policy that does not", with, limits(off), true, nil, false},
		{"a Policy that does not and does not apply", with, limits(off), false, nil, true},
		{"a later Policy that refuses the request", with, limits(gql.DefaultRules()), true, no, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newNode(t, 1<<20)
			var policies []*snapshot.Policy
			if tt.policy != nil {
				policies = append(policies, tt.policy)
			}
			p, l := n.passThrough(policies...)
			_, refused := n.run(p, l, post(tt.body), func(x filter.Exchange) error {
				if _, known, _ := n.cache.Document(t.Context(), gql.Hash(document)); known {
					t.Error("the document is registered before the checks are over")
				}
				if tt.check {
					return tt.policy.Filter.(ruled).check(x)
				}
				return nil
			}, func(filter.Exchange) error { return tt.after })
			if (refused != nil) != (tt.after != nil) {
				t.Fatalf("the request is answered %v", refused)
			}
			if _, known, _ := n.cache.Document(t.Context(), gql.Hash(document)); known != tt.want {
				t.Errorf("the document is registered: %v, want %v", known, tt.want)
			}
		})
	}
}

// TestDefaultLimits checks that the default limits hold where no Policy sets any,
// before one Policy sees the request on a Route without a validation.graphql
// Policy, and before the first leg for a request that those of the Route do not
// apply to.
func TestDefaultLimits(t *testing.T) {
	deep := `{"query":"{a` + strings.Repeat("{a", 12) + strings.Repeat("}", 13) + `"}`
	for _, tt := range []struct {
		name     string
		policies []*snapshot.Policy
		seen     bool
	}{
		{"no Policy", nil, false},
		{"a Policy that does not apply", []*snapshot.Policy{limits(gql.Rules{Limits: gql.Limits{MaxDepth: 50}})}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newNode(t, 1<<20)
			p, l := n.passThrough(tt.policies...)
			seen := false
			_, refused := n.run(p, l, post(deep), func(filter.Exchange) error { seen = true; return nil })
			if message := wantError(t, refused, http.StatusBadRequest, gql.CodeRefused); !strings.Contains(message, "deep") {
				t.Errorf("the message is %q", message)
			}
			if seen != tt.seen {
				t.Errorf("a Policy sees the request: %v, want %v", seen, tt.seen)
			}
		})
	}
}

// TestMemory checks what a request reserves: what its operation takes while the
// Policies check it, the text that a changed one is compared with until the end,
// and nothing beyond.
func TestMemory(t *testing.T) {
	document := "{" + strings.Repeat("a ", 900) + "}"
	n := newNode(t, 1<<20)
	p, l := n.passThrough()
	x := n.begin(post(`{"query":"` + document + `"}`))
	before := n.budget.Used()
	x.Enter(nil, phase.OnRequestBody, nil)
	v, refused := p.Decode(t.Context(), x.Exchange())
	if refused != nil {
		t.Fatalf("the request is answered %s", refused.Body)
	}
	x.SetProtocol(v)
	during := n.budget.Used()
	if during < before+900*64 {
		t.Errorf("%d bytes are reserved while Policies check, %d before", during, before)
	}
	if u, err := p.Forward(t.Context(), x.Outbound()); err != nil || u.Generated != nil || l.got == nil {
		t.Fatalf("Forward = %+v, %v", u, err)
	}
	if after := n.budget.Used(); after >= during {
		t.Errorf("%d bytes are reserved while the leg runs, %d before", after, during)
	}
	n.pool.Put(x)
	if left := n.budget.Used(); left != 0 {
		t.Errorf("%d bytes stay reserved", left)
	}
}

// TestCacheable checks which requests the Response Cache is for: a GET that names its
// document by a hash. What the answer takes is reserved for that long, and a request
// that there is no room for is none for the cache.
func TestCacheable(t *testing.T) {
	const document = "query{a}"
	p, _ := newNode(t, 1<<20).passThrough()
	head := get("extensions", persisted(document))
	head.Method = http.MethodHead
	for _, tt := range []struct {
		name string
		r    *http.Request
		want bool
	}{
		{"a GET with a hash", get("extensions", persisted(document)), true},
		{"a GET with a document and its hash", get("query", document, "extensions", persisted(document), "variables", `{"a":1}`, "x", "1"), true},
		{"a GET with a document", get("query", document), false},
		{"a GET with other extensions", get("query", document, "extensions", `{"a":1}`), false},
		{"a GET that reads no way", get("query", document, "query", document, "extensions", persisted(document)), false},
		{"a GET without a request", arrival(http.MethodGet, "/graphql", "", nil), false},
		{"a HEAD with a hash", head, false},
		{"a POST with a hash", post(`{"query":` + quoted(document) + `,"extensions":` + persisted(document) + `}`), false},
	} {
		l := &allocs.Ledger{Refusal: filter.ErrBudget}
		if got := p.Cacheable(tt.r, l); got != tt.want {
			t.Errorf("%s: Cacheable = %t, want %t", tt.name, got, tt.want)
		}
		if asked := tt.r.Method == http.MethodGet && tt.r.URL.RawQuery != ""; (l.Peak > 0) != asked || l.Reserved != 0 {
			t.Errorf("%s: %d bytes are reserved at most and %d at the end", tt.name, l.Peak, l.Reserved)
		}
		for after := 1; after < l.Calls; after++ {
			none := &allocs.Ledger{After: after, Refusal: filter.ErrBudget}
			if p.Cacheable(tt.r, none) || none.Reserved != 0 {
				t.Errorf("%s: Cacheable with room for %d reservations of %d, and %d bytes are left", tt.name, after, l.Calls, none.Reserved)
			}
		}
	}
}

// TestRecheck checks that a request the Response Cache kept is held to the rules of
// every Policy, whatever its when says of a request without a client, or to the
// defaults without one, that it leaves nothing reserved, and that the Upstream is asked for
// JSON again where its client took an event stream alone.
func TestRecheck(t *testing.T) {
	const document = "query Q($a:Int){a(b:$a){c}}"
	never := func(p *snapshot.Policy) *snapshot.Policy {
		p.When = celtest.Program(t, celtest.At(expr.PlacePolicyWhen), "false")
		return p
	}
	shallow, wide := gql.DefaultRules(), gql.DefaultRules()
	shallow.Limits.MaxDepth, wide.Limits.MaxFields = 1, 2000
	many := "query{" + strings.Repeat("a ", 1500) + "}"
	kept := func(document string, more ...string) *http.Request { return get(append(more, "query", document)...) }
	for _, tt := range []struct {
		name     string
		r        *http.Request
		policies []*snapshot.Policy
		code     string
		text     string
	}{
		{"within the defaults", kept(document, "variables", `{"a":1}`, "tenant", "acme"), nil, "", ""},
		{"past the defaults", kept(many), nil, gql.CodeRefused, "over the limit of 1000"},
		{"within the limits of the Policy", kept(many), []*snapshot.Policy{limits(wide)}, "", ""},
		{"past the limit of one of two", kept(document), []*snapshot.Policy{limits(wide), limits(shallow)}, gql.CodeRefused, "over the limit of 1"},
		{"past the limit of a Policy for other clients", kept(document), []*snapshot.Policy{never(limits(shallow))}, gql.CodeRefused, "over the limit of 1"},
		{"a mutation", kept("mutation{a}"), nil, gql.CodeRefused, "a GET runs no mutation"},
		{"a subscription", kept("subscription{a}"), nil, gql.CodeRefused, "subscription"},
		{"no request", arrival(http.MethodGet, "/graphql?a=1", "", nil), nil, gql.CodeRefused, "neither a document"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newNode(t, 1<<20)
			p, _ := n.passThrough(tt.policies...)
			x := n.begin(tt.r)
			before := n.budget.Used()
			v, err := p.Recheck(t.Context(), x.Exchange())
			var e *gql.Error
			switch {
			case v != nil:
				t.Errorf("Recheck = %v, want nothing for a leg to know", v)
			case tt.code == "" && err != nil:
				t.Errorf("Recheck = %v, want the request to go", err)
			case tt.code != "" && (!errors.As(err, &e) || e.Code != tt.code || !strings.Contains(e.Message, tt.text)):
				t.Errorf("Recheck = %v, want %s with %q", err, tt.code, tt.text)
			}
			if left := n.budget.Used(); left != before {
				t.Errorf("%d bytes are reserved after the check, %d before", left, before)
			}
		})
	}
	// The answer that the Node has kept is a result in JSON, whatever its client accepted.
	for accept, want := range map[string]string{eventsAccept: accepted, "application/json, " + eventsAccept: "application/json, " + eventsAccept, "*/*": "*/*"} {
		n := newNode(t, 1<<20)
		p, _ := n.passThrough()
		r := kept(document)
		r.Header["Accept"] = []string{accept}
		x := n.begin(r)
		if _, err := p.Recheck(t.Context(), x.Exchange()); err != nil {
			t.Errorf("Recheck = %v", err)
		}
		if got := x.Exchange().Header().Get("Accept"); got != want {
			t.Errorf("the request of a client that accepted %q goes out again with %q, want %q", accept, got, want)
		}
	}
	n := newNode(t, 128<<10)
	p, _ := n.passThrough()
	if _, err := p.Recheck(t.Context(), n.begin(kept(many)).Exchange()); !errors.Is(err, filter.ErrBudget) {
		t.Errorf("Recheck = %v without room for the operation, want %v", err, filter.ErrBudget)
	}
}

// TestSpentBudget checks the answer to a request that finds no room for its
// operation: the problem document of RZ-RT-004.
func TestSpentBudget(t *testing.T) {
	n := newNode(t, 128<<10)
	p, l := n.passThrough()
	_, refused := n.run(p, l, post(`{"query":"{`+strings.Repeat("a ", 1000)+`}"}`))
	if refused == nil || refused.Status != http.StatusServiceUnavailable || refused.Code != "RZ-RT-004" || refused.Body != nil {
		t.Errorf("the request is answered %+v, want the problem document of 503 RZ-RT-004", refused)
	}
}

// TestRequestThatWasNotDecoded checks that a request which reaches Forward without
// the value of Decode is a fault, and goes to no Upstream.
func TestRequestThatWasNotDecoded(t *testing.T) {
	n := newNode(t, 1<<20)
	p, l := n.passThrough()
	x := n.begin(post(`{"query":"{a}"}`))
	if u, err := p.Forward(t.Context(), x.Outbound()); u != nil || !errors.Is(err, errNotDecoded) || l.got != nil {
		t.Errorf("Forward = %+v, %v, want %v", u, err, errNotDecoded)
	}
}

// TestPolicyWithoutRules checks that a Policy whose Filter is another type's is
// refused when the Route is compiled, and one without a Filter is passed over.
func TestPolicyWithoutRules(t *testing.T) {
	other := &snapshot.Policy{Name: "other", Filter: filterOnly{}}
	if _, err := NewPassThrough(Config{Policies: []*snapshot.Policy{other}}); err == nil || !strings.Contains(err.Error(), `"other"`) {
		t.Errorf("NewPassThrough = %v, want an error that names the Policy", err)
	}
	if _, err := NewPassThrough(Config{Policies: []*snapshot.Policy{{Name: "failed"}}}); err != nil {
		t.Errorf("NewPassThrough = %v for a Policy without a Filter", err)
	}
}

// filterOnly is a Filter without rules for operations.
type filterOnly struct{}

// Handle implements filter.Filter.
func (filterOnly) Handle(context.Context, phase.Phase, filter.Exchange) filter.Result {
	return filter.Next()
}
