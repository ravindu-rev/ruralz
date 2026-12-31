// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package reach_test

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
	"github.com/ravindu-rev/ruralz/internal/grpc/reach"
	"github.com/ravindu-rev/ruralz/internal/routematch"
)

// bindings compiles a set with a method for each rule, such as `get: "/v1/*"`,
// and returns its bindings.
func bindings(tb testing.TB, rules ...string) []*httprule.Binding {
	tb.Helper()
	var text strings.Builder
	text.WriteString(`syntax = "proto3"; package p; import "google/api/annotations.proto";
		message M { string a = 1; string b = 2; string c = 3; string d = 4; } service S {`)
	for i, rule := range rules {
		fmt.Fprintf(&text, "rpc M%d (M) returns (M) { option (google.api.http) = { %s }; }\n", i, rule)
	}
	text.WriteString("}")
	list, err := httprule.CompileAll(tb.Context(), descriptortest.Parse(tb, descriptortest.Text(text.String())))
	if err != nil {
		tb.Fatal(err)
	}
	return list
}

// Criteria of a path.
func exact(s string) *routematch.PathCriteria    { return &routematch.PathCriteria{Exact: s} }
func prefix(s string) *routematch.PathCriteria   { return &routematch.PathCriteria{Prefix: s} }
func template(s string) *routematch.PathCriteria { return &routematch.PathCriteria{Template: s} }
func regex(s string) *routematch.PathCriteria    { return &routematch.PathCriteria{Regex: s} }

