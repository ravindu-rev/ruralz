// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/supergraph"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// federation is a supergraph as stage H gets it, without the engine that plans
// operations.
type federation struct{ graph *supergraph.Supergraph }

// Mapping is Supergraph.Check, as that of planner.Graph is.
func (f federation) Mapping(mapped []string) []graphql.Finding { return f.graph.Check(mapped) }

// Check plans nothing: no rule of stage H asks for it.
func (f federation) Check(context.Context, *graphql.Operation, graphql.Limits, int64) error {
	return errors.New("stage H plans no operation")
}

// Types are those of the supergraph, as planner.Graph has them.
func (f federation) Types() graphql.Types { return f.graph }

// shopGraph returns the supergraph of the subgraphs products and reviews.
func shopGraph(t testing.TB) federation {
	t.Helper()
	sdl, err := os.ReadFile(filepath.Join("..", "..", "graphql", "supergraph", "testdata", "v2-two.graphql"))
	if err != nil {
		t.Fatal(err)
	}
	s, fs := supergraph.Read(string(sdl))
	if fs != nil {
		t.Fatalf("Read: %v", fs)
	}
	return federation{graph: s}
}

// The pins of the Bundles below: a file and an image, whose content the tests
// have, and a file whose content they have not.
const (
	pinnedFile    = `{file: graphql/shop.graphql, digest: "sha256:e04bceaf835317ff75eca9ee121e1e4b6e78e6a65606ce53cc824b97f613f058"}`
	pinnedImage   = `{image: "registry.shop.example/graphs/shop:3@sha256:e04bceaf835317ff75eca9ee121e1e4b6e78e6a65606ce53cc824b97f613f058"}`
	pinnedMissing = `{file: graphql/other.graphql, digest: "sha256:1111111111111111111111111111111111111111111111111111111111111111"}`
)

// graphRoute returns a Route document with these lines in its graphql object,
// each a member of it.
func graphRoute(name string, lines ...string) string {
	return "---\napiVersion: ruralz/v1alpha1\nkind: Route\nmetadata: {name: " + name + "}\nspec:\n  match: {path: {exact: /" + name + "}}\n  graphql:\n    " +
		strings.Join(lines, "\n    ") + "\n"
}

// graphUpstreams are the Upstreams of the subgraphs.
const graphUpstreams = `apiVersion: ruralz/v1alpha1
kind: Upstream
metadata: {name: products}
spec: {protocol: graphql, endpoints: [{address: "products.shop.svc:8080"}]}
---
apiVersion: ruralz/v1alpha1
kind: Upstream
metadata: {name: reviews}
spec: {protocol: graphql, endpoints: [{address: "reviews.shop.svc:8080"}]}
`

