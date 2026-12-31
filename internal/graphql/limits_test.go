// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgraph"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// nested returns a document whose deepest field lies depth levels deep.
func nested(depth int) string {
	return strings.Repeat("{a", depth) + strings.Repeat("}", depth)
}

// TestLimitsOf: each field of a validation.graphql config sets the limit it
// names and no other, zero and false among the values, and one that is left out
// has its default, as all have without a config.
func TestLimitsOf(t *testing.T) {
	t.Parallel()
	n := func(v int32) *int32 { return &v }
	no := false
	set := func(change func(*Limits)) Limits {
		l := DefaultLimits()
		change(&l)
		return l
	}
	tests := []struct {
		name   string
		config *v1alpha1.ValidationGraphQLConfig
		want   Limits
	}{
		{"no config", nil, Limits{MaxDepth: 12, MaxAliases: 30, MaxFields: 1000, MaxComplexity: 5000, DefaultListSize: 10, Introspection: true}},
		{"nothing set", &v1alpha1.ValidationGraphQLConfig{}, DefaultLimits()},
		{"maxDepth", &v1alpha1.ValidationGraphQLConfig{MaxDepth: n(3)}, set(func(l *Limits) { l.MaxDepth = 3 })},
		{"maxAliases", &v1alpha1.ValidationGraphQLConfig{MaxAliases: n(0)}, set(func(l *Limits) { l.MaxAliases = 0 })},
		{"maxFields", &v1alpha1.ValidationGraphQLConfig{MaxFields: n(4)}, set(func(l *Limits) { l.MaxFields = 4 })},
		{"maxComplexity", &v1alpha1.ValidationGraphQLConfig{MaxComplexity: n(5)}, set(func(l *Limits) { l.MaxComplexity = 5 })},
		{"defaultListSize", &v1alpha1.ValidationGraphQLConfig{DefaultListSize: n(6)}, set(func(l *Limits) { l.DefaultListSize = 6 })},
		{"introspection", &v1alpha1.ValidationGraphQLConfig{Introspection: &no}, set(func(l *Limits) { l.Introspection = false })},
		{"fields that set no limit", &v1alpha1.ValidationGraphQLConfig{
			AutomaticPersistedQueries: &no, TrustedDocuments: &v1alpha1.PinnedContent{}, MaxSessionOperations: n(7), SessionOperationsPerSecond: n(8),
		}, DefaultLimits()},
	}
	for _, tt := range tests {
		if got := LimitsOf(tt.config); got != tt.want {
			t.Errorf("LimitsOf with %s = %+v, want %+v", tt.name, got, tt.want)
		}
	}
}

