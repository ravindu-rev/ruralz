// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/mockgraph"
)

// graphExampleDoc shows the example Bundle of a federated graph.
const graphExampleDoc = "docs/architecture/07-multi-protocol.md#graphql-example-bundle"

// The shop of the example Bundle of a federated graph.
const (
	graphExample = "graphql-bundle"
	shopHost     = "api.shop.example"
	// shopPage is the origin of its web pages.
	shopPage = "https://www.shop.example"
	// noProduct is a product that the shop does not have, and unreviewed begins the
	// names of those for which the service of the reviews is down.
	noProduct  = "none"
	unreviewed = "unreviewed"
)

// startShopGraph starts the two services of the shop. Anybody may keep their answers for a
// minute.
func startShopGraph(t testing.TB) (products, reviews *agentPeer) {
	t.Helper()
	product := func(id any) mockgraph.Object {
		return mockgraph.Object{mockgraph.TypeName: "Product", "id": id, "name": "Lamp " + fmt.Sprint(id), "price": 4200}
	}
	serve := func(s *mockgraph.Service) *agentPeer {
		return startPeer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			if s.Query == nil && bytes.Contains(body, []byte(unreviewed)) {
				http.Error(w, "down", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", resultType)
			w.Header().Set("Cache-Control", "public, max-age=60")
			_, _ = w.Write(s.Answer(r.Header, body)) //nolint:gosec // G705: a service that no browser asks.
		})
	}
	return serve(&mockgraph.Service{Query: mockgraph.Object{
			"product": mockgraph.Field(func(c mockgraph.Call) any {
				if c.Arguments["id"] == noProduct {
					return nil
				}
				return product(c.Arguments["id"])
			}),
			"products": mockgraph.Field(func(c mockgraph.Call) any {
				var out []any
				for i := range int(c.Arguments["first"].(float64)) {
					out = append(out, product(fmt.Sprint(i)))
				}
				return out
			}),
		}}), serve(&mockgraph.Service{Entities: map[string]func(map[string]any) mockgraph.Object{
			"Product": func(r map[string]any) mockgraph.Object {
				return mockgraph.Object{mockgraph.TypeName: "Product", "id": r["id"], "reviews": mockgraph.Field(func(c mockgraph.Call) any {
					var out []any
					for i := range int(c.Arguments["first"].(float64)) {
						out = append(out, mockgraph.Object{mockgraph.TypeName: "Review", "stars": 5 - i%2, "text": fmt.Sprintf("review %d of %v", i, r["id"])})
					}
					return out
				})}
			},
		}})
}

// shopProduct returns the product id as clients get it, with n reviews, or with null
// for them when n is 0.
func shopProduct(id string, n int) string {
	reviews := "null"
	if n > 0 {
		each := make([]string, n)
		for i := range each {
			each[i] = fmt.Sprintf(`{"stars":%d,"text":"review %d of %s"}`, 5-i%2, i, id)
		}
		reviews = "[" + strings.Join(each, ",") + "]"
	}
	return fmt.Sprintf(`{"id":%q,"name":"Lamp %s","price":4200,"reviews":%s}`, id, id, reviews)
}