// TestSubgraphsOfASupergraph covers RZ-CFG-062 with the content of the
// supergraph at hand: each of its subgraphs has an entry in graphql.subgraphs
// and each entry names one, with the finding at the entry or, for a subgraph
// without one, at the list. Before the content is at hand the list has to hold
// an entry, and nothing is said of the names.
func TestSubgraphsOfASupergraph(t *testing.T) {
	const (
		products = `  - {name: products, upstream: products}`
		reviews  = `  - {name: reviews, upstream: reviews}`
		stock    = `  - {name: stock, upstream: products}`
	)
	tests := []struct {
		name  string
		lines []string
		want  []string
	}{
		{"both", []string{"supergraph: " + pinnedFile, "subgraphs:", products, reviews}, nil},
		{"both-of-an-image", []string{"supergraph: " + pinnedImage, "subgraphs:", products, reviews}, nil},
		{"one-of-an-image", []string{"supergraph: " + pinnedImage, "subgraphs:", reviews}, []string{
			`extra.yaml:19:7 error RZ-CFG-062 Route/one-of-an-image spec.graphql.subgraphs: the subgraph "products" of the supergraph has no entry in graphql.subgraphs (map it to the graphql Upstream that serves it)`,
		}},
		{"one-too-many", []string{"supergraph: " + pinnedFile, "subgraphs:", products, reviews, stock}, []string{
			`extra.yaml:21:9 error RZ-CFG-062 Route/one-too-many spec.graphql.subgraphs[name=stock]: the supergraph has no subgraph "stock" (it has "products", "reviews")`,
		}},
		{"another-name", []string{"supergraph: " + pinnedFile, "subgraphs:", products, stock}, []string{
			`extra.yaml:19:7 error RZ-CFG-062 Route/another-name spec.graphql.subgraphs: the subgraph "reviews" of the supergraph has no entry in graphql.subgraphs (map it to the graphql Upstream that serves it)`,
			`extra.yaml:20:9 error RZ-CFG-062 Route/another-name spec.graphql.subgraphs[name=stock]: the supergraph has no subgraph "stock" (it has "products", "reviews")`,
		}},
		{"none", []string{"supergraph: " + pinnedFile}, []string{
			`extra.yaml:17:5 error RZ-CFG-062 Route/none spec.graphql.subgraphs: the subgraph "products" of the supergraph has no entry in graphql.subgraphs (map it to the graphql Upstream that serves it)`,
			`extra.yaml:17:5 error RZ-CFG-062 Route/none spec.graphql.subgraphs: the subgraph "reviews" of the supergraph has no entry in graphql.subgraphs (map it to the graphql Upstream that serves it)`,
		}},
		{"another-name-and-protocol", []string{"supergraph: " + pinnedFile, "subgraphs:", products, reviews, `  - {name: stock, upstream: orders}`}, []string{
			`extra.yaml:21:9 error RZ-CFG-062 Route/another-name-and-protocol spec.graphql.subgraphs[name=stock]: the supergraph has no subgraph "stock" (it has "products", "reviews")`,
			`extra.yaml:21:33 error RZ-CFG-062 Route/another-name-and-protocol spec.graphql.subgraphs[name=stock].upstream: subgraph "stock" is mapped to Upstream "orders" of protocol http, and only a graphql Upstream serves a subgraph (declared in upstreams.yaml:1:1)`,
		}},
		{"content-not-at-hand", []string{"supergraph: " + pinnedMissing, "subgraphs:", stock}, nil},
		{"none-and-content-not-at-hand", []string{"supergraph: " + pinnedMissing}, []string{
			`extra.yaml:17:5 error RZ-CFG-062 Route/none-and-content-not-at-hand spec.graphql.subgraphs: graphql.supergraph has no subgraphs entry that maps a subgraph to its Upstream`,
		}},
	}
	v := newValidator(t, nil)
	graph := shopGraph(t)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			files := readDirs(t, baseDir)
			files["extra.yaml"] = graphUpstreams + graphRoute(tc.name, tc.lines...)
			b, table := loadFiles(t, files)
			values := map[hub.PinnedKey]any{}
			for _, p := range b.Pins() {
				if name := hub.PinnedName(p.Content); !strings.Contains(name, "1111") {
					values[hub.PinnedKey{Field: p.Field, Name: name}] = graph
				}
			}
			_, ds := stageH(t, v, b.WithPinned(values), table, 2)
			want := strings.Join(tc.want, "\n")
			if want != "" {
				want += "\n"
			}
			if got := diagText(t, ds); got != want {
				t.Errorf("stage H:\n%s\nwant\n%s", got, want)
			}
		})
	}
}

// TestSupergraph covers what stages H and K read a Route's supergraph with:
// nothing without one, before its content is at hand and for a hook that gives
// another value.
func TestSupergraph(t *testing.T) {
	files := readDirs(t, baseDir)
	files["extra.yaml"] = graphUpstreams + graphRoute("shop", "supergraph: "+pinnedFile, "subgraphs: [{name: products, upstream: products}, {name: reviews, upstream: reviews}]")
	b, _ := loadFiles(t, files)
	rt, ok := b.Route("shop")
	if !ok {
		t.Fatal("the Bundle has no Route shop")
	}
	key := hub.PinnedKey{Field: hub.PinnedSupergraph, Name: hub.PinnedName(rt.Spec.GraphQL.Supergraph)}
	graph := shopGraph(t)
	with := func(value any) *hub.Bundle { return b.WithPinned(map[hub.PinnedKey]any{key: value}) }
	for _, tc := range []struct {
		name string
		b    *hub.Bundle
		g    *v1alpha1.RouteGraphQL
		want graphql.Federation
	}{
		{"no graphql object", with(graph), nil, nil},
		{"no supergraph", with(graph), &v1alpha1.RouteGraphQL{}, nil},
		{"content not at hand", b, rt.Spec.GraphQL, nil},
		{"content at hand", with(graph), rt.Spec.GraphQL, graph},
		{"a value of another type", with("a supergraph"), rt.Spec.GraphQL, nil},
	} {
		if got := Supergraph(tc.b, tc.g); got != tc.want {
			t.Errorf("%s: Supergraph = %v, want %v", tc.name, got, tc.want)
		}
	}
}