// TestPathsOfARule compares every form of a path criterion with templates of
// HTTP rules.
func TestPathsOfARule(t *testing.T) {
	for _, tc := range []struct {
		name string
		path *routematch.PathCriteria
		want map[string]reach.Level
	}{
		{"no path", nil, map[string]reach.Level{"/": reach.All, "/v1/{a}": reach.All, "/**:go": reach.All}},

		{"exact", exact("/v1/carts"), map[string]reach.Level{
			"/v1/carts": reach.All, "/v1/cart": reach.None, "/v1/carts/{a}": reach.None, "/v1": reach.None,
			"/v1/{a}": reach.Some, "/{a}/{b}": reach.Some, "/{a}/v1": reach.None, "/{a=**}": reach.Some, "/v1/carts/{a=**}": reach.Some,
			"/v1/carts:list": reach.None, "/v1/{a}:list": reach.None,
		}},
		{"exact with a trailing slash", exact("/v1/carts/"), map[string]reach.Level{
			"/v1/carts": reach.None, "/v1/carts/{a}": reach.None, "/v1/carts/{a=**}": reach.Some,
		}},
		{"exact with an empty segment", exact("/v1//x"), map[string]reach.Level{
			"/v1/{a}/x": reach.None, "/v1/{a=**}": reach.Some, "/v1/x": reach.None,
		}},
		{"exact in another spelling", exact("/v1/%63afé/."), map[string]reach.Level{
			"/v1/café": reach.None, "/v1/caf%C3%A9/{a=**}": reach.Some, "/v1/café/{a}": reach.None,
		}},
		{"exact with an escaped slash", exact("/v1/a%2fb"), map[string]reach.Level{
			"/v1/{a}": reach.Some, "/v1/a/b": reach.None, "/v1/a%2Fb": reach.All,
		}},
		{"exact with a verb", exact("/v1/carts:list"), map[string]reach.Level{
			"/v1/carts:list": reach.All, "/v1/{a}:list": reach.Some, "/v1/{a}": reach.Some, "/v1/carts": reach.None,
			"/v1/carts:lis": reach.None, "/v1/carts/{a=**}:list": reach.Some, "/v1/{a=**}:list": reach.Some,
		}},
		{"exact with a verb alone", exact("/v1/:list"), map[string]reach.Level{
			"/v1/{a}:list": reach.None, "/v1/{a=**}:list": reach.Some, "/v1/{a}": reach.Some,
		}},
		{"exact root", exact("/"), map[string]reach.Level{
			"/": reach.All, "/{a=**}": reach.Some, "/{a}": reach.None, "/v1": reach.None, "/{a=**}:go": reach.None,
		}},

		{"prefix", prefix("/v1"), map[string]reach.Level{
			"/v1": reach.All, "/v1/{a}": reach.All, "/v1/{a=**}": reach.All, "/v1/x/{a}:go": reach.All,
			"/v1beta/x": reach.None, "/v1:go": reach.None, "/": reach.None, "/{a}/x": reach.Some, "/{a=**}": reach.Some, "/v1/{a=**}:go": reach.Some,
		}},
		{"prefix with a trailing slash", prefix("/v1/"), map[string]reach.Level{
			"/v1": reach.None, "/v1/{a}": reach.All, "/v1/{a=**}": reach.Some, "/{a}": reach.None, "/{a}/{b}": reach.Some,
		}},
		{"prefix with a verb", prefix("/v1:go"), map[string]reach.Level{
			"/v1:go": reach.All, "/v1/{a=**}:go": reach.Some, "/v1/{a}:go": reach.None, "/{a}:go": reach.Some,
		}},
		{"prefix with an empty segment", prefix("/v1//"), map[string]reach.Level{
			"/v1/{a}/{b}": reach.None, "/v1/{a=**}": reach.Some,
		}},
		{"prefix of every path", prefix("/"), map[string]reach.Level{
			"/": reach.All, "/v1/{a}": reach.All, "/{a=**}:go": reach.All,
		}},
		{"prefix that is longer", prefix("/v1/carts/x/y"), map[string]reach.Level{
			"/v1/carts/{a}": reach.None, "/v1/carts/{a=**}": reach.Some, "/v1/{a}/{b}/{c}/{d}": reach.Some,
		}},

		{"template", template("/v1/carts/{cartId}"), map[string]reach.Level{
			"/v1/carts/{a}": reach.All, "/v1/{a=carts/*}": reach.All, "/v1/carts/{a}:close": reach.All, "/v1/carts/x": reach.All,
			"/v1/carts/{a}/items": reach.None, "/v1/carts": reach.None, "/v1/carts/{a=**}": reach.Some, "/v1/{a}/{b}": reach.Some,
			"/v1/carts/{a=**}:close": reach.Some, "/v1/orders/{a}": reach.None,
		}},
		{"template with a trailing slash", template("/v1/{cart}/"), map[string]reach.Level{
			"/v1/{a}": reach.None, "/v1/{a}/{b}": reach.None, "/v1/{a=**}": reach.Some,
		}},
		{"template of the root", template("/"), map[string]reach.Level{"/": reach.All, "/{a}": reach.None, "/{a=**}": reach.Some}},

		{"regex", regex("/v1/carts/[0-9]+"), map[string]reach.Level{
			"/v1/carts/12": reach.All, "/v1/carts/x1": reach.None, "/v1/carts/{a}": reach.Some, "/v1/orders/{a}": reach.None,
			"/v1/carts/{a}/items": reach.None, "/v1/{a=**}": reach.Some, "/{a=**}": reach.Some, "/v1/carts/{a}:close": reach.None, "/v1/carts": reach.None,
		}},
		{"regex with alternatives", regex("/v[12]/(carts|orders)/.*"), map[string]reach.Level{
			"/v1/carts/{a}": reach.Some, "/v2/orders/{a}/items": reach.Some, "/v3/carts/{a}": reach.None, "/v1/items/{a}": reach.None,
			"/v1/{a}": reach.None, "/v1/{a}/{b}": reach.Some, "/v1/{a}/x/{b}": reach.Some, "/v2/carts/x": reach.All,
		}},
		{"regex with a verb", regex("/v1/[^/]+:close"), map[string]reach.Level{
			"/v1/{a}:close": reach.Some, "/v1/{a}:open": reach.None, "/v1/{a}": reach.Some, "/v1/x:close": reach.All, "/v1/{a=**}:close": reach.Some,
		}},
		{"regex without case", regex("(?i)/V1/Carts"), map[string]reach.Level{"/v1/carts": reach.All, "/v1/cart": reach.None, "/v1/{a}": reach.Some}},
		{"regex of escapes", regex("/v1/caf%C3%A9"), map[string]reach.Level{"/v1/café": reach.All, "/v1/caf%c3%a9": reach.All, "/v1/{a}": reach.Some}},
		{"regex that no path fits", regex("/v1/é|/v1/ .|v1"), map[string]reach.Level{"/v1/é": reach.None, "/v1/{a}": reach.None, "/{a=**}": reach.None}},
		{"regex of the root", regex("/"), map[string]reach.Level{"/": reach.All, "/{a=**}": reach.Some, "/{a=**}:go": reach.None, "/{a}": reach.None}},
		{"regex with anchors", regex("^/v1/x$"), map[string]reach.Level{"/v1/x": reach.All, "/v1/{a}": reach.Some, "/v1/y": reach.None}},
		{"regex without **", regex("/v1"), map[string]reach.Level{"/v1/{a=**}": reach.Some, "/v1/{a=**}:go": reach.None, "/v1/{a}": reach.None}},
		// The assertion keeps every path away, which is only seen for one path.
		{"regex with an assertion", regex(`/v1/a\b[b-z]`), map[string]reach.Level{"/v1/ab": reach.None, "/v1/{a}": reach.Some, "/v1/ba": reach.None}},

		// What is not valid proves nothing.
		{"exact without a slash", exact("v1"), map[string]reach.Level{"/v1": reach.Some}},
		{"prefix with a control character", prefix("/v1%00"), map[string]reach.Level{"/v1": reach.Some}},
		{"template with a brace", template("/v1/x{a}"), map[string]reach.Level{"/v1": reach.Some}},
		{"regex with a parenthesis", regex("/v1("), map[string]reach.Level{"/v1": reach.Some}},
		{"two forms", &routematch.PathCriteria{Exact: "/v2", Prefix: "/v2"}, map[string]reach.Level{"/v1": reach.Some}},
		{"no form", &routematch.PathCriteria{}, map[string]reach.Level{"/v1": reach.Some}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := reach.New(&routematch.Criteria{Path: tc.path})
			for rule, want := range tc.want {
				if got := route.Binding(bindings(t, fmt.Sprintf("get: %q", rule))[0]); got != want {
					t.Errorf("the requests of %q = %v, want %v", rule, got, want)
				}
			}
		})
	}
}

