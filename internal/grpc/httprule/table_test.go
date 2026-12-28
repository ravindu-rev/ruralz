// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package httprule_test

import (
	"cmp"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
	"github.com/ravindu-rev/ruralz/internal/routematch"
)

// compileRules compiles a set with a service p.S that has the method M<i> for
// each rule i, and returns the bindings of all.
func compileRules(tb testing.TB, rules ...string) []*httprule.Binding {
	tb.Helper()
	var text strings.Builder
	text.WriteString(`syntax = "proto3"; package p; import "google/api/annotations.proto";
		message M { string a = 1; string b = 2; string c = 3; string d = 4; } service S {`)
	for i, rule := range rules {
		fmt.Fprintf(&text, "rpc M%d (M) returns (M) { option (google.api.http) = { %s }; }\n", i, rule)
	}
	text.WriteString("}")
	var bindings []*httprule.Binding
	for m := range descriptortest.Parse(tb, descriptortest.Text(text.String())).Methods() {
		more, err := httprule.Compile(m)
		if err != nil {
			tb.Fatal(err)
		}
		bindings = append(bindings, more...)
	}
	return bindings
}

// newTable is NewTable of rules that make a table.
func newTable(tb testing.TB, rules ...string) *httprule.Table {
	tb.Helper()
	table, err := httprule.NewTable(compileRules(tb, rules...))
	if err != nil {
		tb.Fatal(err)
	}
	return table
}

// find returns the answer of a table as text: the method and the number of
// the binding, or why there is none.
func find(t *httprule.Table, method, path string) string {
	b, answer := t.Find(method, path)
	switch answer {
	case httprule.Found:
		if b.Index() > 0 {
			return fmt.Sprintf("%s.%d", b.Method().Name(), b.Index())
		}
		return b.Method().Name()
	case httprule.NoPath:
		return "no path"
	case httprule.NoMethod:
		return "no method"
	default:
		return "?"
	}
}

