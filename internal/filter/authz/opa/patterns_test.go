// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/open-policy-agent/opa/v1/ast"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/authz/opa/check"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// letters returns n different letters, each between before and after.
func letters(n int, before, after string) string {
	var out strings.Builder
	for r := '\u4e00'; n > 0; r, n = r+1, n-1 {
		out.WriteString(before + string(r) + after)
	}
	return out.String()
}

// TestPatternsStay checks that a pattern that each request needs stays compiled, whatever
// others the requests bring, and that of those only so many are kept.
func TestPatternsStay(t *testing.T) {
	ps := newPatterns()
	get := func(text string) *pattern {
		p := newBudget(ps).regex(str(text))
		if p == nil {
			t.Fatalf("no pattern for %q", text)
		}
		return p
	}
	needed := get("^needed$")
	for i := range 5000 {
		get(fmt.Sprintf("^other %d$", i))
		if get("^needed$") != needed {
			t.Fatalf("the pattern is compiled again after %d others", i)
		}
	}
	size := 0
	for _, p := range ps.now {
		size += p.size
	}
	if len(ps.now) == 0 || len(ps.old) == 0 || size != ps.size || size > maxKept {
		t.Errorf("%d and %d patterns are kept, the newer ones of %d bytes and counted as %d, want at most %d", len(ps.now), len(ps.old), size, ps.size, maxKept)
	}
	kept := func(text string) bool {
		first := get(text)
		return get(text) == first
	}
	if !kept("a{1000}b{1000}c{1000}") {
		t.Error("a large pattern is not kept")
	}
	if kept("(?:abcdefghijklmnop){1000}") {
		t.Error("a pattern that takes more than half of the room is kept")
	}
}

// TestPatternsCountTheirMemory checks that a pattern takes no more bytes than it counts, as
// long as it is compiled and while it is kept, whatever is in it.
func TestPatternsCountTheirMemory(t *testing.T) {
	measureHeap(t)
	for _, text := range []string{
		"a", "^a$", "^other 1234 [a-z]+$", "(foo|bar|baz)+x", `^(\d{4})-(\d{2})-(\d{2})$`, `\b\d{4}[ -]?\d{4}\b`, "a{900}", "^a{900}$", `^\w{900}$`, "(?i)[a-z]{100}",
		`\pL+`, `^\pL+$`, `^\pL{9}$`, `\pL{900}`, `^\pL{300}$`, `^[\pL\pN]{300}$`, `^(?i)\pL{100}$`, `^[^\pL]{100}`, "[^a]{900}", `^\pL*\pN*\pP*\pS*$`, `^(\w*\s*)*$`,
		"^" + letters(20, "", "*") + "$", "^" + letters(400, "", "*") + "$", "^" + letters(400, "", "?") + "$", "^" + letters(100, "(", ")?") + "$", "^" + letters(400, "", "+") + "$",
		"^(" + letters(150, "", "|") + "a)$", "^(" + letters(20, "", "x|") + "a)$", "^(" + letters(150, "", "x|") + "a)$",
		letters(200, "[a", "]"), "^" + letters(200, "[a", "]") + "$", letters(200, "a[a", "]"), strings.Repeat(`[\w\w\w\w\w\w]`, 200), strings.Repeat("()", 60),
	} {
		b := newBudget(nil)
		var p *pattern
		took := allocs.Least(3, func() {
			b.left = maxSteps
			p = b.compile(text)
		})
		if p == nil {
			t.Errorf("%.40s: %v, want a pattern", text, b.err())
			continue
		}
		if steps := maxSteps - b.left; took > uint64(32*steps+4<<10) { //nolint:gosec // G115: steps is not negative.
			t.Errorf("%.40s takes %d bytes in %d steps", text, took, steps)
		}
		if held := allocs.Held(func() any { return b.compile(text) }); held > int64(p.size) {
			t.Errorf("%.40s holds %d bytes and counts %d", text, held, p.size)
		}
	}
}

