// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// entry returns the member of a trusted map for document.
func entry(document string) string {
	return string(appendJSON(append(appendJSON(nil, Hash(document)), ':'), document))
}

// TestParseTrusted checks the map that build tools write.
func TestParseTrusted(t *testing.T) {
	t.Parallel()
	const a, b = "query A {\n  a\n}\n", "mutation B { b(x: \"é\\n\") }"
	trusted, fs := ParseTrusted([]byte("{\n  " + entry(a) + ",\n  " + entry(b) + "\n}\n"))
	if fs != nil {
		t.Fatalf("ParseTrusted: %v", fs)
	}
	if trusted.Len() != 2 {
		t.Errorf("the map has %d documents, want 2", trusted.Len())
	}
	for _, want := range []string{a, b} {
		got, ok, err := trusted.Document(t.Context(), Hash(want))
		if !ok || err != nil || got != want {
			t.Errorf("Document(%s) = %q, %t, %v, want %q", Hash(want), got, ok, err, want)
		}
	}
	if _, ok, _ := trusted.Document(t.Context(), hashA); ok {
		t.Error("a document that the map does not hold is trusted")
	}
	if fs := refusedOf(t, trusted, DefaultLimits(), nil); fs != nil {
		t.Errorf("Check: %v", fs)
	}
	empty, fs := ParseTrusted([]byte("{}"))
	if fs != nil || empty.Len() != 0 {
		t.Errorf("an empty map: %v", fs)
	}
}

// TestParseTrustedFindings checks each way in which a map is none, with the
// place of the fault.
func TestParseTrustedFindings(t *testing.T) {
	t.Parallel()
	at := func(line, column int) syntax.Position { return syntax.Position{Line: line, Column: column} }
	tests := []struct {
		name string
		data string
		text string
		at   syntax.Position
	}{
		{"nothing", "", "not strict JSON", at(1, 1)},
		{"a list", "\n[]", "no JSON object", at(2, 1)},
		{"broken JSON", "{\n" + entry("{a}") + ",\n}", "not strict JSON", at(3, 1)},
		{"text after the map", "{}\n{}", "not strict JSON", at(2, 1)},
		{"a hash twice", "{" + entry("{a}") + ",\n" + entry("{a}") + "}", "duplicate", at(2, 1)},
		{"a name that is no hash", "{\n \"A\": \"{a}\"}", "not named by a lower-case hexadecimal SHA-256", at(2, 2)},
		{"a hash in capitals", "{\"" + strings.ToUpper(hashA) + "\":\"{a}\"}", "not named by a lower-case hexadecimal SHA-256", at(1, 2)},
		{"a hash with its algorithm", "{\"sha256:" + hashA + "\":\"{a}\"}", "not named by a lower-case hexadecimal SHA-256", at(1, 2)},
		{"a document that is a list", "{\"" + hashA + "\":[\"{a}\"]}", "is no document", at(1, 2)},
		{"the hash of another document", "{\"" + hashA + "\":\"{b}\"}", "not named by the SHA-256 of its document", at(1, 2)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			trusted, fs := ParseTrusted([]byte(tt.data))
			if trusted != nil || len(fs) != 1 {
				t.Fatalf("ParseTrusted = %v, %v, want one finding", trusted, fs)
			}
			f := fs[0]
			if f.Code != CodeConfig || !strings.Contains(f.Message, tt.text) || f.Position != tt.at {
				t.Errorf("the finding is %+v, want %s at %v with %q", f, CodeConfig, tt.at, tt.text)
			}
		})
	}
	_, fs := ParseTrusted([]byte("{\"A\":\"{a}\",\n\"" + hashA + "\":\"{b}\",\n" + entry("{c}") + "}"))
	if len(fs) != 2 {
		t.Errorf("a map with two wrong members has %d findings: %v", len(fs), fs)
	}
	if _, ok := errcode.Lookup(CodeConfig); !ok {
		t.Errorf("%s is not registered", CodeConfig)
	}
}

