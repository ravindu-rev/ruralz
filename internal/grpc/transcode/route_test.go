// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transcode_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
	"github.com/ravindu-rev/ruralz/internal/grpc/reach"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// carts is a service with a unary method for each of two paths, one that streams its
// replies on a path between them, and one that has no rule.
const carts = `
	service Carts {
		rpc Get(Cart) returns (Cart) { option (google.api.http) = { get: "/v1/carts/{id}" }; }
		rpc Watch(Cart) returns (stream Cart) { option (google.api.http) = { get: "/v1/carts/watch" }; }
		rpc Put(Cart) returns (Cart) { option (google.api.http) = { put: "/v1/carts/{id}" body: "*" additional_bindings { post: "/v1/carts:put" body: "*" } }; }
		rpc Bare(Cart) returns (Cart);
	}
	message Cart { string id = 1; string name = 2; }`

// path returns the criteria of a Route with a path prefix and HTTP methods.
func path(prefix string, methods ...string) *routematch.Criteria {
	c := &routematch.Criteria{Methods: methods}
	if prefix != "" {
		c.Path = &routematch.PathCriteria{Prefix: prefix}
	}
	return c
}

// native returns the criteria of a Route with match.grpc.
func native(service, method string) *routematch.Criteria {
	return &routematch.Criteria{GRPC: &routematch.GRPCCriteria{Service: service, Method: method}}
}

// transcoders returns the Transcoder of each service.
func transcoders(of []*service) []*transcode.Transcoder {
	ts := make([]*transcode.Transcoder, len(of))
	for i, s := range of {
		ts[i] = s.t
	}
	return ts
}