// TestSearchesCountTheirMemory checks that a search takes about as many bytes as it counts,
// whatever the groups of the expression are, when Go has kept nothing of an earlier one.
func TestSearchesCountTheirMemory(t *testing.T) {
	measureHeap(t)
	for _, tt := range []struct{ regex, text string }{
		{"a+b", strings.Repeat("a", 100)},
		{"(a|b)*c", strings.Repeat("a", 20_000)},
		{"(a|b)*c", strings.Repeat("a", 60_000)},
		{strings.Repeat("a?", 300) + "b", strings.Repeat("a", 10)},
		{strings.Repeat("(a?)", 30) + "b", strings.Repeat("a", 3000)},
		{strings.Repeat("(a?)", 150) + "b", strings.Repeat("a", 10)},
	} {
		ops := []*ast.Term{str(tt.regex), str(tt.text)}
		b := newBudget(newPatterns())
		if b.regex(ops[0]) == nil {
			t.Fatalf("%.40s: %v, want a pattern", tt.regex, b.err())
		}
		runtime.GC()
		runtime.GC() // Go lets go of what searches took when it has collected twice.
		b.left = maxSteps
		took := allocs.Bytes(func() { matchRegex(b, ops) })
		if steps := maxSteps - b.left; took > uint64(64*steps+64<<10) { //nolint:gosec // G115: steps is not negative.
			t.Errorf("%.40s takes %d bytes for a text of %d in %d steps", tt.regex, took, len(tt.text), steps)
		}
	}
}

// TestPatternsOfTheRego checks that a pattern that is a constant in the Rego or in the query
// is compiled with the Policy, whichever built-in it is for and wherever the call is, and
// that a request takes no steps for it.
func TestPatternsOfTheRego(t *testing.T) {
	const module = `package ruralz
allow := x if {
	regex.match("a+1", input.request.path)
	x := count([y | y := regex.find_n("a+2", input.request.path, 1)])
}
f(x) := regex.replace(x, "a+3", "")
g if every x in input.request.header { regex.split("a+4", x) != [] }
h if not glob.match("a*5", ["/"], input.request.path)
i := regex.template_match("a{b+}6", input.request.path, "{", "}")
j := regex.find_all_string_submatch_n("a+7", input.request.path, 1) if regex.match("a+8", input.request.path)
k if regex.match(concat("", ["a+", "9"]), input.request.path)
l if regex.match("(", input.request.path)
m := {true: allow}`
	ce, fs, err := check.New().Inline(t.Context(), &v1alpha1.AuthzOPAConfig{Module: module, Query: "data.ruralz.allow"})
	if err != nil || len(fs) > 0 {
		t.Fatalf("Inline: %+v, %v", fs, err)
	}
	q, err := prepareQuery(t.Context(), ce.Value.(*check.Program), `data.ruralz.m[regex.match("a+0", "a")]`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for of, p := range q.patterns.rego {
		got = append(got, string(of.kind)+of.with+" "+of.text)
		b := newBudget(q.patterns)
		if b.pattern(of, nil) != p || maxSteps-b.left > 1 {
			t.Errorf("%s takes %d steps, want one to find it", of.text, maxSteps-b.left)
		}
	}
	slices.Sort(got)
	want := []string{"g/ a*5", "r a+0", "r a+1", "r a+2", "r a+3", "r a+4", "r a+7", "r a+8", "t{} a{b+}6"}
	if !slices.Equal(got, want) {
		t.Errorf("compiled %q, want %q", got, want)
	}
}

// TestPatternsOfALargeRego checks that the patterns that stand in a Rego take only so many
// steps before the first request, and that an evaluation compiles another one when it needs it.
func TestPatternsOfALargeRego(t *testing.T) {
	var rules strings.Builder
	for i := range 100 {
		_, _ = fmt.Fprintf(&rules, "r%d if regex.match(`(?:abcdefghijklmnop){1000}%d`, input.request.path)\n", i, i)
	}
	f := build(t, Factory{}, env(t, "package ruralz\nallow if not r99\n"+rules.String(), nil, headersOnly, nil))
	if n := len(f.query.patterns.rego); n < 10 || n > 50 {
		t.Errorf("%d of 100 large patterns are compiled with the Policy, want some 25", n)
	}
	if res := f.Handle(t.Context(), phase.OnRequestHeaders, exchange(vars(t), nil)); res.Outcome != filter.Continue {
		t.Errorf("%+v, want an allow", res)
	}
}

// TestFirstRequestDecides checks that the first request of a Policy decides, however many
// steps it takes to compile the patterns that stand in its Rego.
func TestFirstRequestDecides(t *testing.T) {
	var rules strings.Builder
	for i := range 60 {
		_, _ = fmt.Fprintf(&rules, "\tnot regex.match(`^[\\pL\\pN _-]{1,64}%d$`, input.request.body)\n", i)
	}
	if res := decide(t, "allow if {\n"+rules.String()+"}", `"a name"`); res.Outcome != filter.Continue {
		t.Errorf("%+v, want an allow", res)
	}
}