// refusedOf returns what is wrong with the documents of trusted for Routes
// with these runs, in their order.
func refusedOf(t *testing.T, trusted *Trusted, l Limits, runs ...func(*Operation) error) []*Refused {
	t.Helper()
	var all []*Refused
	for i := range trusted.Len() {
		no, err := trusted.Check(i, l, runs)
		if err != nil {
			t.Fatalf("Check of the document %d: %v", i, err)
		}
		if no != nil {
			all = append(all, no)
		}
	}
	return all
}

// TestTrustedCheck checks that validation refuses each document the limits
// of the Route would refuse at run time, in each operation it has.
func TestTrustedCheck(t *testing.T) {
	t.Parallel()
	limits := DefaultLimits()
	limits.Introspection = false
	limits.MaxFields = 20
	tests := []struct {
		name     string
		document string
		text     string
		// hint is the field that sets the limit, if one does.
		hint string
	}{
		{"depth at the limit", nested(12), "", ""},
		{"depth past the limit", nested(13), "a trusted document does not run: the operation nests its fields 13 levels deep, over the limit of 12 (at 1:26 of its text)", "maxDepth"},
		{"aliases past the limit", "{" + strings.Repeat("x:a ", 31) + "}", "31 aliases", "maxAliases"},
		{"introspection", "{__schema{types{name}}}", "introspection is off", "introspection"},
		{"fields past the limit", "{" + strings.Repeat("a ", 21) + "}", "21 fields", "maxFields"},
		{"past the limit in its second operation", "query A{a}query B" + nested(13), "13 levels deep", "maxDepth"},
		{"past the limit in a fragment two operations use", "query A{a}query B{...F}query C{a{...F}}fragment F on T" + nested(12), "13 levels deep", "maxDepth"},
		{"no GraphQL", "{a", " (at 1:3 of its text)", ""},
		{"no operation", "fragment F on T{a}", "a trusted document does not run: the document has no operation", ""},
		{"a missing fragment", "{...F}", "does not define", ""},
		{"tokens past the limit", "{" + strings.Repeat("a ", MaxTokens) + "}", "15000 tokens", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fs := refusedOf(t, trustedOf(t, "{ok}", tt.document), limits, nil)
			if tt.text == "" {
				if fs != nil {
					t.Errorf("Check: %v", fs)
				}
				return
			}
			if len(fs) != 1 || fs[0].Code != CodeConfig || !strings.Contains(fs[0].Message, tt.text) {
				t.Fatalf("Check = %+v, want one finding with %q", fs, tt.text)
			}
			if want := (syntax.Position{Line: 1, Column: len("{"+entry("{ok}")+",") + 1}); fs[0].Position != want {
				t.Errorf("the finding is at %v, want the document's place %v", fs[0].Position, want)
			}
			hint := ""
			if tt.hint != "" {
				hint = "config." + tt.hint + " of a validation.graphql Policy sets the limit"
			}
			if fs[0].Hint != hint {
				t.Errorf("the hint is %q, want %q", fs[0].Hint, hint)
			}
		})
	}
}

// TestTrustedCheckWithASupergraph checks that in federation mode each
// operation meets the caller's check and no field count.
func TestTrustedCheckWithASupergraph(t *testing.T) {
	t.Parallel()
	limits := DefaultLimits()
	limits.MaxFields = 1
	trusted := trustedOf(t, "query A{a b}query B{...F}fragment F on T{c d}", "{e}")
	var seen []string
	fs := refusedOf(t, trusted, limits, func(o *Operation) error {
		seen = append(seen, o.Text())
		if o.Name() == "" {
			return &Error{Code: CodeRefused, Message: "there is no plan", Cause: errors.New("nothing gives e")}
		}
		return nil
	})
	if want := []string{"query A{a b}", "query B{...F}fragment F on T{c d}", "query{e}"}; fmt.Sprint(seen) != fmt.Sprint(want) {
		t.Errorf("the check meets %q, want %q", seen, want)
	}
	if len(fs) != 1 || fs[0].Message != "a trusted document does not run: there is no plan: nothing gives e" {
		t.Errorf("Check = %+v, want one finding for e with what is behind it", fs)
	}
}

