// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package router

import (
	"net/http"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// What a Route may compare of an operation.
var (
	theType = graphql.Needs{Type: true}
	theName = graphql.Needs{Name: true}
	both    = graphql.Needs{Type: true, Name: true}
	nothing = graphql.Needs{}
)

// byOperation returns criteria for operations of a type and a name, either of
// them empty for any.
func byOperation(typ v1alpha1.GraphQLOperationType, name string) *v1alpha1.GraphQLMatch {
	return &v1alpha1.GraphQLMatch{OperationType: typ, OperationName: name}
}

// op returns the operation of a request.
func op(typ syntax.OperationType, name string) *graphql.Selector {
	return &graphql.Selector{Type: typ, Name: name}
}

// reveal tells o what a request that carries op, nil for none, was found to say
// of needs, and nothing of the other members.
func reveal(o *snapshot.Operation, op *graphql.Selector, needs graphql.Needs) {
	o.Read = true
	if op == nil {
		o.None = true
		return
	}
	if needs.Type {
		o.Known.Type, o.Type = true, op.Type
	}
	if needs.Name {
		o.Known.Name, o.Name = true, op.Name
	}
}

// choose matches a request that carries op as the handler does, reading it for
// what the Router asks, and returns the answer with what it asked in turn.
func choose(tb testing.TB, r *Router, q *snapshot.MatchRequest, op *graphql.Selector) (res snapshot.MatchResult, asked []graphql.Needs) {
	tb.Helper()
	params := make([]expr.Param, 0, r.MaxParams())
	for res = r.Match(q, params); res.Undecided; res = r.Match(q, params) {
		if res.Route != -1 || res.Err != nil || len(res.Params) != 0 || len(q.Vars.Request.PathParams) != 0 {
			tb.Fatalf("undecided with Route %d, error %v, captures %v and %v; want none", res.Route, res.Err, res.Params, q.Vars.Request.PathParams)
		}
		if asked = append(asked, res.Needs); len(asked) > 3 {
			tb.Fatalf("the Router asked %v and is still undecided", asked)
		}
		reveal(&q.Operation, op, res.Needs)
	}
	return res, asked
}

// TestGraphQLCriteria checks which Route the operation of a request chooses
// among Routes that differ in match.graphql alone, and what the request is read
// for: "Route selection by operation" of
// docs/architecture/07-multi-protocol.md.
func TestGraphQLCriteria(t *testing.T) {
	f := newFixture(t, nil,
		spec{"a-order", v1alpha1.RouteMatch{Path: exactPath("/graphql"), GraphQL: byOperation("query", "GetOrder")}},
		spec{"b-change", v1alpha1.RouteMatch{Path: exactPath("/graphql"), GraphQL: byOperation("mutation", "")}},
		spec{"c-events", v1alpha1.RouteMatch{Path: exactPath("/graphql"), GraphQL: byOperation("subscription", "")}},
		spec{"a-rest", v1alpha1.RouteMatch{Path: exactPath("/graphql")}},

		spec{"a-named", v1alpha1.RouteMatch{Path: exactPath("/named"), GraphQL: byOperation("", "GetOrder")}},
		spec{"b-typed", v1alpha1.RouteMatch{Path: exactPath("/named"), GraphQL: byOperation("query", "")}},

		spec{"a-typed", v1alpha1.RouteMatch{Path: exactPath("/typed"), GraphQL: byOperation("query", "")}},
		spec{"b-named", v1alpha1.RouteMatch{Path: exactPath("/typed"), GraphQL: byOperation("", "GetOrder")}},
		spec{"rest", v1alpha1.RouteMatch{Path: exactPath("/typed")}},

		spec{"any", v1alpha1.RouteMatch{Path: exactPath("/any"), GraphQL: &v1alpha1.GraphQLMatch{}}},
		spec{"other", v1alpha1.RouteMatch{Path: exactPath("/any")}},
	)
	cases := []struct {
		name, path string
		op         *graphql.Selector
		want       string
		asked      []graphql.Needs
	}{
		{"named query", "/graphql", op(syntax.Query, "GetOrder"), "a-order", []graphql.Needs{both}},
		{"mutation of the same name", "/graphql", op(syntax.Mutation, "GetOrder"), "b-change", []graphql.Needs{both}},
		{"anonymous mutation", "/graphql", op(syntax.Mutation, ""), "b-change", []graphql.Needs{both}},
		{"subscription", "/graphql", op(syntax.Subscription, "Orders"), "c-events", []graphql.Needs{both}},
		{"query of another name", "/graphql", op(syntax.Query, "getOrder"), "a-rest", []graphql.Needs{both}},
		{"anonymous query", "/graphql", op(syntax.Query, ""), "a-rest", []graphql.Needs{both}},
		{"no operation", "/graphql", nil, "a-rest", []graphql.Needs{both}},

		{"name alone decides", "/named", op(syntax.Query, "GetOrder"), "a-named", []graphql.Needs{theName}},
		{"type is read when the name differs", "/named", op(syntax.Query, "Other"), "b-typed", []graphql.Needs{theName, theType}},
		{"anonymous operation by its type", "/named", op(syntax.Query, ""), "b-typed", []graphql.Needs{theName, theType}},
		{"neither name nor type", "/named", op(syntax.Mutation, "Other"), "", []graphql.Needs{theName, theType}},
		{"no operation and no other Route", "/named", nil, "", []graphql.Needs{theName}},

		{"type alone decides", "/typed", op(syntax.Query, "GetOrder"), "a-typed", []graphql.Needs{theType}},
		{"name is read when the type differs", "/typed", op(syntax.Mutation, "GetOrder"), "b-named", []graphql.Needs{theType, theName}},
		{"neither type nor name", "/typed", op(syntax.Mutation, ""), "rest", []graphql.Needs{theType, theName}},

		{"any operation", "/any", op(syntax.Mutation, ""), "any", []graphql.Needs{nothing}},
		{"any but no operation", "/any", nil, "other", []graphql.Needs{nothing}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, asked := choose(t, f.r, matchRequest(http.MethodPost, "shop.example", tc.path, nil), tc.op)
			got := ""
			if res.Route >= 0 {
				got = f.names[res.Route]
			}
			if got != tc.want || res.Err != nil || !slices.Equal(asked, tc.asked) {
				t.Errorf("Route %q (%v) after asking %v, want %q after %v", got, res.Err, asked, tc.want, tc.asked)
			}
		})
	}
}