// TestForward finds the method of each request that a Route can get, by the rules
// that its criteria reach.
func TestForward(t *testing.T) {
	one := newService(t, carts)
	// The second Upstream lacks Put, and has Get and Watch the other way round.
	other := newService(t, `
		service Carts {
			rpc Get(Cart) returns (stream Cart);
			rpc Watch(Cart) returns (Cart);
			rpc Bare(Cart) returns (Cart);
			rpc Own(Cart) returns (Cart) { option (google.api.http) = { get: "/v1/own" }; }
		}
		message Cart { string id = 1; }`)
	put := newService(t, `service Carts { rpc Put(Cart) returns (Cart); } message Cart { string id = 1; }`)
	for _, tt := range []struct {
		name     string
		criteria *routematch.Criteria
		sets     []*service
		// want holds for each request the method that it calls and the number of the
		// rule, or its error.
		want map[string]any
	}{
		{"every request", path(""), []*service{one}, map[string]any{
			"GET /v1/carts/42":     "Get 0",
			"HEAD /v1/carts/42":    "Get 0",
			"PUT /v1/carts/42":     "Put 0",
			"POST /v1/carts:put":   "Put 1",
			"GET /v1/carts/watch":  transcode.ErrStreams,
			"HEAD /v1/carts/watch": transcode.ErrStreams,
			// The rule that streams is not that of a PUT, so the next one has it.
			"PUT /v1/carts/watch":  "Put 0",
			"POST /v1/carts/42":    transcode.ErrNoMethod,
			"OPTIONS /v1/carts/42": transcode.ErrNoMethod,
			"GET /v1/carts:put":    transcode.ErrNoMethod,
			"GET /v1/carts":        transcode.ErrNoPath,
			"GET /v1/carts/":       transcode.ErrNoPath,
			"GET /t.Carts/Get":     transcode.ErrNoPath,
			"POST /t.Carts/Bare":   transcode.ErrNoPath,
		}},
		{"the rules within reach", path("/v1/carts", "PUT", "POST"), []*service{one}, map[string]any{
			"PUT /v1/carts/42": "Put 0",
			// A rule for GET is none of the Route's.
			"GET /v1/carts/42": transcode.ErrNoMethod,
		}},
		{"HEAD alone", path("/v1/carts", "HEAD"), []*service{one}, map[string]any{"HEAD /v1/carts/42": "Get 0"}},
		{"twice the same descriptors", path(""), []*service{one, one}, map[string]any{"GET /v1/carts/42": "Get 0", "PUT /v1/carts/42": "Put 0"}},
		{"a method that not every Upstream has", path(""), []*service{one, put}, map[string]any{
			"PUT /v1/carts/42":    "Put 0",
			"GET /v1/carts/42":    transcode.ErrNotShared,
			"GET /v1/carts/watch": transcode.ErrStreams,
		}},
		{"the rules of the first Upstream", path(""), []*service{put, one}, nil},
		{"nothing in common", path(""), []*service{one, other}, nil},
	} {
		f, err := transcode.NewForward(reach.New(tt.criteria), transcoders(tt.sets)...)
		if tt.want == nil {
			if err == nil {
				t.Errorf("%s: NewForward() has no error", tt.name)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: NewForward() = %v", tt.name, err)
			continue
		}
		for line, want := range tt.want {
			method, target, _ := strings.Cut(line, " ")
			b, err := f.Find(method, target)
			if e, fails := want.(error); fails {
				named := errors.Is(e, transcode.ErrStreams) || errors.Is(e, transcode.ErrNotShared)
				if _, coded := errcode.CodeOf(err); (b != nil) != named || !errors.Is(err, e) || coded {
					t.Errorf("%s: %s finds %v, %v, want %v", tt.name, line, b, err, e)
				}
				continue
			}
			if err != nil {
				t.Errorf("%s: %s: %v, want %v", tt.name, line, err, want)
				continue
			}
			if got := fmt.Sprintf("%s %d", b.Method().Name(), b.Index()); got != want {
				t.Errorf("%s: %s finds %s, want %s", tt.name, line, got, want)
			}
		}
	}
}

// TestForwardRules yields the rules within reach that make a call: none of a method that
// streams or that an Upstream lacks.
func TestForwardRules(t *testing.T) {
	one := newService(t, carts)
	get := newService(t, `service Carts { rpc Get(Cart) returns (Cart); rpc Watch(Cart) returns (Cart); } message Cart { string id = 1; }`)
	for _, tt := range []struct {
		name     string
		criteria *routematch.Criteria
		sets     []*service
		want     string
	}{
		{"every rule", path(""), []*service{one}, "Get 0, Put 0, Put 1"},
		{"the rules within reach", path("/v1/carts", "PUT"), []*service{one}, "Put 0"},
		{"the methods of every Upstream", path(""), []*service{one, get}, "Get 0"},
	} {
		f, err := transcode.NewForward(reach.New(tt.criteria), transcoders(tt.sets)...)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for b := range f.Rules() {
			got = append(got, fmt.Sprintf("%s %d", b.Method().Name(), b.Index()))
		}
		if strings.Join(got, ", ") != tt.want {
			t.Errorf("%s: Rules() = %q, want %q", tt.name, got, tt.want)
		}
		for b := range f.Rules() {
			if b != nil {
				break
			}
		}
	}
}

// TestForwardFindAll finds the rule that all requests of an exact path or a template
// have, or says that the values of the parameters decide.
func TestForwardFindAll(t *testing.T) {
	const cart = `message Cart { string id = 1; string name = 2; string kind = 3; }`
	one := newService(t, `
		service Carts {
			rpc Get(Cart) returns (Cart) { option (google.api.http) = { get: "/v1/carts/{id}" additional_bindings { get: "/v1/{name=shelves/*}/first" } }; }
			rpc Watch(Cart) returns (stream Cart) { option (google.api.http) = { get: "/v1/carts/watch" }; }
			rpc Put(Cart) returns (Cart) { option (google.api.http) = { put: "/v1/carts/{id}" body: "*" }; }
			rpc Orders(Cart) returns (Cart) { option (google.api.http) = { get: "/v1/orders/{id}" }; }
			rpc Tail(Cart) returns (stream Cart) { option (google.api.http) = { get: "/v1/logs/{id}" }; }
			rpc Last(Cart) returns (Cart) { option (google.api.http) = { get: "/v1/logs/last" }; }
			rpc Feed(Cart) returns (stream Cart) { option (google.api.http) = { get: "/v1/feeds/{id}" }; }
			rpc Any(Cart) returns (Cart) { option (google.api.http) = { custom { kind: "*" path: "/v1/feeds/{id}" } }; }
			rpc Cancel(Cart) returns (Cart) { option (google.api.http) = { post: "/v1/jobs/{id}:cancel" body: "*" additional_bindings { post: "/v1/jobs/{id}/run:now" body: "*" } }; }
			rpc Files(Cart) returns (Cart) { option (google.api.http) = { get: "/v1/files/{name=**}" }; }
			rpc Own(Cart) returns (Cart) { option (google.api.http) = { get: "/v1/own/{id}" }; }
		}`+cart)
	other := newService(t, `
		service Carts {
			rpc Get(Cart) returns (Cart);
			rpc Watch(Cart) returns (stream Cart);
			rpc Put(Cart) returns (Cart);
			rpc Orders(Cart) returns (Cart);
			rpc Tail(Cart) returns (stream Cart);
			rpc Last(Cart) returns (Cart);
			rpc Feed(Cart) returns (stream Cart);
			rpc Any(Cart) returns (Cart);
			rpc Cancel(Cart) returns (Cart);
			rpc Files(Cart) returns (Cart);
		}`+cart)
	exact := func(s string) routematch.PathCriteria { return routematch.PathCriteria{Exact: s} }
	template := func(s string) routematch.PathCriteria { return routematch.PathCriteria{Template: s} }
	for _, tt := range []struct {
		name   string
		method string
		path   routematch.PathCriteria
		// want is the method and the number of the rule, "" for none, and err the
		// error.
		want string
		err  error
	}{
		{"an exact path", "GET", exact("/v1/carts/42"), "Get 0", nil},
		{"an exact path in another form", "GET", exact("/v1/%63arts/./42"), "Get 0", nil},
		{"an exact path of another rule", "GET", exact("/v1/carts/watch"), "Watch 0", transcode.ErrStreams},
		{"HEAD", "HEAD", exact("/v1/carts/42"), "Get 0", nil},
		{"a template", "GET", template("/v1/carts/{cart}"), "Get 0", nil},
		{"another HTTP method", "PUT", template("/v1/carts/{cart}"), "Put 0", nil},
		{"a parameter in a variable of several segments", "GET", template("/v1/shelves/{shelf}/first"), "Get 1", nil},
		{"parameters under the rest", "GET", template("/v1/files/{dir}/{file}/"), "Files 0", nil},
		{"a literal with a verb", "POST", template("/v1/jobs/{job}/run:now"), "Cancel 1", nil},
		{"a parameter that says the rule", "GET", template("/v1/{kind}/{id}"), "", transcode.ErrVaries},
		{"a parameter that one rule spells out", "PUT", template("/v1/{kind}/{id}"), "", transcode.ErrVaries},
		{"a unary method beside one that streams", "GET", template("/v1/logs/{id}"), "", transcode.ErrVaries},
		// The rule for every HTTP method on the same path never has a GET.
		{"a method that streams before a unary one", "GET", template("/v1/feeds/{id}"), "Feed 0", transcode.ErrStreams},
		{"a method of one Upstream", "GET", template("/v1/own/{id}"), "Own 0", transcode.ErrNotShared},
		{"no rule for the HTTP method", "DELETE", template("/v1/carts/{cart}"), "", transcode.ErrNoMethod},
		{"no rule for the path", "GET", template("/v1/carts/{cart}/items"), "", transcode.ErrNoPath},
		{"a slash that no rule has", "GET", template("/v1/carts/{cart}/"), "", transcode.ErrNoPath},
		{"a verb that no parameter holds", "POST", template("/v1/jobs/{job}"), "", transcode.ErrNoPath},
		{"a template without a parameter", "GET", template("/v1/carts/watch"), "Watch 0", transcode.ErrStreams},
		{"the root path", "GET", template("/"), "", transcode.ErrNoPath},
		{"a prefix", "GET", routematch.PathCriteria{Prefix: "/v1/carts/42"}, "", transcode.ErrVaries},
		{"an expression", "GET", routematch.PathCriteria{Regex: "/v1/carts/42"}, "", transcode.ErrVaries},
		{"no form", "GET", routematch.PathCriteria{}, "", transcode.ErrVaries},
		{"two forms", "GET", routematch.PathCriteria{Exact: "/v1/carts/42", Template: "/v1/carts/{id}"}, "", transcode.ErrVaries},
		{"no path", "GET", exact("/%zz"), "", transcode.ErrVaries},
		{"no template", "GET", template("/v1/{a}{b}"), "", transcode.ErrVaries},
	} {
		// The rules within the reach of the Route and all of them give one answer.
		for _, c := range []*routematch.Criteria{{Path: &tt.path, Methods: []string{tt.method}}, {}} {
			f, err := transcode.NewForward(reach.New(c), one.t, other.t)
			if err != nil {
				// A Route that reaches nothing that can be called is no Route.
				continue
			}
			b, err := f.FindAll(tt.method, &tt.path)
			got := ""
			if b != nil {
				got = fmt.Sprintf("%s %d", b.Method().Name(), b.Index())
			}
			if got != tt.want || !errors.Is(err, tt.err) {
				t.Errorf("%s: FindAll(%s) = %q, %v, want %q, %v", tt.name, tt.method, got, err, tt.want, tt.err)
			}
		}
	}
}

// TestForwardHasTheTypesOfAll has a reply hold what the set of any Upstream
// declares.
func TestForwardHasTheTypesOfAll(t *testing.T) {
	const holder = `service S { rpc Do(Holder) returns (Holder) { option (google.api.http) = { get: "/do" }; } } message Holder { google.protobuf.Any any = 1; }`
	first, second := newService(t, holder), newService(t, holder+`message Own { string name = 1; }`)
	f, err := transcode.NewForward(reach.New(path("")), first.t, second.t)
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.Find("GET", "/do")
	if err != nil {
		t.Fatal(err)
	}
	res, err := writeResponse(t, f.Transcoder(), b, second.wire(t, "t.Holder", `any { [x/t.Own] { name: "a" } }`), noLimit)
	if err != nil || string(res.Body) != `{"any":{"@type":"x/t.Own","name":"a"}}` {
		t.Errorf("WriteResponse() = %+v, %v", res, err)
	}
}

// TestRoutesShareATable has the Routes that reach every rule of a set, such as those
// of many hosts, hold its table once.
func TestRoutesShareATable(t *testing.T) {
	const n = 2000
	var text strings.Builder
	text.WriteString("service S {\n")
	for i := range n {
		fmt.Fprintf(&text, "rpc Do%d(M) returns (M) { option (google.api.http) = { get: \"/v1/a%d/{id}\" }; }\n", i, i)
	}
	text.WriteString("} message M { string id = 1; }")
	s := newService(t, text.String())
	forward := func(c *routematch.Criteria) func() any {
		return func() any {
			f, err := transcode.NewForward(reach.New(c), s.t)
			if err != nil {
				t.Fatal(err)
			}
			if b, err := f.Find("GET", "/v1/a1999/x"); err != nil || b.Method().Name() != "Do1999" {
				t.Errorf("Find() = %v, %v", b, err)
			}
			return f
		}
	}
	first := allocs.Held(forward(path("")))
	if next := allocs.Held(forward(path("/v1", "GET"))); next > first/2 {
		t.Errorf("the first Route holds %d bytes and the next one %d, want no second table", first, next)
	}
}

// newEqual returns a service of which two methods have the same rule, so there is no
// table of all its rules.
func newEqual(tb testing.TB) *service {
	tb.Helper()
	set := descriptortest.Parse(tb, descriptortest.Text(imports+`
	service S {
		rpc A(M) returns (M) { option (google.api.http) = { get: "/v1/{a}" }; }
		rpc B(M) returns (M) { option (google.api.http) = { get: "/v1/{b}" }; }
		rpc C(M) returns (M) { option (google.api.http) = { get: "/v2/c" }; }
	}
	message M { string a = 1; string b = 2; }`))
	t, err := transcode.New(tb.Context(), set)
	if err != nil {
		tb.Fatal(err)
	}
	return &service{set: set, t: t}
}

// The error of the equal rules.
const (
	equalRules = `the google.api.http rule of method "t.S.B" has the path template "/v1/{b}" for GET, which matches the same paths as "/v1/{a}" in the google.api.http rule of method "t.S.A"`
	equalHint  = "give each method a path of its own, or pin a descriptor set without one of them"
)

// checkRule holds err, that of the descriptors of a Route, to the method that it
// names, its sentence and its hint.
func checkRule(tb testing.TB, err error, method, want, hint string) {
	tb.Helper()
	checkError(tb, err, "RZ-CFG-061", want)
	if e := (*httprule.Error)(nil); errors.As(err, &e) && (e.Method != method || e.Hint != hint) {
		tb.Errorf("the error is of method %q with the hint\n%s, want %q and\n%s", e.Method, e.Hint, method, hint)
	}
}

// TestForwardOfNoCall refuses a Route with HTTP criteria that its descriptors serve
// nothing of, or whose rules leave the method of a request open.
func TestForwardOfNoCall(t *testing.T) {
	one, same := newService(t, carts), newEqual(t)
	bare := newService(t, `service S { rpc Do(M) returns (M); } message M {}`)
	every := newService(t, `service S { rpc Do(M) returns (M) { option (google.api.http) = { custom { kind: "*" path: "/v1/{a}" } }; } } message M { string a = 1; }`)
	const noRule = "no google.api.http rule of the descriptors takes a request that the Route matches"
	for _, tt := range []struct {
		name     string
		criteria *routematch.Criteria
		sets     []*service
		// method, want and hint are those of the error.
		method, want, hint string
	}{
		{"no rule at all", path(""), []*service{bare}, "", "the descriptors have no google.api.http rule", "annotate a unary method with option (google.api.http)"},
		{"no rule for the path", path("/v2"), []*service{one}, "", noRule, `match the requests of a rule, such as GET /v1/carts/{id} of method "t.Carts.Get"`},
		{"no rule for the HTTP method", path("/v1", "DELETE"), []*service{one}, "", noRule, `match the requests of a rule, such as GET /v1/carts/{id} of method "t.Carts.Get"`},
		{"a rule for every HTTP method on another path", path("/v2"), []*service{every}, "", noRule, `match the requests of a rule, such as any HTTP method on /v1/{a} of method "t.S.Do"`},
		{
			"a rule of a method that streams", &routematch.Criteria{Path: &routematch.PathCriteria{Exact: "/v1/carts/watch"}, Methods: []string{"GET"}},
			[]*service{newService(t, `
				service S { rpc Do(M) returns (stream M) { option (google.api.http) = { get: "/v1/carts/watch" }; } rpc Of(M) returns (M) { option (google.api.http) = { get: "/v1/of" }; } }
				message M {}`)},
			"t.S.Do", `the google.api.http rules that take the requests of the Route are those of methods that stream, such as "t.S.Do"`, "",
		},
		{
			"methods of one Upstream", path("/v1"),
			[]*service{one, bare},
			"t.Carts.Get",
			`the google.api.http rules that take the requests of the Route are those of methods that not every Upstream has as a unary one, such as "t.Carts.Get"`, "",
		},
		{"two equal rules", path("/v1"), []*service{same}, "t.S.B", equalRules, equalHint},
		{"two equal rules among all", path(""), []*service{same}, "t.S.B", equalRules, equalHint},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, err := transcode.NewForward(reach.New(tt.criteria), transcoders(tt.sets)...)
			if f != nil {
				t.Errorf("NewForward() = %v", f)
			}
			checkRule(t, err, tt.method, tt.want, tt.hint)
		})
	}
	// A Route that reaches one of them, or none, has nothing to choose between.
	if _, err := transcode.NewForward(reach.New(path("/v2")), same.t); err != nil {
		t.Errorf("NewForward() of a Route that reaches no equal rules = %v", err)
	}
}

