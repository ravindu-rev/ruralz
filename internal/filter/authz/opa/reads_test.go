// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/authz/opa/check"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// pick returns one of the texts.
func pick(r *rand.Rand, texts ...string) string { return texts[r.IntN(len(texts))] }

// randomJSON returns a JSON value of few names, texts and numbers, so that two of them
// have some in common.
func randomJSON(r *rand.Rand, deep int) string {
	kind := r.IntN(6)
	if deep == 0 || kind < 2 {
		return pick(r, `"a"`, `"b"`, `"request"`, "1", "2", "2.0", "true", "false", "null", "[]", "{}")
	}
	parts := make([]string, r.IntN(4))
	for i := range parts {
		parts[i] = randomJSON(r, deep-1)
		if kind > 2 {
			parts[i] = `"` + string(rune('a'+i)) + `":` + parts[i]
		}
	}
	if kind > 2 {
		return "{" + strings.Join(parts, ",") + "}"
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// randomRef returns a reference into the input: to a member of it by names, with a key
// that is computed on the way, or to all of it.
func randomRef(r *rand.Rand) string {
	if r.IntN(12) == 0 {
		return "input"
	}
	ref := "input." + pick(r, "request.body", "request.body", "request.body", "auth.claims", "auth.claims", "request.headers", "request.query",
		"request.pathParams", "request", "consumer", "source", "auth", "route.labels", "other")
	for range r.IntN(4) {
		ref += pick(r, ".a", ".a", ".b", ".b", ".c", `["x-tenant"]`, ".tier", ".tags", "[0]", "[_]", "[key]", "[input.request.body.a]")
	}
	return ref
}

// randomTarget returns a member of the input that the with keyword replaces.
func randomTarget(r *rand.Rand) string {
	return "input." + pick(r, "request.body", "request.body.a", "request.body.a.b", "request", "auth.claims.a", "consumer", "other.a")
}

// randomCondition returns a condition of a rule on what a reference refers to.
func randomCondition(r *rand.Rand) string {
	ref, value := randomRef(r), randomJSON(r, 2)
	return pick(r,
		ref, "not "+ref, ref+" == "+value, ref+" != "+value, ref+" == "+randomRef(r), "count("+ref+") > "+pick(r, "0", "1", "2"),
		"x := "+ref+"\n\tx.a == "+value, "some x in "+ref+"\n\tx == "+value, "some k, x in "+ref+"\n\tk == x",
		"every x in "+ref+" { x != "+value+" }", "is_"+pick(r, "object", "array", "string", "null", "number")+"("+ref+")",
		"object.get("+ref+`, "a", 0) == `+value, "object.get("+ref+`, ["a", "b"], 0) != `+value,
		"walk("+ref+", [path, x])\n\tcount(path) > 1\n\tx == "+value, "{x | x := "+ref+"[_]} == {"+value+"}",
		"[k | some k, _ in "+ref+`] != ["a"]`, "json.marshal("+ref+") != "+strconv.Quote(value), `sprintf("%v", [`+ref+`]) != "1"`,
		"same("+ref+", "+randomRef(r)+")", "part == "+value, "parts["+ref+"]", ref+" with "+randomTarget(r)+" as "+value,
		"part.a with "+randomTarget(r)+" as "+randomRef(r), "x := "+ref+` with input as {"request": {"body": `+value+"}}\n\tx",
	)
}

// randomModule returns the text of a module with a few rules on parts of the input.
func randomModule(r *rand.Rand) string {
	var b strings.Builder
	b.WriteString("package ruralz\nsame(x, y) if x == y\nkey := " + pick(r, `"a"`, `"b"`, "0", "input.request.method") +
		"\npart := " + randomRef(r) + "\nparts contains " + randomRef(r) + "\n")
	if r.IntN(2) == 0 {
		b.WriteString("default allow := false\n")
	}
	for range 1 + r.IntN(2) {
		b.WriteString("allow if {\n")
		for range 1 + r.IntN(2) {
			b.WriteString("\t" + randomCondition(r) + "\n")
		}
		b.WriteString("}\n")
	}
	if r.IntN(4) == 0 {
		b.WriteString("else := " + randomRef(r) + "\n")
	}
	return b.String()
}

// tree is a decoded JSON value as a request has it.
type tree struct{ value any }

func (v tree) IsNull() bool                          { return v.value == nil }
func (v tree) AppendBody(dst []byte) ([]byte, error) { return dst, nil }
func (v tree) Native() (any, error)                  { return v.value, nil }
func (v tree) Tree() any                             { return v.value }

// randomRequest returns the request v with random claims, a random query and a random
// body, and without a Consumer and auth at times.
func randomRequest(tb testing.TB, r *rand.Rand, v expr.Vars) *expr.Vars {
	tb.Helper()
	v.Request.Body = tree{decoded(tb, randomJSON(r, 3))}
	v.Request.SetRawQuery(pick(r, "", "a=1&b=a", "a=b"))
	v.Auth = &expr.Auth{Method: filter.MethodJWT, Claims: tree{decoded(tb, `{"a":`+randomJSON(r, 2)+`,"b":`+randomJSON(r, 2)+`}`)}}
	if r.IntN(4) == 0 {
		v.Consumer, v.Auth = nil, nil
	}
	return &v
}

// TestPartsDecideTheSame checks for random modules, queries and requests that the Rego
// decides over the part of the input that it reads as it does over all of it: it allows,
// denies or errs alike.
func TestPartsDecideTheSame(t *testing.T) {
	r := rand.New(rand.NewPCG(5, 6)) //nolint:gosec // G404: modules of a test from a fixed seed.
	engine, base := check.New(), *vars(t)
	compiled, parts, outcomes := 0, 0, map[filter.Outcome]int{}
	for range 1500 {
		cfg := &v1alpha1.AuthzOPAConfig{Module: randomModule(r), Query: pick(r, "data.ruralz.allow", "data.ruralz.allow", "data.ruralz.parts["+randomRef(r)+"]")}
		ce, fs, err := engine.Inline(t.Context(), cfg)
		if err != nil || len(fs) > 0 {
			continue // Rego that OPA's compiler refuses, such as a condition that no type meets.
		}
		compiled++
		f := build(t, Factory{}, filter.BuildEnv{Config: cfg, Engine: ce, Scope: phase.ScopeRoute, Phases: bodyOnly})
		all := *f
		all.query = &prepared{PreparedEvalQuery: f.query.PreparedEvalQuery, reads: expr.Whole()}
		if !f.query.reads.Has("no such member") {
			parts++
		}
		for range 5 {
			v := randomRequest(t, r, base)
			got, want := f.Handle(t.Context(), f.decide, exchange(v, nil)), all.Handle(t.Context(), f.decide, exchange(v, nil))
			if got.Outcome != want.Outcome || want.Err != nil && got.Err.Error() != want.Err.Error() {
				in, _ := expr.BaseJSON(v, true)
				t.Fatalf("over the part that it reads the Rego decides %+v, over all %+v:\n%s\n%s\nof %v", got, want, cfg.Module, cfg.Query, in)
			}
			outcomes[want.Outcome]++
		}
	}
	if compiled < 1000 || parts < 500 || outcomes[filter.Continue] < 100 || outcomes[filter.Respond] < 100 || outcomes[filter.CannotDecide] < 10 {
		t.Errorf("%d modules compiled, %d read a part of the input alone, and the outcomes are %v: too few to tell", compiled, parts, outcomes)
	}
}
