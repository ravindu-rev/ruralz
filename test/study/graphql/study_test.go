// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/astparser"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/datasource/graphql_datasource"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/plan"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"
)

// The study's operations.
const (
	topProductsQuery = `query Top { topProducts(first: 2) { name reviews { body } } }`
	reviewSub        = `subscription Added { reviewAdded(upc: "1") { body author } }`
)

// TestPlanningNeedsNoClient: a federated query and a subscription plan,
// against version 1 and version 2 subgraphs, with planner factories that
// hold no HTTP or subscription client, the zero value as Ruralz Control
// and the CLI would build it; a factory over a transport refusing every
// request plans alike and is never called.
func TestPlanningNeedsNoClient(t *testing.T) {
	for _, v1 := range []bool{false, true} {
		zero := leg{url: "http://products.invalid/graphql", factory: &graphql_datasource.Factory[graphql_datasource.Configuration]{}}
		zeroReviews := leg{url: "http://reviews.invalid/graphql", wsURL: "ws://reviews.invalid/graphql", factory: &graphql_datasource.Factory[graphql_datasource.Configuration]{}}
		cfg := planConfig(t, zero, zeroReviews, v1)
		if _, ok := planOperation(t, cfg, topProductsQuery, "Top").plan.(*plan.SynchronousResponsePlan); !ok {
			t.Errorf("v1 %v: the query did not plan synchronously", v1)
		}
		if _, ok := planOperation(t, cfg, reviewSub, "Added").plan.(*plan.SubscriptionResponsePlan); !ok {
			t.Errorf("v1 %v: the subscription did not plan", v1)
		}

		refuse := &refusing{}
		hc := &http.Client{Transport: refuse}
		f, err := graphql_datasource.NewFactory(t.Context(), hc, graphql_datasource.NewGraphQLSubscriptionClient(t.Context(), graphql_datasource.WithUpgradeClient(hc)))
		if err != nil {
			t.Fatal(err)
		}
		cfg = planConfig(t, leg{url: zero.url, factory: f}, leg{url: zeroReviews.url, wsURL: zeroReviews.wsURL, factory: f}, v1)
		planOperation(t, cfg, topProductsQuery, "Top")
		planOperation(t, cfg, reviewSub, "Added")
		if n := refuse.calls.Load(); n != 0 {
			t.Errorf("v1 %v: planning sent %d requests", v1, n)
		}
	}
}

// TestFederationV1NeedsDefinedEntities: a version 1 subgraph whose
// upstream schema is its _service SDL, extending a Product it does not
// define, fails to plan an entity fetch; with the extension made a
// definition, as composition gives it, it plans.
func TestFederationV1NeedsDefinedEntities(t *testing.T) {
	zero := func() factory { return &graphql_datasource.Factory[graphql_datasource.Configuration]{} }
	products := leg{url: "http://products.invalid/graphql", factory: zero()}
	reviews := leg{url: "http://reviews.invalid/graphql", wsURL: "ws://reviews.invalid/graphql", factory: zero()}
	def, op := documents(t, topProductsQuery)
	_, err := planDocument(planConfigWith(t, products, reviews, reviewsV1SDL, reviewsV1SDL, true), &def, &op, "Top")
	if err == nil || !strings.Contains(err.Error(), `Unknown type "Product"`) {
		t.Errorf("planning against the _service SDL = %v, want Unknown type \"Product\"", err)
	}
	planOperation(t, planConfig(t, products, reviews, true), topProductsQuery, "Top")
}