// TestGraphQLCriteriaComeLast checks that no request is read for a Route that
// its header section keeps from it, or behind one that takes it without a look
// at its operation.
func TestGraphQLCriteriaComeLast(t *testing.T) {
	orders := byOperation("query", "")
	f := newFixture(t, nil,
		spec{"methods", v1alpha1.RouteMatch{Path: exactPath("/methods"), Methods: []string{http.MethodPost}, GraphQL: orders}},
		spec{"headers", v1alpha1.RouteMatch{Path: exactPath("/headers"), Headers: []v1alpha1.HeaderMatch{{Name: "X-Tier", Exact: "gold"}}, GraphQL: orders}},
		spec{"when", v1alpha1.RouteMatch{Path: exactPath("/when"), When: `request.headers["x-tier"] == "gold"`, GraphQL: orders}},
		spec{"when-any", v1alpha1.RouteMatch{Path: exactPath("/when")}},
		spec{"more", v1alpha1.RouteMatch{Path: exactPath("/more"), Methods: []string{http.MethodGet}, Headers: []v1alpha1.HeaderMatch{{Name: "X-Tier", Exact: "gold"}}}},
		spec{"more-graphql", v1alpha1.RouteMatch{Path: exactPath("/more"), GraphQL: orders}},
		spec{"behind", v1alpha1.RouteMatch{Path: prefixPath("/"), GraphQL: orders}},
		spec{"captures", v1alpha1.RouteMatch{Path: templatePath("/shops/{shop}/graphql"), GraphQL: orders}},
	)
	gold := http.Header{"X-Tier": {"gold"}}
	cases := []struct {
		name, method, path string
		header             http.Header
		want               string
		asked              int
	}{
		{"methods that differ", http.MethodGet, "/methods", nil, "behind", 1},
		{"methods that match", http.MethodPost, "/methods", nil, "methods", 1},
		{"headers that match", http.MethodGet, "/headers", gold, "headers", 1},
		{"when is false", http.MethodGet, "/when", http.Header{"X-Tier": {"blue"}}, "when-any", 0},
		{"when is true", http.MethodGet, "/when", gold, "when", 1},
		{"when fails", http.MethodGet, "/when", nil, codeWhen, 0},
		{"a Route before it", http.MethodGet, "/more", gold, "more", 0},
		{"a Route before it that does not match", http.MethodGet, "/more", nil, "more-graphql", 1},
		{"a path of another Route", http.MethodGet, "/when/x", nil, "behind", 1},
		{"captures of the winner", http.MethodGet, "/shops/acme/graphql", nil, "captures", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := matchRequest(tc.method, "shop.example", tc.path, tc.header)
			res, asked := choose(t, f.r, q, op(syntax.Query, "Orders"))
			got := errCode(res.Err)
			if res.Route >= 0 {
				got = f.names[res.Route]
			}
			if got != tc.want || len(asked) != tc.asked {
				t.Errorf("Route %q after asking %v, want %q after %d times", got, asked, tc.want, tc.asked)
			}
			if !slices.Equal(res.Params, q.Vars.Request.PathParams) {
				t.Errorf("request.pathParams = %v after Match, want the result's %v", q.Vars.Request.PathParams, res.Params)
			}
		})
	}
	res, _ := choose(t, f.r, matchRequest(http.MethodPost, "shop.example", "/shops/acme/graphql", nil), op(syntax.Query, ""))
	if want := []expr.Param{p("shop", "acme")}; !slices.Equal(res.Params, want) {
		t.Errorf("captures of a Route chosen by its operation = %v, want %v", res.Params, want)
	}
}

// TestGraphQLBeforePlainRoute checks precedence rank 5: of two Routes that
// differ in match.graphql alone the one with it comes first, whatever their
// names are.
func TestGraphQLBeforePlainRoute(t *testing.T) {
	for _, names := range [][2]string{{"a", "z"}, {"z", "a"}} {
		f := newFixture(t, nil,
			spec{names[0], v1alpha1.RouteMatch{Path: prefixPath("/graphql"), GraphQL: byOperation("mutation", "")}},
			spec{names[1], v1alpha1.RouteMatch{Path: prefixPath("/graphql")}},
		)
		for _, tc := range []struct {
			op   *graphql.Selector
			want string
		}{
			{op(syntax.Mutation, "Buy"), names[0]},
			{op(syntax.Query, "Buy"), names[1]},
			{nil, names[1]},
		} {
			res, _ := choose(t, f.r, matchRequest(http.MethodPost, "shop.example", "/graphql", nil), tc.op)
			if res.Route < 0 || f.names[res.Route] != tc.want {
				t.Errorf("names %v, operation %v: Route %d, want %q", names, tc.op, res.Route, tc.want)
			}
		}
	}
}