func TestTableFindsTheMostSpecificTemplate(t *testing.T) {
	table := newTable(t,
		`get: "/v1/shelves"`,                                     // M0
		`get: "/v1/shelves/{a}"`,                                 // M1
		`get: "/v1/shelves/main"`,                                // M2
		`get: "/v1/{a=shelves/**}"`,                              // M3
		`get: "/v1/{a=**}"`,                                      // M4
		`get: "/v1/shelves/{a}/books/{b}"`,                       // M5
		`get: "/v1/shelves/main/{a=**}"`,                         // M6
		`get: "/v1/{a}/main/books"`,                              // M7
		`post: "/v1/shelves/{a}" body: "*"`,                      // M8
		`post: "/v1/{a=shelves/*}:move" body: "*"`,               // M9
		`custom { kind: "*" path: "/v1/shelves/{a}/any" }`,       // M10
		`custom { kind: "PURGE" path: "/v1/shelves/{a}/any" }`,   // M11
		`get: "/v1/a:b:c"`,                                       // M12
		`get: "/v1/{a}:c"`,                                       // M13
		`get: "/v1/a%3Ac"`,                                       // M14
		`get: "/" additional_bindings { get: "/v2/{a}/x/{b}" }`,  // M15
		`custom { kind: "*" path: "/v1/shelves/main/{a}/{b}" }`,  // M16
		`post: "/v1/shelves/{a}/{b}/{c}"`,                        // M17
		`get: "/v3/{a}/x" additional_bindings { get: "/v3/y" }`,  // M18
		`get: "/v3/{a=z/**}" additional_bindings { get: "/w" }`,  // M19
		`delete: "/v1/{a=shelves/**}:move"`,                      // M20
		`get: "/v4/{a=**}:sum" additional_bindings { get: "/q"}`, // M21
	)
	for _, tt := range []struct{ name, method, path, want string }{
		{"a literal", "GET", "/v1/shelves", "M0"},
		{"a variable", "GET", "/v1/shelves/7", "M1"},
		{"a literal before a variable", "GET", "/v1/shelves/main", "M2"},
		{"the rest after a longer literal", "GET", "/v1/shelves/7/x", "M3"},
		{"the rest after a shorter literal", "GET", "/v1/other/7/x", "M4"},
		{"no segment for the rest", "GET", "/v1", "M4"},
		{"a template that ends before one that goes on", "GET", "/v1/shelves/", "M3"},
		{"a variable, then a literal that fits further on", "GET", "/v1/shelves/7/books/9", "M5"},
		{"a literal goes first though a later one fits too", "GET", "/v1/shelves/main/books/9", "M16"},
		{"a literal before a variable to the left", "GET", "/v1/shelves/main/books", "M6"},
		{"a variable to the left", "GET", "/v1/racks/main/books", "M7"},
		{"another HTTP method on a template", "POST", "/v1/shelves/7", "M8"},
		{"another HTTP method on a less specific template", "POST", "/v1/shelves/main", "M8"},
		{"a method of any kind", "GET", "/v1/shelves/7/any", "M10"},
		{"a method of its own before any", "PURGE", "/v1/shelves/7/any", "M11"},
		{"any method of a more specific template", "POST", "/v1/shelves/main/x/y", "M16"},
		{"the method of a less specific template", "POST", "/v1/shelves/7/x/y", "M17"},
		{"a verb", "POST", "/v1/shelves/7:move", "M9"},
		{"a verb of another HTTP method", "GET", "/v1/shelves/7:move", "M1"},
		{"a verb of a longer path", "DELETE", "/v1/shelves/7/8:move", "M20"},
		{"a verb before a template without", "DELETE", "/v1/shelves/7:move", "M20"},
		{"a verb without an HTTP method", "PUT", "/v1/shelves/7:move", "no method"},
		{"a verb no template has", "GET", "/v1/shelves/7:fly", "M1"},
		{"a verb beside a literal with a colon", "GET", "/v1/a:b:c", "M12"},
		{"a verb after another literal", "GET", "/v1/a:x:c", "M13"},
		{"an escaped colon is no verb", "GET", "/v1/a%3Ac", "M14"},
		{"an escaped colon and a verb", "GET", "/v1/a%3Ac:c", "M13"},
		{"no verb after a trailing colon", "GET", "/v1/shelves/7:", "M1"},
		{"a colon in a segment before the last", "GET", "/v1/x:move/y", "M4"},
		{"no segment before a verb", "GET", "/v4:sum", "M21"},
		{"an empty segment before a verb", "GET", "/v4/:sum", "M21"},
		{"the root path", "GET", "/", "M15"},
		{"an additional binding", "GET", "/v2/7/x/8", "M15.1"},
		{"an empty segment for a variable", "GET", "/v2//x/8", "no path"},
		{"a trailing slash", "GET", "/v2/7/x/8/", "no path"},
		{"a longer path", "GET", "/v2/7/x/8/9", "no path"},
		{"a shorter path", "GET", "/v2/7/x", "no path"},
		{"an unknown path", "GET", "/v9", "no path"},
		{"another case", "GET", "/V3/y", "no path"},
		{"another case of the HTTP method", "get", "/v3/y", "no method"},
		{"an unknown HTTP method", "BREW", "/v1/shelves", "no method"},
		{"a wildcard for a word that is a literal elsewhere", "GET", "/v3/y/x", "M18"},
		{"a literal for a word that has a wildcard elsewhere", "GET", "/v3/y", "M18.1"},
		{"a wildcard for a word that goes on elsewhere", "GET", "/v3/z/x", "M19"},
		{"two slashes", "GET", "//", "no path"},
		{"empty segments for the rest", "GET", "/v1//x//", "M4"},
		{"an escape in a literal is another word", "GET", "/v1%2Fshelves", "no path"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if norm, err := routematch.NormalizePath(tt.path); err != nil || norm != tt.path {
				t.Fatalf("the path is not normal: %q, %v", norm, err)
			}
			if got := find(table, tt.method, tt.path); got != tt.want {
				t.Errorf("Find(%s %s) = %s, want %s", tt.method, tt.path, got, tt.want)
			}
		})
	}
}

