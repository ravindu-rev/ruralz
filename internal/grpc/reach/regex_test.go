// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package reach_test

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/grpc/reach"
	"github.com/ravindu-rev/ruralz/internal/routematch"
)

// randomRegex returns a regular expression over the characters of the universe.
func randomRegex(r *rand.Rand, depth int) string {
	if depth == 0 || r.IntN(5) == 0 {
		return []string{"/", "a", ":v", "z", ".", "[^/]", "[a-z]", "/a", "/a:v", "/.*", "^", "$", `\b`, `\B`, "", " ", "[:/]"}[r.IntN(17)]
	}
	switch r.IntN(6) {
	case 0:
		return "(" + randomRegex(r, depth-1) + "|" + randomRegex(r, depth-1) + ")"
	case 1:
		return "(?:" + randomRegex(r, depth-1) + ")" + []string{"*", "+", "?", "{2}", "*?"}[r.IntN(5)]
	default:
		return randomRegex(r, depth-1) + randomRegex(r, depth-1)
	}
}

// TestAnyRegex compares regular expressions at random with every small
// template. No path of the Router may be one that the level denies: a None holds
// for each path of the universe, and so does an All. For one path the level is
// that of the Router.
func TestAnyRegex(t *testing.T) {
	u := newUniverse(t)
	r := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // G404: a fixed seed, no secret.
	counts := map[reach.Level]int{}
	for range 600 {
		c := regex("/" + randomRegex(r, 4))
		route := reach.New(&routematch.Criteria{Path: c})
		fits := u.fits(t, c)
		for i, b := range u.rules {
			got, want := route.Binding(b), u.want(i, fits)
			one := !strings.Contains(b.Template().String(), "*")
			if got == reach.None && want != reach.None || got == reach.All && want != reach.All || one && got != want {
				t.Fatalf("%q and %s = %v, want %v", c.Regex, b.Template(), got, want)
			}
			if got == reach.Some && want == reach.None {
				// It fits a longer path than those of the universe, or an assertion keeps it away.
				counts[got]--
			}
			counts[got]++
		}
	}
	if counts[reach.None] < 1000 || counts[reach.Some] < 1000 || counts[reach.All] < 100 {
		t.Errorf("the levels %v show little", counts)
	}
}

// TestLongRegex ends the look at an expression that is too large, or that takes
// too many steps for a list of rules: what is left is Some.
func TestLongRegex(t *testing.T) {
	path := "/" + strings.Repeat("a", 1000)
	many := make([]string, 20)
	for i := range many {
		many[i] = fmt.Sprintf("get: %q", fmt.Sprintf("%s/%d", path, i))
	}
	list := bindings(t, many...)

	// Every state of the expression is there after each character.
	part := "(?:a?){1000}"
	route := reach.New(&routematch.Criteria{Path: regex("/" + strings.Repeat(part, 3) + "/x")})
	for _, b := range list {
		if level := route.Binding(b); level != reach.None {
			t.Fatalf("the requests of one rule = %v, want none", level)
		}
	}
	got, level := route.Bindings(list)
	if len(got) == 0 || len(got) == len(list) || got[0] == list[0] || got[len(got)-1] != list[len(list)-1] || level != reach.Some {
		t.Errorf("Bindings() has %d of %d bindings, %v, want the last ones, some", len(got), len(list), level)
	}

	route = reach.New(&routematch.Criteria{Path: regex("/" + strings.Repeat(part, 12) + "/x")})
	if level := route.Binding(list[0]); level != reach.Some {
		t.Errorf("the requests of an expression that is too large = %v, want some", level)
	}
}
