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

// jsonCall stands for the operation of a gRPC, gRPC-Web or Connect call in JSON, which
// carries none.
var jsonCall = &graphql.Selector{Name: "a call in JSON"}

// byOperation returns criteria for operations of a type and a name, either of
// them empty for any.
func byOperation(typ v1alpha1.GraphQLOperationType, name string) *v1alpha1.GraphQLMatch {
	return &v1alpha1.GraphQLMatch{OperationType: typ, OperationName: name}
}

// op returns the operation of a request.
func op(typ syntax.OperationType, name string) *graphql.Selector {
	return &graphql.Selector{Type: typ, Name: name}
}

// reveal tells o what a request that carries op, nil or jsonCall for none, was found to
// say of needs, and nothing of the other members.
func reveal(o *snapshot.Operation, op *graphql.Selector, needs graphql.Needs) {
	o.Read = true
	if op == nil || op == jsonCall {
		o.None, o.Call = true, op == jsonCall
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

		spec{"b-typed-post", v1alpha1.RouteMatch{Path: exactPath("/typed"), Methods: []string{http.MethodPost}, GraphQL: byOperation("query", "")}},
		spec{"b-named", v1alpha1.RouteMatch{Path: exactPath("/typed"), GraphQL: byOperation("", "GetOrder")}},
		spec{"rest", v1alpha1.RouteMatch{Path: exactPath("/typed")}},

		spec{"a-changes", v1alpha1.RouteMatch{Path: exactPath("/first"), GraphQL: byOperation("mutation", "")}},
		spec{"b-all", v1alpha1.RouteMatch{Path: exactPath("/first"), GraphQL: &v1alpha1.GraphQLMatch{}}},
		spec{"z-buy", v1alpha1.RouteMatch{Path: exactPath("/first"), GraphQL: byOperation("mutation", "Buy")}},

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

		{"type alone decides", "/typed", op(syntax.Query, "GetOrder"), "b-typed-post", []graphql.Needs{theType}},
		{"name is read when the type differs", "/typed", op(syntax.Mutation, "GetOrder"), "b-named", []graphql.Needs{theType, theName}},
		{"neither type nor name", "/typed", op(syntax.Mutation, ""), "rest", []graphql.Needs{theType, theName}},

		{"the Route that names the operation first", "/first", op(syntax.Mutation, "Buy"), "z-buy", []graphql.Needs{both}},
		{"its type behind that", "/first", op(syntax.Mutation, "Sell"), "a-changes", []graphql.Needs{both}},
		{"any operation behind both", "/first", op(syntax.Query, "Buy"), "b-all", []graphql.Needs{both}},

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

// TestCallInJSON checks which Route gets a gRPC, gRPC-Web or Connect call in JSON that
// meets one with match.graphql: the next one that matches it, whatever its path or host
// is, if that has match.grpc, and none if it does not, whatever stands behind it. Any
// other request without an operation gets the next Route that matches, and so does a call
// that has not come to a Route with match.graphql.
func TestCallInJSON(t *testing.T) {
	const get = "/shop.v1.Cart/Get"
	operations := spec{"operations", v1alpha1.RouteMatch{Path: exactPath(get), GraphQL: &v1alpha1.GraphQLMatch{}}}
	cart := spec{"cart", v1alpha1.RouteMatch{GRPC: &v1alpha1.GRPCMatch{Service: "shop.v1.Cart"}}}
	plain := spec{"plain", v1alpha1.RouteMatch{Path: prefixPath("/")}}
	for _, tc := range []struct {
		name  string
		specs []spec
		// call and other are what a call in JSON gets, and another request.
		call, other string
	}{
		{"a Route for calls", []spec{operations, cart}, "cart", "cart"},
		{"a Route for calls before a plain one", []spec{
			operations, {"cart", v1alpha1.RouteMatch{Path: prefixPath("/shop.v1.Cart/"), GRPC: cart.m.GRPC}}, plain,
		}, "cart", "cart"},
		{"a plain Route before that", []spec{operations, plain, cart}, "", "plain"},
		{"a plain Route alone", []spec{operations, plain}, "", "plain"},
		{"a plain Route of another method", []spec{
			operations, {"pages", v1alpha1.RouteMatch{Path: prefixPath("/"), Methods: []string{http.MethodGet}}}, cart,
		}, "cart", "cart"},
		{"a plain Route of another header", []spec{
			operations, {"gold", v1alpha1.RouteMatch{Path: prefixPath("/"), Headers: []v1alpha1.HeaderMatch{{Name: "X-Tier", Exact: "gold"}}}}, cart,
		}, "cart", "cart"},
		{"a plain Route whose match.when is false", []spec{
			operations, {"pages", v1alpha1.RouteMatch{Path: prefixPath("/"), When: `request.method == "GET"`}}, cart,
		}, "cart", "cart"},
		{"more operations before that", []spec{
			operations, {"more", v1alpha1.RouteMatch{Path: prefixPath("/"), GraphQL: byOperation("query", "")}}, cart,
		}, "cart", "cart"},
		{"a Route for calls of another service", []spec{
			operations, plain, {"other", v1alpha1.RouteMatch{Path: prefixPath("/shop.v1.Cart"), GRPC: &v1alpha1.GRPCMatch{Service: "shop.v1.Other"}}},
		}, "", "plain"},
		{"a plain Route of any host", []spec{
			{"operations", v1alpha1.RouteMatch{Hosts: []string{"shop.example"}, GraphQL: byOperation("query", "")}}, plain, cart,
		}, "", "plain"},
		{"a Route for operations and calls", []spec{
			{"both", v1alpha1.RouteMatch{Path: exactPath(get), GRPC: cart.m.GRPC, GraphQL: &v1alpha1.GraphQLMatch{}}}, plain,
		}, "", "plain"},
		{"a match.when that fails", []spec{
			operations, {"failing", v1alpha1.RouteMatch{Path: prefixPath("/shop.v1.Cart"), When: `request.headers["x-tier"] == "gold"`}}, cart,
		}, codeWhen, codeWhen},
		{"a match.when that fails on a Route for calls", []spec{
			operations, {"failing", v1alpha1.RouteMatch{Path: prefixPath("/shop.v1.Cart/"), GRPC: cart.m.GRPC, When: `request.headers["x-tier"] == "gold"`}}, plain,
		}, codeWhen, codeWhen},
		{"a plain Route in front", []spec{
			{"front", v1alpha1.RouteMatch{Path: exactPath(get)}}, {"operations", v1alpha1.RouteMatch{Path: prefixPath("/"), GraphQL: &v1alpha1.GraphQLMatch{}}}, cart,
		}, "front", "front"},
		{"match.graphql behind a match.when that is false", []spec{
			{"operations", v1alpha1.RouteMatch{Path: exactPath(get), When: `request.method == "GET"`, GraphQL: &v1alpha1.GraphQLMatch{}}}, plain, cart,
		}, "plain", "plain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, nil, tc.specs...)
			for op, want := range map[*graphql.Selector]string{jsonCall: tc.call, nil: tc.other} {
				res, asked := choose(t, f.r, matchRequest(http.MethodPost, "shop.example", get, nil), op)
				got := errCode(res.Err)
				if res.Route >= 0 {
					got = f.names[res.Route]
				}
				if got != want || len(asked) > 1 {
					t.Errorf("a call in JSON (%t) gets %q after asking %v, want %q after one time at most", op == jsonCall, got, asked, want)
				}
			}
		})
	}
}

// TestOperationMembersFirst checks precedence ranks 5 to 7 for every two values of
// match.graphql: of two Routes that differ in it alone, the one that names the operation
// comes first, and of two that both do or both do not the one with more members, whatever
// their names are. The other one gets the operations that the first does not match. Two
// Routes with equal values are refused, so names never decide between two that both match
// (docs/architecture/03-data-plane.md "Precedence").
func TestOperationMembersFirst(t *testing.T) {
	matches := func(m *v1alpha1.GraphQLMatch, op *graphql.Selector) bool {
		return m == nil || op != nil && (m.OperationType == "" || string(m.OperationType) == string(op.Type)) &&
			(m.OperationName == "" || m.OperationName == op.Name)
	}
	// The values in their order, the first highest.
	order := []struct {
		name  string
		value *v1alpha1.GraphQLMatch
	}{
		{"type and name", byOperation("query", "Orders")},
		{"name", byOperation("", "Orders")},
		{"type", byOperation("query", "")},
		{"any operation", byOperation("", "")},
		{"no match.graphql", nil},
	}
	for i, first := range order {
		for j, then := range order[i:] {
			for _, names := range [][2]string{{"a", "z"}, {"z", "a"}} {
				t.Run(first.name+" and "+then.name+", named "+names[0]+" and "+names[1], func(t *testing.T) {
					routes := compileSpecs(t, []spec{
						{names[1], v1alpha1.RouteMatch{Path: exactPath("/graphql"), GraphQL: then.value}},
						{names[0], v1alpha1.RouteMatch{Path: exactPath("/graphql"), GraphQL: first.value}},
					})
					r, err := Compile(nil, routes)
					if j == 0 {
						if code := errCode(err); code != codeDuplicate {
							t.Errorf("Compile of two equal Routes = %v, want %s", err, codeDuplicate)
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					for _, op := range []*graphql.Selector{
						op(syntax.Query, "Orders"), op(syntax.Mutation, "Orders"), op(syntax.Query, "Items"), op(syntax.Mutation, "Items"), op(syntax.Query, ""), nil,
					} {
						want := int32(-1)
						if matches(first.value, op) {
							want = 1
						} else if matches(then.value, op) {
							want = 0
						}
						if res, _ := choose(t, r, matchRequest(http.MethodPost, "shop.example", "/graphql", nil), op); res.Route != want || res.Err != nil {
							t.Errorf("operation %v gets Route %d (%v), want %d", op, res.Route, res.Err, want)
						}
					}
				})
			}
		}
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