// TestTableAnswersHEADByTheRulesOfGET proves that a HEAD finds the binding of
// the GET that it asks about, unless the template has one for HEAD.
func TestTableAnswersHEADByTheRulesOfGET(t *testing.T) {
	table := newTable(t,
		`get: "/v1/carts/{a}"`, // M0
		`custom { kind: "HEAD" path: "/v1/carts/main" } additional_bindings { get: "/v1/carts/main" }`, // M1
		`custom { kind: "*" path: "/v1/carts/any" } additional_bindings { get: "/v1/carts/any" }`,      // M2
		`post: "/v1/orders" body: "*" additional_bindings { get: "/v1/{a=**}" }`,                       // M3
		`post: "/v2/orders" body: "*"`,                                                       // M4
		`custom { kind: "*" path: "/v2/{a}/x" }`,                                             // M5
		`get: "/v3/{a}:sum" additional_bindings { custom { kind: "HEAD" path: "/v3/{a}" } }`, // M6
		`custom { kind: "HEAD" path: "/v4/{a=**}" } additional_bindings { get: "/v4/{a}" }`,  // M7
	)
	for _, tt := range []struct{ name, path, want string }{
		{"the rule of GET", "/v1/carts/7", "M0"},
		{"a rule of its own", "/v1/carts/main", "M1"},
		{"the rule of GET before one for every method", "/v1/carts/any", "M2.1"},
		{"the rule of GET behind a template for POST", "/v1/orders", "M3.1"},
		{"no rule of GET", "/v2/orders", "no method"},
		{"a rule for every method", "/v2/7/x", "M5"},
		{"the rule of GET with a verb", "/v3/7:sum", "M6"},
		{"a rule of its own without the verb", "/v3/7", "M6.1"},
		{"the rule of GET on a template before that of a rule of its own", "/v4/7", "M7.1"},
		{"a rule of its own for the rest", "/v4/7/8", "M7"},
		{"no path", "/v5", "no path"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := find(table, "HEAD", tt.path); got != tt.want {
				t.Errorf("Find(HEAD %s) = %s, want %s", tt.path, got, tt.want)
			}
		})
	}
	if got := find(table, "GET", "/v3/7"); got != "no method" {
		t.Errorf("a GET finds %s, want none by a rule for HEAD", got)
	}
	// A table without a rule for GET has none for HEAD.
	if got := find(newTable(t, `post: "/v1"`), "HEAD", "/v1"); got != "no method" {
		t.Errorf("a HEAD finds %s, want none", got)
	}
}

func TestTableOfNothing(t *testing.T) {
	table, err := httprule.NewTable(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/", "/v1", "/v1:x"} {
		if got := find(table, "GET", path); got != "no path" {
			t.Errorf("Find(GET %s) = %s, want no path", path, got)
		}
	}
}

func TestTableRefusesEqualTemplates(t *testing.T) {
	for _, tt := range []struct {
		name  string
		rules []string
		want  string
	}{
		{
			"the same template",
			[]string{`get: "/v1/x"`, `get: "/v1/x"`},
			`the google.api.http rule of method "p.S.M1" has the path template "/v1/x" for GET, which matches the same paths as "/v1/x" in the google.api.http rule of method "p.S.M0"`,
		},
		{
			"other variables",
			[]string{`get: "/v1/{a}/x/{b=**}"`, `post: "/v1/x"`, `get: "/v1/{b=*/x/**}"`},
			`method "p.S.M2" has the path template "/v1/{b=*/x/**}" for GET, which matches the same paths as "/v1/{a}/x/{b=**}" in the google.api.http rule of method "p.S.M0"`,
		},
		{
			"other escapes",
			[]string{`get: "/v1/%7ea/{a}:%7e"`, `get: "/v1/~a/*:~"`},
			`which matches the same paths as "/v1/%7ea/{a}:%7e"`,
		},
		{
			"an additional binding of another method",
			[]string{`get: "/v1/x" additional_bindings { put: "/v1/{a}" }`, `put: "/v1/{b}"`},
			`in entry 1 of the additional_bindings of method "p.S.M0"`,
		},
		{
			"two bindings of one method",
			[]string{`get: "/v1/x" additional_bindings { get: "/v1/x" }`},
			`entry 1 of the additional_bindings of method "p.S.M0" has the path template "/v1/x" for GET, which matches the same paths as "/v1/x" in the google.api.http rule of method "p.S.M0"`,
		},
		{
			"every method",
			[]string{`custom { kind: "*" path: "/{a}" }`, `custom { kind: "*" path: "/{b}" }`},
			`has the path template "/{b}" for every HTTP method, which matches the same paths as "/{a}"`,
		},
		{
			"the root path",
			[]string{`get: "/"`, `get: "/"`},
			`has the path template "/" for GET`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			table, err := httprule.NewTable(compileRules(t, tt.rules...))
			var e *httprule.Error
			if !errors.As(err, &e) || table != nil {
				t.Fatalf("NewTable = %v, %v, want an *Error", table, err)
			}
			if code, _ := errcode.CodeOf(err); code != descriptor.CodeUnusable {
				t.Errorf("the code is %q, want %q", code, descriptor.CodeUnusable)
			}
			if !strings.Contains(e.Msg, tt.want) || e.Method == "" || e.Hint == "" {
				t.Errorf("NewTable says %q of method %q with the hint %q, want %q", e.Msg, e.Method, e.Hint, tt.want)
			}
		})
	}
}