// TestHTTPMethodsOfARule compares the methods criterion with those of rules.
func TestHTTPMethodsOfARule(t *testing.T) {
	list := bindings(t, `get: "/v1"`, `post: "/v1"`, `custom: { kind: "LIST" path: "/v1" }`, `custom: { kind: "*" path: "/v1" }`,
		`custom: { kind: "HEAD" path: "/v1" }`)
	for _, tc := range []struct {
		methods []string
		want    [5]reach.Level
	}{
		{nil, [5]reach.Level{reach.All, reach.All, reach.All, reach.All, reach.All}},
		{[]string{"GET"}, [5]reach.Level{reach.All, reach.None, reach.None, reach.Some, reach.None}},
		{[]string{"PUT", "POST"}, [5]reach.Level{reach.None, reach.All, reach.None, reach.Some, reach.None}},
		{[]string{"LIST"}, [5]reach.Level{reach.None, reach.None, reach.All, reach.Some, reach.None}},
		// The Router compares methods exactly.
		{[]string{"get"}, [5]reach.Level{reach.None, reach.None, reach.None, reach.Some, reach.None}},
		// The rule of a GET answers a HEAD.
		{[]string{"HEAD"}, [5]reach.Level{reach.Some, reach.None, reach.None, reach.Some, reach.All}},
		{[]string{"HEAD", "GET"}, [5]reach.Level{reach.All, reach.None, reach.None, reach.Some, reach.All}},
	} {
		route := reach.New(&routematch.Criteria{Methods: tc.methods})
		for i, b := range list {
			if got := route.Binding(b); got != tc.want[i] {
				t.Errorf("methods %v and the rule of %s = %v, want %v", tc.methods, b.HTTPMethod(), got, tc.want[i])
			}
		}
	}
}

