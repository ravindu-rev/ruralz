// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package expr

import (
	"encoding/json"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// partOf returns the part of a value that the paths name, all of it below each.
func partOf(paths ...[]string) *Excerpt {
	p := &Excerpt{}
	for _, path := range paths {
		p.Add(path, true)
	}
	return p
}

// TestPartOf checks what a part takes of a value: the members that it names, each as far
// as it does, an array without its elements where it names members of that, and all where
// it is whole, whatever it names below that.
func TestPartOf(t *testing.T) {
	const value = `{"a":{"b":1,"c":{"d":[2]}},"l":[{"a":3}],"n":null,"s":"text"}`
	typeOf := &Excerpt{}
	typeOf.Add([]string{"a"}, false)
	for name, tt := range map[string]struct {
		part *Excerpt
		want string
	}{
		"nothing":                 {&Excerpt{}, `{}`},
		"all":                     {Whole(), value},
		"a member":                {partOf([]string{"s"}), `{"s":"text"}`},
		"the type of a member":    {typeOf, `{"a":{}}`},
		"a member of a member":    {partOf([]string{"a", "c", "d"}), `{"a":{"c":{"d":[2]}}}`},
		"two members":             {partOf([]string{"n"}, []string{"a", "b"}), `{"a":{"b":1},"n":null}`},
		"a member, then all":      {partOf([]string{"a", "b"}, []string{"a"}), `{"a":{"b":1,"c":{"d":[2]}}}`},
		"all, then a member":      {partOf(nil, []string{"a", "b"}), value},
		"a member of an array":    {partOf([]string{"l", "a"}), `{"l":[]}`},
		"a member of a text":      {partOf([]string{"s", "a"}), `{"s":"text"}`},
		"a member of null":        {partOf([]string{"n", "a"}), `{"n":null}`},
		"a member that is absent": {partOf([]string{"x", "a"}, []string{"a", "x"}), `{"a":{}}`},
	} {
		got, err := json.Marshal(tt.part.Of(tree(t, value)))
		if err != nil || string(got) != tt.want {
			t.Errorf("%s of the value is %s, %v, want %s", name, got, err, tt.want)
		}
	}
}

// TestPartHas checks which members a part holds something of.
func TestPartHas(t *testing.T) {
	p := partOf([]string{"request", "body"}, []string{"auth", "claims", "sub"})
	for path, want := range map[string]bool{
		"":                       true,
		"request":                true,
		"request body":           true,
		"request body a b":       true,
		"request headers":        false,
		"auth claims":            true,
		"auth claims sub x":      true,
		"auth claims iss":        false,
		"consumer":               false,
		"consumer name and more": false,
	} {
		if got := p.Has(strings.Fields(path)...); got != want {
			t.Errorf("Has(%s) = %t, want %t", path, got, want)
		}
		if !Whole().Has(strings.Fields(path)...) {
			t.Errorf("the whole of a value lacks its member %s", path)
		}
	}
}

// randomPart returns a part that names members of the base variables and others.
func randomPart(r *rand.Rand, v map[string]any) *Excerpt {
	p := &Excerpt{}
	for range r.IntN(6) {
		var path []string
		for cur := v; len(cur) > 0 && r.IntN(5) > 0; {
			names := slices.Sorted(maps.Keys(cur))
			names = append(names, names...)
			names = append(names, "x-Tenant", "X-Tenant", "host", "Host", "other")
			name := names[r.IntN(len(names))]
			path = append(path, name)
			cur, _ = cur[name].(map[string]any)
		}
		p.Add(path, r.IntN(4) > 0)
	}
	return p
}

// TestPartOfBaseJSON checks for random parts that what a part makes of the variables is
// the part of all of them, for a request with every variable, for one before auth and for
// none.
func TestPartOfBaseJSON(t *testing.T) {
	full := &Request{
		Method: "POST", Scheme: "https", Host: "api.shop.example", Path: "/v1/orders/42",
		PathParams: []Param{{Name: "id", Value: "a b", Raw: "a%20b"}, {Name: "id", Value: "x", Raw: "x"}, {Name: "q", Value: "7", Raw: "7"}},
		Header:     http.Header{"X-Tenant": {"acme", "beta"}, "x-tenant": {"other"}, "Host": {"api.shop.example"}, "x-lower": {"1"}, "X-empty": nil},
		Body:       jsonValue{tree: tree(t, `{"amount":250,"lines":[{"sku":"a"}],"deep":{"a":{"b":null}}}`)},
	}
	full.SetRawQuery("a=1&a=2&b=x%20y&%C3%84=1")
	bare := &Request{Method: "GET", Path: "/"}
	kinds := map[string]*Vars{
		"all": {
			Request: full, Source: &Source{IP: netip.MustParseAddr("192.0.2.1"), Port: 443},
			Route:    &Route{Name: "orders", Labels: map[string]string{"team": "core"}},
			Consumer: &Consumer{Name: "acme", Tier: "gold", Tags: []string{"beta"}, Labels: map[string]string{"a": "b"}, Quotas: []string{"daily"}},
			Auth:     &Auth{Method: "jwt", Claims: jsonValue{tree: tree(t, `{"sub":"u1","groups":["a"],"realm":{"roles":["b"]}}`)}},
		},
		"before auth":    {Request: bare, Source: &Source{}, Route: &Route{Name: "orders"}},
		"without claims": {Request: bare, Auth: &Auth{Method: "api-key"}},
		"none":           nil,
	}
	r := rand.New(rand.NewPCG(3, 4)) //nolint:gosec // G404: parts of a test from a fixed seed.
	for name, v := range kinds {
		for i := range 2000 {
			withBody := r.IntN(2) == 0
			all, err := BaseJSON(v, withBody)
			if err != nil {
				t.Fatal(err)
			}
			p := randomPart(r, all)
			got, err := p.BaseJSON(v, withBody)
			if want := p.Of(all); err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("%s, part %d of the variables is\n%#v, %v, want\n%#v", name, i, got, err, want)
			}
		}
	}
}

// TestPartMakesNothingElse checks that a value of which a part holds nothing is not looked
// at: one that would cost a copy, or cannot be converted.
func TestPartMakesNothingElse(t *testing.T) {
	copies := 0
	v := &Vars{
		Request: &Request{Method: "GET", Body: document{jsonValue{tree: map[string]any{"a": "b"}}, &copies}},
		Auth:    &Auth{Method: "jwt", Claims: jsonValue{err: http.ErrBodyNotAllowed}},
	}
	got, err := partOf([]string{"request", "method"}, []string{"auth", "method"}, []string{"consumer"}).BaseJSON(v, true)
	want := map[string]any{"request": map[string]any{"method": "GET"}, "auth": map[string]any{"method": "jwt"}, "consumer": nil}
	if err != nil || !reflect.DeepEqual(got, want) || copies != 0 {
		t.Errorf("BaseJSON = %v, %v after %d copies, want %v", got, err, copies, want)
	}
	if _, err := partOf([]string{"auth", "claims", "sub"}).BaseJSON(v, true); err == nil {
		t.Error("claims that cannot be converted are no error for a part that holds one of them")
	}
}