// entry is a template of the slow matcher below.
type entry struct {
	binding  *httprule.Binding
	segments []httprule.Segment
}

// slowMatch reports whether the template of e matches path, by the words of
// the specification: every segment in turn, "**" taking what is left.
func (e entry) slowMatch(path string) bool {
	if verb := e.binding.Template().Verb(); verb != "" {
		rest, ok := strings.CutSuffix(path, ":"+verb)
		if !ok {
			return false
		}
		path = rest
	}
	var parts []string
	if path != "/" {
		parts = strings.Split(path, "/")[1:]
	}
	for i, s := range e.segments {
		switch {
		case s.Kind == httprule.Rest:
			return true
		case i >= len(parts), s.Kind == httprule.One && parts[i] == "", s.Kind == httprule.Literal && parts[i] != s.Text:
			return false
		}
	}
	return len(e.segments) == len(parts)
}

// compareEntries is the order of overlapping templates in the words of Table.
func compareEntries(x, y entry) int {
	if a, b := x.binding.Template().Verb() != "", y.binding.Template().Verb() != ""; a != b {
		if a {
			return -1
		}
		return 1
	}
	for i := range min(len(x.segments), len(y.segments)) {
		if c := cmp.Compare(x.segments[i].Kind, y.segments[i].Kind); c != 0 {
			return c
		}
	}
	return cmp.Compare(len(x.segments), len(y.segments))
}

// slowFind finds the binding of a request by trying every template.
func slowFind(entries []entry, method, path string) (*httprule.Binding, httprule.Answer) {
	var matches []entry
	for _, e := range entries {
		if e.slowMatch(path) {
			matches = append(matches, e)
		}
	}
	if len(matches) == 0 {
		return nil, httprule.NoPath
	}
	slices.SortStableFunc(matches, compareEntries)
	kinds := []string{method, httprule.AnyMethod}
	if method == "HEAD" {
		kinds = []string{"HEAD", "GET", httprule.AnyMethod}
	}
	for len(matches) > 0 {
		// The binding of the method itself goes first on one template.
		n := 1
		for n < len(matches) && compareEntries(matches[0], matches[n]) == 0 {
			n++
		}
		for _, kind := range kinds {
			for _, e := range matches[:n] {
				if e.binding.HTTPMethod() == kind {
					return e.binding, httprule.Found
				}
			}
		}
		matches = matches[n:]
	}
	return nil, httprule.NoMethod
}