// TestGraphQLExample runs the example Bundle of a federated graph
// (examples/graphql-bundle) with the services of the shop behind it: what a page of the
// shop and a REST client get, whom a Node asks for it, and what is left of that while
// one service is down.
func TestGraphQLExample(t *testing.T) {
	t.Parallel()
	node.NeedServed(t, graphQLRoutes())
	t.Logf("rule: %s", graphExampleDoc)
	pins := pinned{}
	for _, name := range []string{"graphql/shop.supergraph.graphql", "graphql/documents.json"} {
		b, err := os.ReadFile(filepath.Join(examplesDir, graphExample, filepath.FromSlash(name)))
		if err != nil {
			t.Fatal(err)
		}
		pins[name] = b
	}
	// The documents of the pages by the name of their operation, with their hashes.
	type document struct{ hash, text string }
	documents := map[string]document{}
	var trusted map[string]string
	if err := json.Unmarshal(pins["graphql/documents.json"], &trusted); err != nil {
		t.Fatal(err)
	}
	for hash, text := range trusted {
		name, _, _ := strings.Cut(strings.TrimPrefix(text, "query "), "(")
		documents[name] = document{hash, text}
	}
	top := newTopology(t, pins)
	products, reviews := startShopGraph(t)
	g := startPinned(t, top, exampleBundle(t, graphExample, "products.shop.svc:4001", products.addr, "reviews.shop.svc:4002", reviews.addr), pins)

	eachProto(t, tlsProtos(), func(t *testing.T, p proto) {
		// asked fails t unless the services got that many requests since the last call.
		asked := func(t *testing.T, ofProducts, ofReviews int) {
			t.Helper()
			if a, b := len(products.take()), len(reviews.take()); a != ofProducts || b != ofReviews {
				t.Errorf("the services got %d and %d requests, want %d and %d", a, b, ofProducts, ofReviews)
			}
		}
		// kept sends r until the Response Cache answers it, and holds every answer to
		// check. The Node keeps an answer behind its response, so a few may still be made
		// of one request to each service.
		kept := func(t *testing.T, r request, check func(*response)) {
			t.Helper()
			ctx := guard(t, exchangeGuard)
			for !t.Failed() {
				answer := g.do(t, p, r)
				check(answer)
				got := answer.Header.Get("Cache-Status")
				if strings.HasPrefix(got, "ruralz;hit") {
					asked(t, 0, 0)
					return
				}
				asked(t, 1, 1)
				if ctx.Err() != nil {
					t.Fatalf("the answer is never kept: %q", got)
				}
			}
		}
		// retried is g.do for a request that has the Node wait before it asks a service
		// once more.
		retried := func(t *testing.T, r request) (answer *response) {
			t.Helper()
			if err := advancing(guard(t, exchangeGuard), top, func() error { answer = g.do(t, p, r); return nil }); err != nil {
				t.Fatal(err)
			}
			return answer
		}
		page := [][2]string{{"Origin", shopPage}}
		// byHash asks for the document name as a page does, which sends the hash alone.
		byHash := func(name, variables string) request {
			query := url.Values{"extensions": {"{" + strings.TrimPrefix(persistedBy(documents[name].hash), `"extensions":{`)}, "variables": {variables}}
			return request{Target: "/graphql?" + query.Encode(), Host: shopHost, Header: page}
		}
		sent := func(body string) request {
			return request{Method: http.MethodPost, Target: "/graphql", Host: shopHost, Header: append(page, [2]string{"Content-Type", jsonType}), Body: []byte(body)}
		}
		id := "of-" + p.String()

		t.Run("a page", func(t *testing.T) {
			r := g.do(t, p, request{Method: http.MethodOptions, Target: "/graphql", Host: shopHost, Header: append(page,
				[2]string{"Access-Control-Request-Method", http.MethodPost}, [2]string{"Access-Control-Request-Headers", "content-type"})})
			if r.Status != http.StatusNoContent || r.Header.Get("Access-Control-Allow-Origin") != shopPage {
				t.Errorf("the answer to a preflight request is %v with %v", r, r.Header)
			}
			asked(t, 0, 0)

			// The Response Cache has the answer to a GET, and none for a POST.
			variables, want := `{"id":`+quoted(id)+`}`, `{"product":`+shopProduct(id, 5)+`}`
			kept(t, byHash("ProductPage", variables), func(r *response) {
				wantData(t, r, want)
				if r.Header.Get("Access-Control-Allow-Origin") != shopPage {
					t.Errorf("the page may not read its answer: %v", r.Header)
				}
			})
			wantData(t, g.do(t, p, sent(operationBody(documents["ProductPage"].text, `"variables":`+variables))), want)
			asked(t, 1, 1)
			// One subgraph has all of the catalog.
			wantData(t, g.do(t, p, sent(`{"variables":{"first":2},`+persistedBy(documents["Catalog"].hash)+`}`)),
				`{"products":[{"id":"0","name":"Lamp 0","price":4200},{"id":"1","name":"Lamp 1","price":4200}]}`)
			asked(t, 1, 0)

			r = g.do(t, p, sent(operationBody(`{ products(first: 1000) { id } }`)))
			if r.Status != http.StatusBadRequest || !bytes.Contains(r.Body, []byte("RZ-RT-033")) {
				t.Errorf("a document that no page sends = %v, want 400 with RZ-RT-033", r)
			}
			asked(t, 0, 0)
		})

		t.Run("a REST client", func(t *testing.T) {
			kept(t, request{Target: "/v1/products/" + id, Host: shopHost}, func(r *response) {
				if r.Status != http.StatusOK || string(r.Body) != shopProduct(id, 3) || r.Header.Get("Content-Type") != jsonType {
					t.Errorf("the product = %v with %v, want %s", r, r.Header, shopProduct(id, 3))
				}
			})
			if r := g.do(t, p, request{Target: "/v1/products/" + noProduct, Host: shopHost, Header: [][2]string{{"Cache-Control", "no-cache"}}}); r.Status != http.StatusOK || string(r.Body) != "null" {
				t.Errorf("a product that the shop does not have = %v, want null", r)
			}
			asked(t, 1, 0)
		})

		t.Run("while the service of the reviews is down", func(t *testing.T) {
			id := unreviewed + "-" + p.String()
			r := retried(t, byHash("ProductPage", `{"id":`+quoted(id)+`}`))
			wantData(t, r, `{"product":`+shopProduct(id, 0)+`}`, "product RZ-UP-011 a subgraph answered with an error")
			// A request of a query is sent once more.
			asked(t, 1, 2)
			r = retried(t, request{Target: "/v1/products/" + id, Host: shopHost})
			if r.Status != http.StatusOK || string(r.Body) != shopProduct(id, 0) || r.Header.Get("Ruralz-Partial") != "true" {
				t.Errorf("a product without its reviews = %v with %v, want %s", r, r.Header, shopProduct(id, 0))
			}
			asked(t, 1, 2)
		})
	})
}