// TestTrustedCheckOfManyOperations checks a document whose operations all
// spread the same large fragments: each fragment is measured once for all.
func TestTrustedCheckOfManyOperations(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	for i := range 1400 {
		fmt.Fprintf(&b, "query Q%d{...F}", i)
	}
	b.WriteString("fragment F on T{" + strings.Repeat("a ", 900) + "}")
	limits := DefaultLimits()
	limits.MaxFields = 900
	if fs := refusedOf(t, trustedOf(t, b.String()), limits, nil); fs != nil {
		t.Errorf("Check: %+v", fs)
	}
}

// TestTrustedCheckOfSeveralRoutes checks a map that Routes with different
// supergraphs share: a document is for one of them, unless a limit refuses it.
func TestTrustedCheckOfSeveralRoutes(t *testing.T) {
	t.Parallel()
	// has runs the operations whose fields a supergraph has, and refuses one
	// of the name Costly for a limit and one of the name Large for its memory.
	has := func(fields ...string) func(*Operation) error {
		return func(o *Operation) error {
			if f := o.Definition.Selections[0].Name; !slices.Contains(fields, f) {
				return &Error{Code: CodeRefused, Message: "no field " + f}
			}
			switch o.Name() {
			case "Costly":
				return &Error{Code: CodeRefused, Message: "too costly", Limit: fieldComplexity}
			case "Large":
				return &Error{Code: CodeTooLarge, Message: "too large"}
			default:
				return nil
			}
		}
	}
	shop, blog := has("product", "both"), has("post", "both")
	const complexity, memory = "config.maxComplexity of a validation.graphql Policy sets the limit", "it may take 4 times limits.maxRequestBodyBytes of the Gateway"
	limits := DefaultLimits()
	limits.MaxFields = 2
	for _, tt := range []struct {
		name     string
		document string
		runs     []func(*Operation) error
		// want is the message behind the common words, or "", and by who
		// refuses the document.
		want, hint string
		by         []int
	}{
		{"for the first", "{product}", []func(*Operation) error{shop, blog}, "", "", nil},
		{"for the second", "{post}", []func(*Operation) error{shop, blog}, "", "", nil},
		{"for both", "{both}", []func(*Operation) error{shop, blog}, "", "", nil},
		{"for none", "{other}", []func(*Operation) error{shop, blog}, "no field other", "", []int{0, 1}},
		{"for the only one", "{other}", []func(*Operation) error{blog}, "no field other", "", []int{0}},
		{"an operation for each", "query A{product}query B{post}", []func(*Operation) error{shop, blog}, "no field post", "", []int{0, 1}},
		{"a limit on the one it is for", "query Costly{post}", []func(*Operation) error{shop, blog}, "too costly", complexity, []int{1}},
		{"a limit on one that comes first", "query Costly{product}", []func(*Operation) error{shop, blog, blog}, "too costly", complexity, []int{0}},
		{"a limit on both", "query Costly{both}", []func(*Operation) error{shop, has(), blog}, "too costly", complexity, []int{0, 2}},
		{"memory on the one it is for", "query Large{post}", []func(*Operation) error{shop, blog}, "too large", memory, []int{1}},
		{"no schema to refuse it", "{other}", []func(*Operation) error{shop, nil}, "", "", nil},
		{"fields where there is no schema", "{both both both}", []func(*Operation) error{shop, nil}, "the operation has 3 fields, over the limit of 2 (at 1:1 of its text)", "config.maxFields of a validation.graphql Policy sets the limit", []int{1}},
		{"a limit everywhere", "query A{other}query B" + nested(13), []func(*Operation) error{shop, nil, blog}, "the operation nests its fields 13 levels deep, over the limit of 12 (at 1:47 of its text)", "config.maxDepth of a validation.graphql Policy sets the limit", []int{0, 1, 2}},
		{"a limit that no Policy sets", `{__type(name:"A"){interfaces{interfaces{interfaces{name}}}}}`, []func(*Operation) error{shop, nil, blog}, "the operation nests fields, inputFields, interfaces and possibleTypes below __schema or __type 3 deep, over the limit of 2 (at 1:41 of its text)", "", []int{0, 1, 2}},
		{"no GraphQL", "{", []func(*Operation) error{shop, nil}, "expected a selection, found the end of the document (at 1:2 of its text)", "", []int{0, 1}},
		{"on no Route", "{other other other}", nil, "", "", nil},
		{"past a limit on no Route", nested(13), nil, "the operation nests its fields 13 levels deep, over the limit of 12 (at 1:26 of its text)", "config.maxDepth of a validation.graphql Policy sets the limit", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			no, err := trustedOf(t, tt.document).Check(0, limits, tt.runs)
			if err != nil {
				t.Fatal(err)
			}
			if tt.want == "" {
				if no != nil {
					t.Errorf("Check(%q) = %+v, want nothing", tt.document, no)
				}
				return
			}
			if no == nil {
				t.Fatalf("Check(%q) finds nothing, want %q", tt.document, tt.want)
			}
			if want := "a trusted document does not run: " + tt.want; no.Message != want || no.Hint != tt.hint || !slices.Equal(no.By, tt.by) {
				t.Errorf("Check(%q) = %q (%s) by %v, want %q (%s) by %v", tt.document, no.Message, no.Hint, no.By, want, tt.hint, tt.by)
			}
		})
	}
}