// TestReverse knows the calls that every Upstream of a Route can be sent, each by the
// rules of its own.
func TestReverse(t *testing.T) {
	one := newService(t, carts)
	// The second API has the carts elsewhere, and no way to ask for Put.
	other := newService(t, `
		service Carts {
			rpc Get(Cart) returns (Cart) { option (google.api.http) = { post: "/v2/carts:get" body: "*" }; }
			rpc Put(Cart) returns (Cart) { option (google.api.http) = { put: "/v2/*/{id}" }; }
			rpc Bare(Cart) returns (Cart) { option (google.api.http) = { get: "/v2/bare" }; }
		}
		message Cart { string id = 1; google.protobuf.Any any = 3; }
		message Own { string name = 1; }`)
	for _, tt := range []struct {
		name     string
		criteria *routematch.Criteria
		sets     []*service
		// want are the methods that can be sent, and requests what the message
		// {id: "a"} of the first one becomes for each Upstream.
		want     string
		requests []string
	}{
		{"a service", native("t.Carts", ""), []*service{one}, "Get Put", []string{"GET /v1/carts/a"}},
		{"a method", native("t.Carts", "Put"), []*service{one}, "Put", []string{"PUT /v1/carts/a {}"}},
		{"two Upstreams", native("t.Carts", ""), []*service{one, other}, "Get", []string{"GET /v1/carts/a", `POST /v2/carts:get {"id":"a"}`}},
		{"two Upstreams the other way round", native("t.Carts", ""), []*service{other, one}, "Get", []string{`POST /v2/carts:get {"id":"a"}`, "GET /v1/carts/a"}},
	} {
		v, err := transcode.NewReverse(reach.New(tt.criteria), transcoders(tt.sets)...)
		if err != nil {
			t.Errorf("%s: NewReverse() = %v", tt.name, err)
			continue
		}
		var got []string
		for _, name := range []string{"Get", "Watch", "Put", "Bare", "None"} {
			if v.Sends("/t.Carts/" + name) {
				got = append(got, name)
			}
		}
		if strings.Join(got, " ") != tt.want {
			t.Errorf("%s: the methods %q can be sent, want %q", tt.name, got, tt.want)
			continue
		}
		for i, want := range tt.requests {
			tr, m := v.Upstream(i, "/t.Carts/"+got[0])
			if m != tt.sets[i].set.Method("t.Carts", got[0]) {
				t.Errorf("%s: Upstream %d has the method %v", tt.name, i, m)
			}
			_, req, err := writeRequest(t, tr, m, []byte("\x0a\x01a"), noLimit)
			if err != nil {
				t.Errorf("%s: Upstream %d: %v", tt.name, i, err)
				continue
			}
			line := req.Method + " " + req.Path
			if len(req.Body) > 0 {
				line += " " + string(req.Body)
			}
			if line != want {
				t.Errorf("%s: Upstream %d gets %s, want %s", tt.name, i, line, want)
			}
		}
	}

	// A google.protobuf.Any holds what the set of any Upstream declares.
	v, err := transcode.NewReverse(reach.New(native("t.Carts", "Get")), transcoders([]*service{newService(t, strings.Replace(carts, "string name = 2;", "google.protobuf.Any any = 3;", 1)), other})...)
	if err != nil {
		t.Fatal(err)
	}
	tr, m := v.Upstream(0, "/t.Carts/Get")
	b, _, err := writeRequest(t, tr, m, []byte("\x0a\x01a"), noLimit)
	if err != nil {
		t.Fatal(err)
	}
	msg, _, err := readResponse(t, tr, nil, b, &transcode.Response{Status: 200, ContentType: []string{"application/json"}, Body: []byte(`{"any":{"@type":"x/t.Own","name":"b"}}`)}, noLimit)
	if err != nil || !other.same(t, "t.Cart", msg, `any { [x/t.Own] { name: "b" } }`) {
		t.Errorf("ReadResponse() = %q, %v", msg, err)
	}
}