// TestTableAgreesWithTryingEveryTemplate compares tables of many random
// templates over a few words, which overlap in every way, with a matcher that
// tries them one by one.
func TestTableAgreesWithTryingEveryTemplate(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // G404: the test wants the same templates each time.
	words := []string{"a", "b", "c"}
	pick := func(from []string) string { return from[random.IntN(len(from))] }
	found := 0
	for round := range 60 {
		var rules []string
		seen := map[string]bool{}
		for range 1 + random.IntN(40) {
			var template strings.Builder
			for i := range 1 + random.IntN(5) {
				switch n := random.IntN(10); {
				case n < 5:
					template.WriteString("/" + pick(words))
				case n < 9:
					template.WriteString("/*")
				case i > 0 || n == 9:
					template.WriteString("/**")
				}
				if strings.HasSuffix(template.String(), "**") {
					break
				}
			}
			if random.IntN(4) == 0 {
				template.WriteString(":" + pick(words))
			}
			kind := pick([]string{"GET", "POST", "HEAD", "*"})
			if key := kind + template.String(); !seen[key] {
				seen[key] = true
				rules = append(rules, fmt.Sprintf(`custom { kind: %q path: %q }`, kind, template.String()))
			}
		}
		bindings := compileRules(t, rules...)
		table, err := httprule.NewTable(bindings)
		if err != nil {
			t.Fatal(err)
		}
		entries := make([]entry, len(bindings))
		for i, b := range bindings {
			entries[i] = entry{binding: b, segments: b.Template().Segments()}
		}
		for range 400 {
			var path strings.Builder
			for range random.IntN(6) {
				path.WriteString("/" + pick([]string{"a", "b", "c", "x", "", "a:b"}))
			}
			if path.Len() == 0 {
				path.WriteString("/")
			}
			if random.IntN(3) == 0 {
				path.WriteString(":" + pick(append(words, "x", "")))
			}
			method := pick([]string{"GET", "POST", "PUT", "HEAD"})
			got, answer := table.Find(method, path.String())
			want, wantAnswer := slowFind(entries, method, path.String())
			if got != want || answer != wantAnswer {
				t.Fatalf("round %d: Find(%s %s) = %v, %d, want %v, %d, of the rules\n%s",
					round, method, path.String(), name(got), answer, name(want), wantAnswer, strings.Join(rules, "\n"))
			}
			if got != nil {
				found++
			}
		}
	}
	if found < 5000 {
		t.Errorf("only %d requests had a binding, which shows little", found)
	}
}

// name returns the template of b.
func name(b *httprule.Binding) string {
	if b == nil {
		return "none"
	}
	return b.HTTPMethod() + " " + b.Template().String()
}

// mixes returns a rule for every template of n segments that are each the
// literal x or a wildcard: one path matches them all.
func mixes(n int) []string {
	rules := make([]string, 1<<n)
	for i := range rules {
		var template strings.Builder
		for bit := range n {
			if i>>bit&1 == 0 {
				template.WriteString("/x")
			} else {
				template.WriteString("/*")
			}
		}
		rules[i] = fmt.Sprintf(`get: %q`, template.String())
	}
	return rules
}

// TestTableGrowsWithItsRules builds tables of templates that overlap much.
// Whatever they are, a table has a node, a literal and a binding for each of
// their segments at the most.
func TestTableGrowsWithItsRules(t *testing.T) {
	many := func(n int, rule func(i int) string) []string {
		rules := make([]string, n)
		for i := range rules {
			rules[i] = rule(i)
		}
		return rules
	}
	for _, tt := range []struct {
		name  string
		rules []string
	}{
		{"nothing in common", many(2000, func(i int) string { return fmt.Sprintf(`get: "/v%d/x/{a}"`, i) })},
		{"one collection", many(2000, func(i int) string { return fmt.Sprintf(`get: "/v1/projects/{a}/things%d/{b}"`, i) })},
		{"literals before and after a variable", many(2000, func(i int) string {
			if i%2 == 0 {
				return fmt.Sprintf(`get: "/v1/x%d/{a}"`, i)
			}
			return fmt.Sprintf(`get: "/v1/{b}/x%d"`, i)
		})},
		{"a literal somewhere among variables", many(600, func(i int) string {
			segments := slices.Repeat([]string{"*"}, 24)
			segments[i%24] = fmt.Sprintf("w%d", i/24)
			return fmt.Sprintf(`get: "/%s"`, strings.Join(segments, "/"))
		})},
		{"a catch-all beside many", append(many(2000, func(i int) string { return fmt.Sprintf(`get: "/v1/x%d/{a}/y"`, i) }), `get: "/{a=**}"`, `post: "/{a=**}"`, `put: "/{a=**}"`)},
		{"a path of catch-alls", many(64, func(i int) string { return fmt.Sprintf(`get: "%s/{a=**}"`, strings.Repeat("/x", i)) })},
		{"many HTTP methods", many(2000, func(i int) string { return fmt.Sprintf(`custom { kind: "M%d" path: "/x" }`, i) })},
		{"many verbs", many(2000, func(i int) string { return fmt.Sprintf(`post: "/x:v%d"`, i) })},
		{"every mix of literals and wildcards", mixes(5)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bindings := compileRules(t, tt.rules...)
			segments := 0
			for _, b := range bindings {
				segments += 1 + len(b.Template().Segments())
			}
			var table *httprule.Table
			var err error
			allocated := descriptortest.Allocated(func() { table, err = httprule.NewTable(bindings) })
			if err != nil {
				t.Fatal(err)
			}
			if got := table.Entries(); got > 3*segments+2 {
				t.Errorf("the table has %d entries for %d segments", got, segments)
			}
			if limit := int64(4<<10 + 512*segments); allocated > limit {
				t.Errorf("NewTable allocates %d bytes for %d segments, more than %d", allocated, segments, limit)
			}
			for _, b := range bindings {
				path := strings.NewReplacer("**", "q/q", "*", "q").Replace(render(b.Template()))
				path, _, _ = strings.Cut(path, " ")
				if verb := b.Template().Verb(); verb != "" {
					path += ":" + verb
				}
				got, answer := table.Find(b.HTTPMethod(), path)
				if answer != httprule.Found || (got != b && b.Template().Segments()[len(b.Template().Segments())-1].Kind != httprule.Rest) {
					t.Fatalf("Find(%s %s) = %s, want %s", b.HTTPMethod(), path, name(got), name(b))
				}
			}
		})
	}
}