// TestTrustedCheckEnds checks that a run which could not decide, such as one
// whose context has ended, ends the check and is no finding.
func TestTrustedCheckEnds(t *testing.T) {
	t.Parallel()
	over := errors.New("over")
	refuses := func(*Operation) error { return &Error{Code: CodeRefused, Message: "no"} }
	ends := func(*Operation) error { return over }
	for _, runs := range [][]func(*Operation) error{{ends}, {refuses, ends}, {ends, refuses}} {
		if no, err := trustedOf(t, "{a}").Check(0, DefaultLimits(), runs); no != nil || !errors.Is(err, over) {
			t.Errorf("Check = %+v, %v, want only %v", no, err, over)
		}
	}
}

// TestTrustedFindingsAreBounded checks that a map which is wrong all over
// gives its first findings.
func TestTrustedFindingsAreBounded(t *testing.T) {
	t.Parallel()
	const many = 3 * MaxFindings
	var broken strings.Builder
	broken.WriteString("{")
	for i := range many {
		fmt.Fprintf(&broken, "\"x%d\": 1,\n", i)
	}
	broken.WriteString("\"y\": 1}")
	trusted, fs := ParseTrusted([]byte(broken.String()))
	if trusted != nil || len(fs) != MaxFindings {
		t.Fatalf("ParseTrusted = %v and %d findings, want %d", trusted, len(fs), MaxFindings)
	}
	if last := fs[len(fs)-1].Position; last != (syntax.Position{Line: MaxFindings, Column: 1}) {
		t.Errorf("the last finding is at %v, want at the %d. member", last, MaxFindings)
	}
}

// TestFindingText checks the text of a finding that is reported at the field
// that pins the map.
func TestFindingText(t *testing.T) {
	t.Parallel()
	if got, want := (Finding{Message: "a"}).Text(), "a"; got != want {
		t.Errorf("Text() = %q, want %q", got, want)
	}
	if got, want := (Finding{Message: "a", Position: syntax.Position{Line: 3, Column: 14}}).Text(), "a at 3:14"; got != want {
		t.Errorf("Text() = %q, want %q", got, want)
	}
}
