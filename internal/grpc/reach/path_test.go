// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package reach_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
	"github.com/ravindu-rev/ruralz/internal/grpc/reach"
	"github.com/ravindu-rev/ruralz/internal/routematch"
)

// TestPathOfARule has the paths that a rule and a path criterion share in one form, or
// none where they are of any length or a regular expression picks them.
func TestPathOfARule(t *testing.T) {
	const none = "none"
	for _, tc := range []struct {
		name string
		path *routematch.PathCriteria
		want map[string]string
	}{
		{"no path", nil, map[string]string{
			"/": "/", "/v1/{a}": "/v1/*", "/v1/{a=x/*}/y/*:go": "/v1/x/*/y/*:go", "/v1/{a=**}": none, "/v1/x:y:go": "/v1/x:y:go",
		}},
		{"exact", exact("/v1/%63arts/42"), map[string]string{
			"/v1/carts/42": "/v1/carts/42", "/v1/carts/{a}": "/v1/carts/42", "/v1/{a=carts/*}": "/v1/carts/42", "/{a=**}": "/v1/carts/42", "/v1/carts/42/{a=**}": "/v1/carts/42",
		}},
		{"exact with a verb", exact("/v1/carts:go"), map[string]string{"/v1/{a}:go": "/v1/carts:go", "/v1/{a}": "/v1/carts:go", "/v1/{a=**}:go": "/v1/carts:go"}},
		{"exact with empty segments", exact("/v1//"), map[string]string{"/v1/{a=**}": "/v1//"}},
		{"exact root", exact("/"), map[string]string{"/": "/", "/{a=**}": "/"}},
		{"exact with a verb alone", exact("/:go"), map[string]string{"/{a=**}:go": "/:go", "/{a}": "/:go"}},
		{"template", template("/v1/{kind}/{id}"), map[string]string{
			"/v1/carts/{a}": "/v1/carts/*", "/v1/{a}/{b}": "/v1/*/*", "/v1/{a=**}": "/v1/*/*", "/v1/{a=**}:go": "/v1/*/*:go", "/v1/carts/{a}:go": "/v1/carts/*:go",
		}},
		{"template with literals", template("/v1/carts/{id}/"), map[string]string{"/{a}/{b=**}": "/v1/carts/*/"}},
		{"prefix", prefix("/v1/carts"), map[string]string{
			"/v1/carts/{a}": "/v1/carts/*", "/v1/{a}": "/v1/carts", "/{a}/{b}/{c}": "/v1/carts/*", "/v1/carts/{a=**}": none, "/{a}/{b}:go": none,
		}},
		{"prefix with a trailing slash", prefix("/v1/"), map[string]string{"/v1/{a}": "/v1/*", "/{a}/{b}": "/v1/*"}},
		{"prefix with a verb", prefix("/v1:go"), map[string]string{"/{a}:go": "/v1:go", "/{a}": "/v1:go", "/{a}/{b}:go": "/v1:go/*:go"}},
		{"regex", regex("/v1/carts/(42|x:go)"), map[string]string{"/v1/carts/42": "/v1/carts/42", "/v1/carts/x:go": "/v1/carts/x:go", "/v1/carts/{a}": none, "/v1/{a=**}": none}},
		{"regex that leaves nothing open", regex("/v1/.*"), map[string]string{"/v1/{a}": none}},
		{"criterion that is not valid", exact("v1"), map[string]string{"/v1": none}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := reach.New(&routematch.Criteria{Path: tc.path})
			for rule, want := range tc.want {
				b := bindings(t, fmt.Sprintf("get: %q", rule))[0]
				p, ok := route.Path(b)
				got := none
				if ok {
					got = p.String()
				}
				if route.Binding(b) == reach.None {
					// Nothing is said about a rule that the Route does not reach.
					want, got = none, none
				}
				if got != want {
					t.Errorf("the paths of %q have the form %s, want %s", rule, got, want)
				}
			}
		})
	}
}

// fitsForm reports whether path has the form p.
func fitsForm(p reach.Path, path string) bool {
	if p.Verb != "" {
		var ok bool
		if path, ok = strings.CutSuffix(path, ":"+p.Verb); !ok {
			return false
		}
	}
	segments := strings.Split(path[1:], "/")
	if len(segments) != len(p.Segments) {
		return false
	}
	for i, s := range p.Segments {
		if s.Kind == httprule.Literal && segments[i] != s.Text || s.Kind == httprule.One && segments[i] == "" {
			return false
		}
	}
	return true
}

// TestPathOfEveryPattern compares the form of every small criterion and every small
// template with the paths that the Router and the template let through: they are those of
// the form, no more and no fewer.
func TestPathOfEveryPattern(t *testing.T) {
	u := newUniverse(t)
	forms := 0
	for _, c := range smallCriteria() {
		route := reach.New(&routematch.Criteria{Path: c})
		fits := u.fits(t, c)
		for i, b := range u.rules {
			if route.Binding(b) == reach.None {
				continue
			}
			p, ok := route.Path(b)
			segments := b.Template().Segments()
			rest := len(segments) > 0 && segments[len(segments)-1].Kind == httprule.Rest
			if ok == (rest && c.Prefix != "") {
				t.Fatalf("%+v and %s have a form: %v", *c, b.Template(), ok)
			}
			if !ok {
				continue
			}
			forms++
			verbAlone := rest && p.Verb != "" && p.Segments[len(p.Segments)-1].Kind == httprule.One
			for n, path := range u.paths {
				if verbAlone && strings.HasSuffix(path, "/:"+p.Verb) {
					continue
				}
				if got, want := fitsForm(p, path), u.match[i][n] && fits[n]; got != want {
					t.Fatalf("%+v and %s have the form %s, which has the path %s: %v, want %v", *c, b.Template(), p, path, got, want)
				}
			}
		}
	}
	if forms < 1000 {
		t.Errorf("%d forms show little", forms)
	}
}