func TestTableRefusesTemplatesThatOverlapTooMuch(t *testing.T) {
	if got := len(mixes(5)); got != httprule.MaxOverlap {
		t.Fatalf("%d templates match one path, want %d", got, httprule.MaxOverlap)
	}
	for _, rules := range [][]string{
		mixes(6),
		// The same under a verb and below other segments.
		func() []string {
			rules := mixes(6)
			for i := range rules {
				rules[i] = strings.Replace(strings.TrimSuffix(rules[i], `"`), `"`, `"/v1/{a}`, 1) + `/z:sum"`
			}
			return rules
		}(),
	} {
		table, err := httprule.NewTable(compileRules(t, rules...))
		var e *httprule.Error
		if !errors.As(err, &e) || table != nil || !strings.Contains(e.Msg, "overlap in too many ways") || e.Hint == "" {
			t.Errorf("NewTable of %d templates that match one path = %v, %v, want an error", len(rules), table, err)
		}
	}
}

func TestTableRefusesTooManySegments(t *testing.T) {
	// 512 segments in each of 513 templates are one template over the bound.
	segments := strings.Repeat("/x", 507)
	rules := make([]string, 513)
	for i := range rules {
		rules[i] = fmt.Sprintf(`get: "%s/%d"`, segments, i)
	}
	_, err := httprule.NewTable(compileRules(t, rules...))
	if err != nil {
		t.Fatalf("NewTable of %d segments: %v", 513*509, err)
	}
	for i := range rules {
		rules[i] = fmt.Sprintf(`get: "%s/%d/x/x/x"`, segments, i)
	}
	_, err = httprule.NewTable(compileRules(t, rules...))
	var e *httprule.Error
	if !errors.As(err, &e) || !strings.Contains(e.Msg, "have more than 262144 path segments") {
		t.Errorf("NewTable of %d segments: %v, want an error about them", 513*512, err)
	}
}

func TestFindAllocatesNothing(t *testing.T) {
	table := newTable(t, `get: "/v1/shelves/{a}/books/{b}"`, `get: "/v1/{a=**}:sum"`, `get: "/v1/{a=**}"`)
	if n := testing.AllocsPerRun(100, func() {
		for _, path := range []string{"/v1/shelves/7/books/8", "/v1/x/y:sum", "/v1/x/y", "/none"} {
			table.Find("GET", path)
		}
	}); n != 0 {
		t.Errorf("Find allocates %v times", n)
	}
}

// BenchmarkFind looks up one path among few rules and among many, which takes
// the same time.
func BenchmarkFind(b *testing.B) {
	for _, n := range []int{10, 100, 1000, 10000} {
		rules := make([]string, n)
		for i := range rules {
			rules[i] = fmt.Sprintf(`get: "/v1/projects/{a}/things%d/{b}"`, i)
		}
		table := newTable(b, rules...)
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			for b.Loop() {
				if _, answer := table.Find("GET", "/v1/projects/shop/things7/42"); answer != httprule.Found {
					b.Fatal("no binding")
				}
			}
		})
	}
}