// TestCriteriaTogether has a request fit every criterion, and none of those that
// say nothing about a method.
func TestCriteriaTogether(t *testing.T) {
	b := bindings(t, `get: "/p.S/{a}"`)[0]
	service, method := &routematch.GRPCCriteria{Service: "p.S"}, &routematch.GRPCCriteria{Service: "p.S", Method: "M"}
	for _, tc := range []struct {
		name string
		c    routematch.Criteria
		want reach.Level
	}{
		{"service", routematch.Criteria{GRPC: service}, reach.All},
		{"method", routematch.Criteria{GRPC: method}, reach.Some},
		{"other service", routematch.Criteria{GRPC: &routematch.GRPCCriteria{Service: "p.T"}}, reach.None},
		{"no service", routematch.Criteria{GRPC: &routematch.GRPCCriteria{Method: "M"}}, reach.Some},
		{"path and service", routematch.Criteria{Path: prefix("/p.S"), GRPC: service}, reach.All},
		{"path and method", routematch.Criteria{Path: template("/p.S/{m}"), GRPC: method}, reach.Some},
		{"path and other service", routematch.Criteria{Path: prefix("/"), GRPC: &routematch.GRPCCriteria{Service: "p"}}, reach.None},
		{"other path and service", routematch.Criteria{Path: prefix("/v1"), GRPC: service}, reach.None},
		{"regex and service", routematch.Criteria{Path: regex("/p.*"), GRPC: service}, reach.Some},
		{"path that is not valid and other service", routematch.Criteria{Path: exact("x"), GRPC: &routematch.GRPCCriteria{Service: "p"}}, reach.None},
		{"path and methods", routematch.Criteria{Path: prefix("/p.S"), Methods: []string{"POST"}}, reach.None},
		{"others", routematch.Criteria{
			Hosts: []string{"api.example"}, Headers: []routematch.HeaderCriteria{{Name: "x", Exact: "y"}}, When: "false", Topic: "t",
			GraphQL: &routematch.GraphQLCriteria{OperationName: "o"},
		}, reach.All},
	} {
		if got := reach.New(&tc.c).Binding(b); got != tc.want {
			t.Errorf("%s: the requests of /p.S/{a} = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// calls is a set with every type of method.
const calls = `syntax = "proto3"; package shop.v1; message M {}
	service Cart {
		rpc Get (M) returns (M) { option idempotency_level = NO_SIDE_EFFECTS; }
		rpc Put (M) returns (M) { option idempotency_level = IDEMPOTENT; }
		rpc Watch (M) returns (stream M) { option idempotency_level = NO_SIDE_EFFECTS; }
	}
	service Order { rpc Get (M) returns (M); }
	service None {}`

// TestCallsOfAMethod compares criteria with the calls that a gRPC, gRPC-Web or
// Connect client makes.
func TestCallsOfAMethod(t *testing.T) {
	set := descriptortest.Parse(t, descriptortest.Text(calls))
	// The levels are those of Cart/Get, Cart/Put, Cart/Watch and Order/Get.
	type levels = [4]reach.Level
	grpc := func(service, method string) routematch.Criteria {
		return routematch.Criteria{GRPC: &routematch.GRPCCriteria{Service: service, Method: method}}
	}
	for _, tc := range []struct {
		name string
		c    routematch.Criteria
		want levels
		all  reach.Level
	}{
		{"nothing", routematch.Criteria{}, levels{reach.All, reach.All, reach.All, reach.All}, reach.All},
		{"service", grpc("shop.v1.Cart", ""), levels{reach.All, reach.All, reach.All, reach.None}, reach.Some},
		{"method", grpc("shop.v1.Cart", "Put"), levels{reach.None, reach.All, reach.None, reach.None}, reach.Some},
		{"other service", grpc("shop.v1.Car", ""), levels{}, reach.None},
		{"other method", grpc("shop.v1.Cart", "Pu"), levels{}, reach.None},
		{"no service", grpc("", "Get"), levels{reach.Some, reach.Some, reach.Some, reach.Some}, reach.Some},
		{"exact path", routematch.Criteria{Path: exact("/shop.v1.Order/Get")}, levels{reach.None, reach.None, reach.None, reach.All}, reach.Some},
		{"prefix", routematch.Criteria{Path: prefix("/shop.v1.Cart")}, levels{reach.All, reach.All, reach.All, reach.None}, reach.Some},
		{"template", routematch.Criteria{Path: template("/{service}/Get")}, levels{reach.All, reach.None, reach.None, reach.All}, reach.Some},
		{"template of one segment", routematch.Criteria{Path: template("/{service}")}, levels{}, reach.None},
		{"regex", routematch.Criteria{Path: regex(`/shop\.v1\.\w+/(Get|Watch)`)}, levels{reach.All, reach.None, reach.All, reach.All}, reach.Some},
		{"regex that fits every call", routematch.Criteria{Path: regex(`/shop\..*`)}, levels{reach.All, reach.All, reach.All, reach.All}, reach.All},
		{"service and path", routematch.Criteria{Path: regex(".*/Get"), GRPC: &routematch.GRPCCriteria{Service: "shop.v1.Cart"}}, levels{reach.All}, reach.Some},
		{"POST", routematch.Criteria{Methods: []string{"POST"}}, levels{reach.Some, reach.All, reach.All, reach.All}, reach.Some},
		// A Connect client may send a unary call without side effects as a GET.
		{"GET", routematch.Criteria{Methods: []string{"GET"}}, levels{reach.Some}, reach.Some},
		{"GET and POST", routematch.Criteria{Methods: []string{"GET", "POST"}}, levels{reach.All, reach.All, reach.All, reach.All}, reach.All},
		{"PUT", routematch.Criteria{Methods: []string{"PUT"}}, levels{}, reach.None},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := reach.New(&tc.c)
			var want []string
			i := 0
			for m := range set.Methods() {
				if got := route.Method(m); got != tc.want[i] {
					t.Errorf("the calls of %s = %v, want %v", m.FullName(), got, tc.want[i])
				}
				if tc.want[i] != reach.None {
					want = append(want, m.FullName())
				}
				i++
			}
			methods, level := route.Methods(set)
			var got []string
			for _, m := range methods {
				got = append(got, m.FullName())
			}
			if !slices.Equal(got, want) || level != tc.all {
				t.Errorf("Methods() = %v, %v, want %v, %v", got, level, want, tc.all)
			}
		})
	}
}

// TestBindingsOfARoute picks the rules that a Route reaches, in their order.
func TestBindingsOfARoute(t *testing.T) {
	list := bindings(t, `get: "/v1/carts/{a}" additional_bindings { get: "/v2/carts/{a}" }`, `post: "/v1/carts" body: "*"`, `get: "/v1/{a}/x"`)
	for _, tc := range []struct {
		name string
		c    routematch.Criteria
		want []int
		all  reach.Level
	}{
		{"all", routematch.Criteria{Path: prefix("/")}, []int{0, 1, 2, 3}, reach.All},
		{"some of the rules", routematch.Criteria{Path: prefix("/v1")}, []int{0, 2, 3}, reach.Some},
		{"some of the requests", routematch.Criteria{Path: regex("/v./.*")}, []int{0, 1, 2, 3}, reach.Some},
		{"one", routematch.Criteria{Path: exact("/v2/carts/7"), Methods: []string{"GET"}}, []int{1}, reach.Some},
		{"none", routematch.Criteria{Path: prefix("/v3")}, nil, reach.None},
	} {
		got, level := reach.New(&tc.c).Bindings(list)
		var want []*httprule.Binding
		for _, i := range tc.want {
			want = append(want, list[i])
		}
		if !slices.Equal(got, want) || level != tc.all {
			t.Errorf("%s: Bindings() has %d bindings, %v, want those of %v, %v", tc.name, len(got), level, tc.want, tc.all)
		}
	}
	if got, level := reach.New(&routematch.Criteria{}).Bindings(nil); got != nil || level != reach.None {
		t.Errorf("Bindings(nil) = %v, %v, want none", got, level)
	}
}

// matcher returns the Router's own test of a path for a criterion.
func matcher(tb testing.TB, c *routematch.PathCriteria) func(path string) bool {
	tb.Helper()
	normalized := func(s string) string {
		path, err := routematch.NormalizePath(s)
		if err != nil {
			tb.Fatal(err)
		}
		return path
	}
	switch {
	case c.Exact != "":
		want := normalized(c.Exact)
		return func(path string) bool { return path == want }
	case c.Prefix != "":
		want := normalized(c.Prefix)
		return func(path string) bool { return routematch.PrefixMatch(want, path) }
	case c.Template != "":
		tmpl, err := routematch.ParseTemplate(c.Template)
		if err != nil {
			tb.Fatal(err)
		}
		return func(path string) bool {
			_, ok := tmpl.Match(path, nil)
			return ok
		}
	default:
		re, err := routematch.CompileRegex(c.Regex)
		if err != nil {
			tb.Fatal(err)
		}
		return re.MatchString
	}
}

// sequences returns every path of 1 to n segments from texts.
func sequences(n int, texts ...string) []string {
	var paths []string
	level := []string{""}
	for range n {
		var next []string
		for _, start := range level {
			for _, text := range texts {
				next = append(next, start+"/"+text)
			}
		}
		paths = append(paths, next...)
		level = next
	}
	return paths
}

// universe holds the paths that the exhaustive tests look at, and which of them
// the templates of rules match: every path of up to four segments, one more
// than a template or a criterion has, with segments that they name and others.
type universe struct {
	paths []string
	rules []*httprule.Binding
	match [][]bool
}

// newUniverse returns the universe of every template of up to three segments.
func newUniverse(t *testing.T) *universe {
	u := &universe{paths: sequences(4, "", "a", "a:v", "a:v:v", "z", "z:v", ":v")}
	templates := []string{"/", "/**", "/**:v"}
	for _, start := range sequences(3, "a", "*") {
		templates = append(templates, start, start+":v")
	}
	for _, start := range sequences(2, "a", "a:v", "*") {
		templates = append(templates, start+"/**", start+"/**:v", start+"/a")
	}
	rules := make([]string, len(templates))
	for i, text := range templates {
		rules[i] = fmt.Sprintf("get: %q", text)
	}
	u.rules = bindings(t, rules...)
	for _, b := range u.rules {
		match := make([]bool, len(u.paths))
		for i, path := range u.paths {
			_, match[i] = b.Template().Match(path, nil)
		}
		u.match = append(u.match, match)
	}
	return u
}

// want says by the paths of the universe how many of those of rule i a
// criterion lets through.
func (u *universe) want(i int, fits []bool) reach.Level {
	some, all := false, true
	for n, match := range u.match[i] {
		if match {
			some, all = some || fits[n], all && fits[n]
		}
	}
	switch {
	case !some:
		return reach.None
	case all:
		return reach.All
	default:
		return reach.Some
	}
}

// fits returns which paths of the universe the Router lets through.
func (u *universe) fits(tb testing.TB, c *routematch.PathCriteria) []bool {
	tb.Helper()
	match := matcher(tb, c)
	fits := make([]bool, len(u.paths))
	for i, path := range u.paths {
		fits[i] = match(path)
	}
	return fits
}

// smallCriteria returns every exact path, prefix and template of up to three segments.
func smallCriteria() []*routematch.PathCriteria {
	var criteria []*routematch.PathCriteria
	for _, path := range sequences(3, "", "a", "a:v", ":v") {
		criteria = append(criteria, exact(path), prefix(path))
	}
	criteria = append(criteria, template("/"))
	for _, path := range sequences(3, "a", "a:v", ":v", "{}") {
		// Each parameter has a name of its own.
		for i := 0; strings.Contains(path, "{}"); i++ {
			path = strings.Replace(path, "{}", fmt.Sprintf("{p%d}", i), 1)
		}
		criteria = append(criteria, template(path), template(path+"/"))
	}
	return criteria
}

// TestEveryPattern compares every small path criterion with every small
// template: a level is what the Router and the templates do with the paths.
func TestEveryPattern(t *testing.T) {
	u := newUniverse(t)
	criteria := smallCriteria()
	for _, c := range criteria {
		route := reach.New(&routematch.Criteria{Path: c})
		fits := u.fits(t, c)
		for i, b := range u.rules {
			if got, want := route.Binding(b), u.want(i, fits); got != want {
				t.Fatalf("%+v and %s = %v, want %v", *c, b.Template(), got, want)
			}
		}
	}
	if len(criteria) < 300 || len(u.rules) < 60 {
		t.Errorf("%d criteria and %d templates show little", len(criteria), len(u.rules))
	}
}

// TestSharedRoute asks one Route from many goroutines.
func TestSharedRoute(t *testing.T) {
	list := bindings(t, `get: "/v1/carts/{a}"`, `get: "/v2/{a=**}"`, `get: "/v3/x"`)
	set := descriptortest.Parse(t, descriptortest.Text(calls))
	route := reach.New(&routematch.Criteria{Path: regex("/v[12]/.*|/shop.*/Get")})
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() {
			for range 50 {
				if got, level := route.Bindings(list); len(got) != 2 || level != reach.Some {
					t.Errorf("Bindings() has %d bindings, %v, want 2, some", len(got), level)
				}
				if got, level := route.Methods(set); len(got) != 2 || level != reach.Some {
					t.Errorf("Methods() has %d methods, %v, want 2, some", len(got), level)
				}
			}
		})
	}
	group.Wait()
}

// first returns the first method of a set.
func first(tb testing.TB, set *descriptor.Set) *descriptor.Method {
	tb.Helper()
	for m := range set.Methods() {
		return m
	}
	tb.Fatal("the set has no method")
	return nil
}
