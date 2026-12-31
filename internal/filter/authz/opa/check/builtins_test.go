// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package check

import (
	"slices"
	"strings"
	"testing"

	"github.com/open-policy-agent/opa/v1/ast"
)

// TestCountedBuiltins checks that each Allowed built-in is either one whose work a Node
// counts or one of constant, and that no Rego can write the name that a Program has for one
// of them.
func TestCountedBuiltins(t *testing.T) {
	counted, allowed := Counted(), Allowed()
	for _, name := range allowed {
		if _, ok := counted[name]; ok == slices.Contains(constant(), name) {
			t.Errorf("%s is counted: %t, want one of the two", name, ok)
		}
	}
	if n := len(counted) + len(constant()); n != len(allowed) {
		t.Errorf("%d built-ins are counted or constant, want the %d allowed", n, len(allowed))
	}
	for name, decl := range counted {
		if ref, err := ast.ParseRef(decl.Name); err == nil {
			t.Errorf("Rego reads the name for %s as %v", name, ref)
		}
		if _, ok := ast.BuiltinMap[decl.Name]; ok {
			t.Errorf("OPA has a built-in of the name for %s", name)
		}
	}
}

// calls returns the names of the built-ins that Rego names in x, those of Counted as it
// writes them and those for a Program.
func calls(x any) (written, counts []string) {
	counted := Counted()
	ast.WalkRefs(x, func(ref ast.Ref) bool {
		name := ref.String()
		if _, ok := counted[name]; ok {
			written = append(written, name)
		}
		if strings.HasPrefix(name, "ruralz:") {
			counts = append(counts, name)
		}
		return false
	})
	return written, counts
}

// TestEachCallCounts checks that a compiled module and a compiled query name the built-ins
// that count, wherever a call or a name of one may stand.
func TestEachCallCounts(t *testing.T) {
	for name, module := range map[string]string{
		"in a condition":           "allow if count([1])",
		"in an argument":           "allow if sum([count([1])])",
		"negated":                  "allow if not count([1]) == 2",
		"in the value of a rule":   "allow := count([1])",
		"in the name of a rule":    "allow if m[1]\nm[count([1])] := 2",
		"in a set of a rule":       "allow if s[1]\ns contains count([1])",
		"in an else":               "allow if false else := count([1])",
		"in a function":            "allow if f([1])\nf(x) := count(x)",
		"in the pattern of a rule": "allow if f([1])\nf([x]) := y if y := count([x])",
		"in an array":              "allow := [count([1])]",
		"in an object":             "allow := {count([1]): max([1])}",
		"in an array rule":         "allow := [x | x := count([1])]",
		"in a set rule":            "allow := {x | x := count([1])}",
		"in an object rule":        "allow := {x: y | x := count([1]); y := max([1])}",
		"in one within another":    "allow := [x | x := {y | y := count([1])}]",
		"in every":                 "allow if every x in [1] { count([x]) }",
		"in the domain of every":   "allow if every x in numbers.range(1, 2) { x > 0 }",
		"in some":                  "allow if { some x in numbers.range(1, 2); x > 0 }",
		"in a reference":           "allow := [1, 2][count([1])]",
		"in a text":                `allow := $"{count([1])}"`,
		"as a sign":                "allow := 3 - 2",
		"as in":                    "allow if 1 in [1]",
		"with a dot":               `allow := json.unmarshal("1")`,
		"in an input":              `allow if input.a with input.a as upper("a")`,
		"with a function for it":   "allow if count([1]) == 7 with count as f\nf(x) := 7",
		"with a value for it":      "allow if count([1]) == 7 with count as 7",
		"in place of a function":   "allow if f([1]) with f as count\nf(x) := 7",
		"in place of another one":  "allow if sum([1]) with sum as count",
	} {
		t.Run(name, func(t *testing.T) {
			ce, fs, err := New().Inline(t.Context(), opaConfig("package ruralz\n"+module, nil))
			if err != nil || len(fs) > 0 {
				t.Fatalf("Inline: %+v, %v", fs, err)
			}
			var written, counts []string
			for _, m := range ce.Value.(*Program).Compiler.Modules {
				written, counts = calls(m)
			}
			if len(written) > 0 || len(counts) == 0 {
				t.Errorf("the module names %v and %v, want each built-in to count", written, counts)
			}
		})
	}
	ce, _, err := New().Inline(t.Context(), opaConfig("package ruralz\nallow := [1, 2]", nil))
	if err != nil {
		t.Fatal(err)
	}
	q, err := ce.Value.(*Program).Query("data.ruralz.allow[count(numbers.range(1, 1))]")
	if err != nil {
		t.Fatal(err)
	}
	if written, counts := calls(q.Body); len(written) > 0 || len(counts) != 2 {
		t.Errorf("the query names %v and %v, want both built-ins to count", written, counts)
	}
}

// TestNamesInMessages checks that a message about a call names the built-in as Rego does.
func TestNamesInMessages(t *testing.T) {
	for _, tt := range []struct{ call, want string }{
		{"count(1, 2, 3)", "count: arity mismatch"},
		{"json.marshal()", "json.marshal: arity mismatch"},
		{"upper(1)", "upper: invalid argument"},
		{"1 + \"a\"", "plus: invalid argument"},
		{"numbers.ranges(1, 2)", "undefined function numbers.ranges"},
	} {
		_, fs, err := New().Inline(t.Context(), opaConfig("package ruralz\nallow := "+tt.call, nil))
		if err != nil || len(fs) == 0 || !strings.Contains(fs[0].Message, tt.want) {
			t.Errorf("%s: %+v, %v, want %q", tt.call, fs, err, tt.want)
		}
		for _, f := range fs {
			if strings.Contains(f.Message, "ruralz:") {
				t.Errorf("%s: %q has a name that nobody writes", tt.call, f.Message)
			}
		}
	}
}