// TestReverseOfNoCall refuses a Route with match.grpc of which no call can be sent,
// or whose calls an API could not tell apart.
func TestReverseOfNoCall(t *testing.T) {
	one, all, same := newService(t, carts), newService(t, forms), newEqual(t)
	const none = "no method that the Route matches has an HTTP request, such as "
	for _, tt := range []struct {
		name     string
		criteria *routematch.Criteria
		sets     []*service
		// method and want are those of the error.
		method, want string
	}{
		{"another service", native("t.Other", ""), []*service{one}, "", "the descriptors have no method that the Route matches"},
		{"another method", native("t.Carts", "Other"), []*service{one}, "", "the descriptors have no method that the Route matches"},
		{"a method that streams", native("t.Carts", "Watch"), []*service{one}, "t.Carts.Watch", none + `"t.Carts.Watch", which streams`},
		{"a method without a rule", native("t.Carts", "Bare"), []*service{one}, "t.Carts.Bare", none + `"t.Carts.Bare", which has no google.api.http rule that says a whole path`},
		{"a rule that says no whole path", native("t.S", "Free"), []*service{all}, "t.S.Free", none + `"t.S.Free", which has no google.api.http rule that says a whole path`},
		{"a method of one Upstream", native("t.S", "Do"), []*service{all, one}, "t.S.Do", none + `"t.S.Do", which not every Upstream has with a rule to be sent by`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			v, err := transcode.NewReverse(reach.New(tt.criteria), transcoders(tt.sets)...)
			if v != nil {
				t.Errorf("NewReverse() = %v", v)
			}
			checkRule(t, err, tt.method, tt.want, "")
		})
	}
	for _, sets := range [][]*service{{same}, {newService(t, `service S { rpc A(M) returns (M) { option (google.api.http) = { get: "/a" }; } } message M {}`), same}} {
		_, err := transcode.NewReverse(reach.New(native("t.S", "")), transcoders(sets)...)
		checkRule(t, err, "t.S.B", equalRules, equalHint)
	}
	if _, err := transcode.NewReverse(reach.New(native("t.S", "A")), same.t); err != nil {
		t.Errorf("NewReverse() of a Route to one of the equal methods = %v", err)
	}
}