// legs returns the two subgraphs' legs, each with its own recording
// http.Client for fetches and subscription upgrades, and a resolver.
func legs(t *testing.T, readLimit int64) (products, reviews leg, prec, rrec *recorder, ws *wsSubgraph, r *resolve.Resolver) {
	t.Helper()
	ps, rs, ws := subgraphServers(t)
	prec, rrec = &recorder{}, &recorder{}
	mk := func(rec *recorder) factory {
		opts := []graphql_datasource.SubscriptionClientOption{graphql_datasource.WithUpgradeClient(rec.client())}
		if readLimit > 0 {
			opts = append(opts, graphql_datasource.WithReadLimit(readLimit))
		}
		f, err := graphql_datasource.NewFactory(t.Context(), rec.client(), graphql_datasource.NewGraphQLSubscriptionClient(t.Context(), opts...))
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	products = leg{url: ps.URL, factory: mk(prec)}
	reviews = leg{url: rs.URL + "/graphql", wsURL: "ws" + strings.TrimPrefix(rs.URL, "http") + "/graphql", factory: mk(rrec)}
	return products, reviews, prec, rrec, ws, resolve.New(t.Context(), resolve.ResolverOptions{MaxConcurrency: 32})
}

// TestFetchesUseTheLegClient: resolving a federated query sends each
// subgraph's fetch through that subgraph's http.Client, the reviews of
// both products in one batched _entities fetch, for version 1 and
// version 2 subgraphs.
func TestFetchesUseTheLegClient(t *testing.T) {
	for _, v1 := range []bool{false, true} {
		products, reviews, prec, rrec, _, r := legs(t, 0)
		p := planOperation(t, planConfig(t, products, reviews, v1), topProductsQuery, "Top")
		got, err := resolveQuery(t.Context(), r, p)
		if err != nil {
			t.Fatal(err)
		}
		want := `{"data":{"topProducts":[{"name":"Table","reviews":[{"body":"review of 1"}]},{"name":"Chair","reviews":[{"body":"review of 2"}]}]}}`
		if got != want {
			t.Errorf("v1 %v: the response = %s, want %s", v1, got, want)
		}
		pr, rr := prec.take(), rrec.take()
		if len(pr) != 1 || !strings.Contains(pr[0].body, "topProducts") {
			t.Errorf("v1 %v: the products leg saw %+v, want one fetch", v1, pr)
		}
		if len(rr) != 1 || !strings.Contains(rr[0].body, "_entities") || !strings.Contains(rr[0].body, `"upc":"1"`) || !strings.Contains(rr[0].body, `"upc":"2"`) {
			t.Errorf("v1 %v: the reviews leg saw %+v, want one batched _entities fetch", v1, rr)
		}
	}
}

// startSubscription resolves the review subscription of connection conn.
func startSubscription(t *testing.T, r *resolve.Resolver, p planned, conn resolve.ConnectionID, headers resolve.SubgraphHeadersBuilder) *subWriter {
	t.Helper()
	sub, ok := p.plan.(*plan.SubscriptionResponsePlan)
	if !ok {
		t.Fatalf("plan %T", p.plan)
	}
	rctx := resolve.NewContext(t.Context())
	rctx.SubgraphHeadersBuilder = headers
	w := newSubWriter()
	if err := r.AsyncResolveGraphQLSubscription(rctx, sub.Response, w, resolve.SubscriptionIdentifier{ConnectionID: conn, SubscriptionID: 1}, nil); err != nil {
		t.Fatal(err)
	}
	return w
}

// opHeaders is a per-operation SubgraphHeadersBuilder: the operation's own
// header and hash.
type opHeaders struct {
	op   string
	hash uint64
}

func (h opHeaders) HeadersForSubgraph(string) (http.Header, uint64) {
	return http.Header{"X-Ruralz-Operation": {h.op}}, h.hash
}

func (h opHeaders) HashAll() uint64 { return h.hash }

// event is what the review subscription's writer receives for one
// published review.
const event = `{"data":{"reviewAdded":{"body":"new","author":"bob"}}}`

// TestSubscriptionsAndTheLegClient: the subscription upgrade goes through
// the reviews leg's http.Client with the operation's subgraph headers;
// identical subscriptions of two connections share one subgraph
// subscription by default, and get one each when each operation's
// subgraph headers carry its own hash, then on sockets of their own.
func TestSubscriptionsAndTheLegClient(t *testing.T) {
	t.Run("shared by default", func(t *testing.T) {
		products, reviews, _, rrec, ws, r := legs(t, 0)
		p := planOperation(t, planConfig(t, products, reviews, false), reviewSub, "Added")
		a := startSubscription(t, r, p, 1, nil)
		<-ws.subscribed
		b := startSubscription(t, r, p, 2, nil)
		if err := ws.publish(t.Context(), `{"reviewAdded":{"body":"new","author":"bob"}}`); err != nil {
			t.Fatal(err)
		}
		for _, w := range []*subWriter{a, b} {
			if got := <-w.events; got != event {
				t.Errorf("event = %s, want %s", got, event)
			}
		}
		if n, s := ws.subscribes.Load(), ws.sockets.Load(); n != 1 || s != 1 {
			t.Errorf("two identical subscriptions made %d subgraph subscriptions on %d sockets, want 1 on 1", n, s)
		}
		upgrades := 0
		for _, rq := range rrec.take() {
			if rq.upgrade {
				upgrades++
			}
		}
		if upgrades != 1 {
			t.Errorf("the reviews leg saw %d upgrades, want 1", upgrades)
		}
	})
	t.Run("one per operation", func(t *testing.T) {
		products, reviews, _, rrec, ws, r := legs(t, 0)
		p := planOperation(t, planConfig(t, products, reviews, false), reviewSub, "Added")
		a := startSubscription(t, r, p, 1, opHeaders{op: "op-1", hash: 1})
		b := startSubscription(t, r, p, 2, opHeaders{op: "op-2", hash: 2})
		seen := map[string]bool{}
		for range 2 {
			s := <-ws.subscribed
			seen[s.header.Get("X-Ruralz-Operation")] = true
		}
		if !seen["op-1"] || !seen["op-2"] {
			t.Errorf("the subscribes carried operations %v, want op-1 and op-2", seen)
		}
		if err := ws.publish(t.Context(), `{"reviewAdded":{"body":"new","author":"bob"}}`); err != nil {
			t.Fatal(err)
		}
		for _, w := range []*subWriter{a, b} {
			if got := <-w.events; got != event {
				t.Errorf("event = %s, want %s", got, event)
			}
		}
		if n, s := ws.subscribes.Load(), ws.sockets.Load(); n != 2 || s != 2 {
			t.Errorf("two operations made %d subgraph subscriptions on %d sockets, want 2 on 2", n, s)
		}
		var ops []string
		for _, rq := range rrec.take() {
			if rq.upgrade {
				ops = append(ops, rq.header.Get("X-Ruralz-Operation"))
			}
		}
		if len(ops) != 2 {
			t.Errorf("the reviews leg saw upgrades for %v, want one per operation", ops)
		}
	})
}

// TestSubscriptionReadLimit: an event larger than the subscription
// client's read limit never resolves: the client gets one GraphQL error,
// "upstream service error" with the extension code WithDefaultErrorExtensionCode
// sets, empty here.
func TestSubscriptionReadLimit(t *testing.T) {
	const limit = 64 << 10
	products, reviews, _, _, ws, r := legs(t, limit)
	p := planOperation(t, planConfig(t, products, reviews, false), reviewSub, "Added")
	w := startSubscription(t, r, p, 1, nil)
	<-ws.subscribed
	big := `{"reviewAdded":{"body":"` + strings.Repeat("x", 2*limit) + `","author":"bob"}}`
	if err := ws.publish(context.Background(), big); err != nil {
		t.Fatal(err)
	}
	want := `error: {"errors":[{"message":"upstream service error","extensions":{"code":""}}]}`
	if got := <-w.events; got != want {
		t.Errorf("an event past the read limit reached the client as %.200s, want %s", got, want)
	}
}

// BenchmarkPlan parses, normalizes, validates and plans the federated
// query, the cost of an operation no plan cache holds; the API schema is
// parsed once, as once per Revision.
func BenchmarkPlan(b *testing.B) {
	zero := func() factory { return &graphql_datasource.Factory[graphql_datasource.Configuration]{} }
	cfg := planConfig(b, leg{url: "http://products.invalid/graphql", factory: zero()},
		leg{url: "http://reviews.invalid/graphql", wsURL: "ws://reviews.invalid/graphql", factory: zero()}, false)
	def, _ := documents(b, topProductsQuery)
	b.ReportAllocs()
	for b.Loop() {
		op, report := astparser.ParseGraphqlDocumentString(topProductsQuery)
		if report.HasErrors() {
			b.Fatal(report.Error())
		}
		if _, err := planDocument(cfg, &def, &op, "Top"); err != nil {
			b.Fatal(err)
		}
	}
}