// TestLimitsAtTheirEdge checks each limit with an operation of exactly the
// limit, which runs, and one past it, which does not.
func TestLimitsAtTheirEdge(t *testing.T) {
	t.Parallel()
	limits := DefaultLimits()
	limits.MaxAliases = 3
	few := limits
	few.MaxFields = 5
	none := limits
	none.MaxAliases = 0
	closed := limits
	closed.Introspection = false
	tests := []struct {
		name     string
		limits   Limits
		document string
		refused  string // a text of the refusal, or empty
	}{
		{"depth at the limit", limits, nested(12), ""},
		{"depth past the limit", limits, nested(13), "13 levels deep, over the limit of 12"},
		{"depth at the limit through a fragment", limits, "{a{...F}} fragment F on T " + nested(11), ""},
		{"depth past the limit through a fragment", limits, "{a{...F}} fragment F on T " + nested(12), "13 levels deep"},
		{"aliases at the limit", limits, "{x:a y:a z:a}", ""},
		{"aliases past the limit", limits, "{x:a y:a z:a w:a}", "4 aliases, over the limit of 3"},
		{"aliases past the limit through a fragment", limits, "{...F a{...F}} fragment F on T{x:a y:a}", "4 aliases"},
		{"no alias where none is allowed", none, "{a}", ""},
		{"an alias where none is allowed", none, "{x:a}", "1 alias, over the limit of 0"},
		{"fields at the limit", few, "{a b c d e}", ""},
		{"fields past the limit", few, "{a b c d e f}", "6 fields, over the limit of 5"},
		{"fields past the limit through a fragment", few, "{...F a{...F}} fragment F on T{a b c}", "7 fields"},
		{"introspection where it is on", limits, "{__schema{types{name}}}", ""},
		{"levels below __schema", limits, "{__schema" + nested(50) + "}", ""},
		{"levels below __type through a fragment", limits, `{__type(name:"A"){...F}} fragment F on __Type ` + nested(50), ""},
		{"__schema at the depth limit", limits, strings.Repeat("{a", 11) + "{__schema{a{b}}}" + strings.Repeat("}", 11), ""},
		{"__schema past the depth limit", limits, strings.Repeat("{a", 12) + "{__schema{a{b}}}" + strings.Repeat("}", 12), "13 levels deep, over the limit of 12"},
		{"depth past the limit beside __schema", limits, "{__schema" + nested(50) + " ...F} fragment F on Query " + nested(13), "13 levels deep"},
		{"aliases past the limit below __schema", limits, "{__schema{x:a y:a z:a w:a}}", "4 aliases, over the limit of 3"},
		{"fields at the limit below __schema", few, "{__schema{a b c d}}", ""},
		{"fields past the limit below __schema", few, "{__schema{a b c d e}}", "6 fields, over the limit of 5"},
		{"__schema where it is off", closed, "{__schema{types{name}}}", "introspection is off"},
		{"__type where it is off", closed, `{t:__type(name:"A"){name}}`, "introspection is off"},
		{"__typename where it is off", closed, "{__typename}", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			o := operationOf(t, tt.document, "")
			err := tt.limits.Check(o)
			if err == nil {
				err = tt.limits.CheckFields(o)
			}
			if tt.refused == "" {
				if err != nil {
					t.Errorf("%s is refused: %v", tt.document, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("%s is not refused", tt.document)
			}
			wantRefusal(t, err, CodeRefused, tt.refused)
		})
	}
}

// TestIntrospectionOfClients checks the operation that the tools of clients send to
// read a schema, in its older and its newer form: it passes the default limits,
// though it nests its fields deeper than another operation may.
func TestIntrospectionOfClients(t *testing.T) {
	t.Parallel()
	for wrappers, levels := range map[int]string{7: "13 levels deep", 9: "15 levels deep"} {
		check := func(document string) error {
			o := operationOf(t, document, "")
			if err := DefaultLimits().Check(o); err != nil {
				return err
			}
			return DefaultLimits().CheckFields(o)
		}
		document := mockgraph.Introspection(wrappers)
		if err := check(document); err != nil {
			t.Errorf("the introspection of %d wrappers is refused: %v", wrappers, err)
		}
		wantRefusal(t, check(strings.Replace(document, "__schema", "schema", 1)), CodeRefused, levels)
	}
}

// TestIntrospectionLists checks how deep the fields nest below __schema and __type that
// lead from a type to others: two deep, whatever the limits of the Route are, and as
// deep as they like elsewhere, where they are fields of the client's own schema.
func TestIntrospectionLists(t *testing.T) {
	t.Parallel()
	open := Limits{MaxDepth: MaxCount, MaxAliases: MaxCount, MaxFields: MaxCount, Introspection: true}
	// column is where the field stands that lies in two others, or 0 without one.
	check := func(t *testing.T, document string, column int) {
		t.Helper()
		for _, l := range []Limits{open, DefaultLimits()} {
			err := l.Check(operationOf(t, document, ""))
			if column == 0 {
				if err != nil {
					t.Errorf("%s is refused: %v", document, err)
				}
				continue
			}
			var e *Error
			if !errors.As(err, &e) {
				t.Errorf("%s is not refused", document)
				continue
			}
			wantRefusal(t, err, CodeRefused, "the operation nests fields, inputFields, interfaces and possibleTypes below __schema or __type 3 deep, over the limit of 2")
			if at := (syntax.Position{Line: 1, Column: column}); e.Position != at || e.Limit != "" || e.Hint() != "" {
				t.Errorf("the refusal of %s is about %v and the limit %q, want %v and none", document, e.Position, e.Limit, at)
			}
		}
	}
	t.Run("each in each", func(t *testing.T) {
		t.Parallel()
		ways := [][2]string{{"fields{type{", "}}"}, {"inputFields{type{", "}}"}, {"interfaces{", "}"}, {"possibleTypes{", "}"}}
		for _, a := range ways {
			for _, b := range ways {
				start, end := `{__type(name:"A"){`+a[0]+b[0], b[1]+a[1]+"}}"
				check(t, start+"name"+end, 0)
				for _, c := range ways {
					check(t, start+c[0]+"name"+c[1]+end, len(start)+1)
				}
			}
		}
	})
	for _, tt := range []struct {
		name     string
		document string // with @ before the field that is refused
	}{
		{"beside each other", "{__schema{types{fields{type{fields{name}interfaces{name}possibleTypes{name}}}inputFields{name}interfaces{interfaces{name}}}}}"},
		{"the fields between them", "{__schema{directives{args{type{ofType{fields{args{type{enumValues{name}inputFields{type{ofType{name}}}}}}}}}}}}"},
		{"in two fields that read the schema", `{a:__type(name:"A"){fields{type{fields{name}}}}b:__type(name:"B"){interfaces{interfaces{name}}}}`},
		{"in the second of these", `{a:__type(name:"A"){fields{name}}b:__type(name:"B"){interfaces{interfaces{@interfaces{name}}}}}`},
		{"by a fragment in a fragment", "{__schema{types{...A}}}fragment A on __Type{fields{type{...B}}}fragment B on __Type{fields{type{...C}}}fragment C on __Type{@interfaces{name}}"},
		{"by a fragment that is not too deep elsewhere", `{...Q __type(name:"A"){fields{type{...F}}}}fragment Q on Query{__schema{types{...F}}}fragment F on __Type{fields{type{@interfaces{name}}}}`},
		{"by inline fragments", "{...on Query{__schema{types{...on __Type{fields{type{...{fields{type{...{@fields{name}}}}}}}}}}}}"},
		{"under other names", "{a:__schema{b:types{c:fields{d:type{e:fields{f:type{@g:fields{h:name}}}}}}}}"},
		{"other fields under these names", `{__type(name:"A"){fields:ofType{interfaces:ofType{possibleTypes:ofType{name}}}}}`},
		{"__schema below __type", `{__type(name:"A"){fields{type{fields{type{__schema{types{@fields{name}}}}}}}}}`},
		{"fields of another schema", "{fields{inputFields{interfaces{possibleTypes{fields{name}}}}}}"},
		{"a fragment there and below __type", `{fields{fields{...F}}__type(name:"A"){...F}}fragment F on T{fields{fields{name}}}`},
		{"a fragment there and too deep below __type", `{a{...F}__type(name:"A"){...F}}fragment F on T{fields{fields{@fields{name}}}}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			check(t, strings.Replace(tt.document, "@", "", 1), strings.Index(tt.document, "@")+1)
		})
	}
}

// TestCheckComplexity checks the limit of points at its edge.
func TestCheckComplexity(t *testing.T) {
	t.Parallel()
	l, o := DefaultLimits(), operationOf(t, "{a}", "")
	if err := l.CheckComplexity(o, 5000); err != nil {
		t.Errorf("5000 points are refused: %v", err)
	}
	err := l.CheckComplexity(o, 5001)
	if err == nil {
		t.Fatal("5001 points are not refused")
	}
	wantRefusal(t, err, CodeRefused, "5001 points, over the limit of 5000")
	wantRefusal(t, l.CheckComplexity(o, MaxCount), CodeRefused, "at least 2147483647 points")
	if e := (*Error)(nil); !errors.As(err, &e) || e.Limit != "maxComplexity" {
		t.Errorf("the refusal names %q, want maxComplexity", e.Limit)
	}
}

// TestCheckLeavesFieldsToPassThrough checks that Check, which both modes
// use, does not count fields.
func TestCheckLeavesFieldsToPassThrough(t *testing.T) {
	t.Parallel()
	l := DefaultLimits()
	l.MaxFields = 1
	o := operationOf(t, "{a b}", "")
	if err := l.Check(o); err != nil {
		t.Errorf("Check refuses two fields: %v", err)
	}
	if l.CheckFields(o) == nil {
		t.Error("CheckFields takes two fields with a limit of one")
	}
}

// TestLimitPositions checks the place a refusal is about, the first field that
// lies too deep or reads the schema and else the operation, and the field of
// the config that it names.
func TestLimitPositions(t *testing.T) {
	t.Parallel()
	limits := Limits{MaxDepth: 2, MaxAliases: 1, MaxFields: 6}
	tests := []struct {
		name     string
		document string
		at       syntax.Position
		limit    string
	}{
		{"depth", "{ a { b }\n  c { d { e } } }", syntax.Position{Line: 2, Column: 11}, "maxDepth"},
		{"depth in a fragment that fits elsewhere", "{ ...F\n  a { ...F } }\nfragment F on T { b { c } }", syntax.Position{Line: 3, Column: 23}, "maxDepth"},
		{"depth under an inline fragment", "{ a { ... on T { b {\n c } } } }", syntax.Position{Line: 2, Column: 2}, "maxDepth"},
		{"depth past a fragment that fits", "{ ...G a { b { c } } } fragment G on T { x { y } }", syntax.Position{Line: 1, Column: 16}, "maxDepth"},
		{"introspection", "{ a ...F }\nfragment F on Query { ...G __schema { a } } fragment G on T { b }", syntax.Position{Line: 2, Column: 28}, "introspection"},
		{"aliases", "\n query Q { x: a y: a }", syntax.Position{Line: 2, Column: 2}, "maxAliases"},
		{"fields", "# none\n{ a b c d e f g }", syntax.Position{Line: 2, Column: 1}, "maxFields"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			o := operationOf(t, tt.document, "")
			err := limits.Check(o)
			if err == nil {
				err = limits.CheckFields(o)
			}
			var e *Error
			if !errors.As(err, &e) {
				t.Fatalf("%s is not refused", tt.document)
			}
			if e.Position != tt.at || e.Limit != tt.limit {
				t.Errorf("the refusal is about %v and the limit %q, want %v and %q", e.Position, e.Limit, tt.at, tt.limit)
			}
		})
	}
}

// TestDepthBesideIntrospection checks that a refusal for the depth is about a field
// that has too many levels, and never about one below __schema or __type, which has
// none.
func TestDepthBesideIntrospection(t *testing.T) {
	t.Parallel()
	limits := DefaultLimits()
	limits.MaxDepth = 2
	for document, at := range map[string]syntax.Position{
		"{ __schema { a { b { c } } }\n  a { b { c } } }":                                       {Line: 2, Column: 11},
		"{ ...F }\nfragment F on Query { __type(name: \"A\") { a { b { c } } } a { b { c } } }": {Line: 2, Column: 67},
		"{ a { b {\n __schema { c } } } }":                                                      {Line: 2, Column: 2},
	} {
		var e *Error
		if err := limits.Check(operationOf(t, document, "")); !errors.As(err, &e) || e.Limit != "maxDepth" || e.Position != at {
			t.Errorf("Check(%s) = %v, want a refusal by maxDepth about %v", document, err, at)
		}
	}
}

// explosive returns a document of n fragments, each spread twice by the one
// before it and so 2^n times in all.
func explosive(n int) string {
	var b strings.Builder
	b.WriteString("{...F0}")
	for i := range n - 1 {
		fmt.Fprintf(&b, "fragment F%d on T{x:a{...F%d}y:a{...F%d}}", i, i+1, i+1)
	}
	fmt.Fprintf(&b, "fragment F%d on T{a}", n-1)
	return b.String()
}

// TestExplosiveDocuments checks documents that would take a checker which
// walks what they expand to longer than there is time: each is counted and
// refused.
func TestExplosiveDocuments(t *testing.T) {
	t.Parallel()
	limits := DefaultLimits()
	deep := DefaultLimits()
	deep.MaxDepth = 1 << 20
	many := func(n int, s string) string { return strings.Repeat(s, n) }
	tests := []struct {
		name     string
		document string
		limits   Limits
		refused  string
	}{
		{"fragments that double 600 times", explosive(600), limits, "600 levels deep"},
		{"fragments that double 600 times, however deep", explosive(600), deep, "at least 2147483647 aliases"},
		{"fragments that double 30 times", explosive(31), deep, "2147483646 aliases"},
		{"a fragment spread 3,000 times in one of 3,000", "{" + many(3000, "...F ") + "}fragment F on T{" + many(3000, "...G ") + "}fragment G on T{a b c d}", limits, "36000000 fields"},
		{"lists below __schema that double 600 times", strings.NewReplacer("{...F0}", "{__schema{...F0}}", ":a{", ":fields{").Replace(explosive(600)), limits, "599 deep, over the limit of 2"},
		{"a third list beside fragments that double", strings.Replace(explosive(600), "{...F0}", "{__schema{...F0 ...G}}fragment G on T{fields{fields{fields{a}}}}", 1), limits, "3 deep, over the limit of 2"},
		{"as many aliases as the token limit takes", "{" + many(4999, "x:a ") + "}", limits, "4999 aliases"},
		{"as many fields as the token limit takes", "{" + many(14998, "a ") + "}", limits, "14998 fields"},
		{"199 levels", nested(199), limits, "199 levels deep"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			o := operationOf(t, tt.document, "")
			err := tt.limits.Check(o)
			if err == nil {
				err = tt.limits.CheckFields(o)
			}
			if err == nil {
				t.Fatalf("the document is not refused; its size is %+v", o.Size)
			}
			wantRefusal(t, err, CodeRefused, tt.refused)
		})
	}
}

// TestExplosiveDocumentsThatDoNotParse checks the documents that end at a
// bound of the parser, before anything is counted.
func TestExplosiveDocumentsThatDoNotParse(t *testing.T) {
	t.Parallel()
	const million = 1_000_000
	tests := []struct{ name, document, refused string }{
		{"a million aliases", "{" + strings.Repeat("x:a ", million) + "}", "15000 tokens"},
		{"a million levels", strings.Repeat("{a", million), "200 levels"},
		{"a million lists", "{a(x:" + strings.Repeat("[", million), "200 levels"},
		{"a million list types", "query($x:" + strings.Repeat("[", million), "200 levels"},
		{"a million objects", "{a(x:" + strings.Repeat("{y:", million), "200 levels"},
		{"a million fragments", "{a}" + strings.Repeat("fragment F on T{a}", million), ""},
		{"a million characters that are no tokens", "{a}" + strings.Repeat(",", million) + "?", "starts no token"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := (&Request{Query: tt.document}).Operation()
			if err == nil {
				t.Fatal("the document is not refused")
			}
			wantRefusal(t, err, CodeRefused, tt.refused)
		})
	}
}

// TestDeepFragmentChain checks a chain of as many fragments as the token
// limit takes, each spreading the next: it is as deep as the chain is long
// and is refused at the limit, not walked to its end by every check.
func TestDeepFragmentChain(t *testing.T) {
	t.Parallel()
	const n = 1300
	var b strings.Builder
	b.WriteString("{...F0}")
	for i := range n {
		fmt.Fprintf(&b, "fragment F%d on T{a{...F%d}}", i, i+1)
	}
	fmt.Fprintf(&b, "fragment F%d on T{a}", n)
	o := operationOf(t, b.String(), "")
	if o.Size.Depth != n+1 || len(o.Fragments) != n+1 {
		t.Errorf("the chain has depth %d and %d fragments, want %d of both", o.Size.Depth, len(o.Fragments), n+1)
	}
	wantRefusal(t, DefaultLimits().Check(o), CodeRefused, "1301 levels deep")
}
