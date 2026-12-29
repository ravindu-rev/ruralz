// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package httprule_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
	"github.com/ravindu-rev/ruralz/internal/routematch"
)

// render writes a template as its parts: the segments, the segments of each
// variable, and the verb.
func render(t *httprule.Template) string {
	var b strings.Builder
	for _, s := range t.Segments() {
		b.WriteByte('/')
		switch s.Kind {
		case httprule.Literal:
			b.WriteString(s.Text)
		case httprule.One:
			b.WriteByte('*')
		case httprule.Rest:
			b.WriteString("**")
		}
	}
	for i := range t.Variables() {
		v := &t.Variables()[i]
		b.WriteString(" " + strings.Join(v.Path(), "."))
		if v.Multi() {
			b.WriteByte('+')
		}
	}
	if t.Verb() != "" {
		b.WriteString(" :" + t.Verb())
	}
	return b.String()
}

// TestVariableSpan: a variable binds the segments of the template that it stands for,
// and those beside it are no part of them.
func TestVariableSpan(t *testing.T) {
	tmpl, err := httprule.ParseTemplate("/v1/{parent=shelves/*}/books/{book}/{rest=**}")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for i := range tmpl.Variables() {
		v := &tmpl.Variables()[i]
		first, end := v.Span()
		got = append(got, fmt.Sprintf("%s %d-%d", strings.Join(v.Path(), "."), first, end))
	}
	if want := []string{"parent 1-3", "book 4-5", "rest 5-6"}; !slices.Equal(got, want) {
		t.Errorf("the variables bind %q, want %q", got, want)
	}
}

func TestParseTemplate(t *testing.T) {
	for _, tt := range []struct{ name, text, want string }{
		{"a literal", "/v1", "/v1"},
		{"literals", "/v1/messages", "/v1/messages"},
		{"one segment", "/v1/*", "/v1/*"},
		{"the rest", "/v1/**", "/v1/**"},
		{"the rest alone", "/**", "/**"},
		{"a variable", "/v1/messages/{message_id}", "/v1/messages/* message_id"},
		{"a variable of one segment", "/v1/messages/{message_id=*}", "/v1/messages/* message_id"},
		{"a variable of the rest", "/v1/{name=**}", "/v1/** name+"},
		{"a variable of several segments", "/v1/{name=messages/*}", "/v1/messages/* name+"},
		{"a variable that ends with the rest", "/v1/{name=shelves/*/books/**}", "/v1/shelves/*/books/** name+"},
		{"a variable of a literal", "/v1/{name=shelves}", "/v1/shelves name"},
		{"a nested field", "/v1/messages/{message_id}/{sub.subfield}", "/v1/messages/*/* message_id sub.subfield"},
		{"a deep field", "/{a.b.c_d.E9=x/*}", "/x/* a.b.c_d.E9+"},
		{"a variable first", "/{tenant}/shelves", "/*/shelves tenant"},
		{"wildcards beside variables", "/v1/*/{name}/**", "/v1/*/*/** name"},
		{"a verb after a literal", "/v1/messages:batchGet", "/v1/messages :batchGet"},
		{"a verb after a variable", "/v1/{name=messages/*}:cancel", "/v1/messages/* name+ :cancel"},
		{"a verb after a wildcard", "/v1/*:cancel", "/v1/* :cancel"},
		{"a verb after the rest", "/v1/{name=**}:undelete", "/v1/** name+ :undelete"},
		{"a verb after a literal with a colon", "/v1/a:b:c", "/v1/a:b :c"},
		{"a colon before the last segment", "/v1/a:b/c", "/v1/a:b/c"},
		{"a colon in a variable", "/v1/{name=a:b/*}", "/v1/a:b/* name+"},
		{"the root path", "/", ""},
		{"escapes in their normal form", "/v1/%c3%a9%7E/a%2fb", "/v1/%C3%A9~/a%2Fb"},
		{"bytes a path escapes", "/v1/é b", "/v1/%C3%A9%20b"},
		{"a verb in its normal form", "/v1/x:%7everb", "/v1/x :~verb"},
		{"sub-delimiters stand as they are", "/v1/a@b+c;d=e,f!$&'()", "/v1/a@b+c;d=e,f!$&'()"},
		{"the longest template", "/" + strings.Repeat("a", 1023), "/" + strings.Repeat("a", 1023)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			template, err := httprule.ParseTemplate(tt.text)
			if err != nil {
				t.Fatalf("ParseTemplate(%q): %v", tt.text, err)
			}
			if got := render(template); got != tt.want {
				t.Errorf("ParseTemplate(%q) = %q, want %q", tt.text, got, tt.want)
			}
			if template.String() != tt.text {
				t.Errorf("String() = %q, want %q", template.String(), tt.text)
			}
		})
	}
}

func TestParseTemplateRefuses(t *testing.T) {
	for _, tt := range []struct{ name, text, want string }{
		{"nothing", "", `the path template "" does not begin with /`},
		{"no leading slash", "v1/x", `the path template "v1/x" does not begin with /`},
		{"a URL", "https://shop.example/v1", "does not begin with /"},
		{"too many bytes", "/" + strings.Repeat("a", 1024), "is longer than 1024 bytes"},
		{"an empty segment", "/v1//x", "has an empty segment"},
		{"a trailing slash", "/v1/x/", "has an empty segment"},
		{"an empty segment before the verb", "/v1/:verb", "has an empty segment"},
		{"an empty segment in a variable", "/v1/{name=a//b}", "has an empty segment"},
		{"a leading slash in a variable", "/v1/{name=/a}", "has an empty segment"},
		{"a variable without template", "/v1/{name=}", "has an empty segment"},
		{"a segment after the rest", "/v1/**/x", "goes on after **, which matches the whole rest of a path"},
		{"a variable after the rest", "/v1/{a=**}/{b}", "goes on after **"},
		{"a segment after the rest in a variable", "/v1/{a=**/x}", "goes on after **"},
		{"the rest twice", "/v1/**/**", "goes on after **"},
		{"a slash after the rest in a variable", "/v1/{name=shelves/*/books/**}/", "goes on after **"},
		{"an empty verb", "/v1/x:", "ends with a colon and no verb after it"},
		{"an empty verb after a variable", "/v1/{x}:", "ends with a colon and no verb after it"},
		{"a verb with a colon", "/v1/{x}:a:b", `has the verb "a:b", which holds a colon`},
		{"a verb with a wildcard", "/v1/x:*", `has the verb "*", which mixes a wildcard or a brace with text`},
		{"a verb of a backslash", `/v1/x:a\b`, `which no path can hold (backslash)`},
		{"a wildcard beside text", "/v1/a*", `has the segment "a*", which mixes a wildcard or a brace with text`},
		{"three asterisks", "/v1/***", `has the segment "***", which mixes`},
		{"an open brace", "/v1/{name", "has a variable without its closing brace"},
		{"a brace beside text", "/v1/a{name}", "has a brace beside other text in a segment"},
		{"a closing brace alone", "/v1/name}", "has a brace beside other text in a segment"},
		{"text after a variable", "/v1/{a}b", "has text beside a variable in a segment"},
		{"two variables in a segment", "/v1/{a}{b}", "has text beside a variable in a segment"},
		{"a verb before a slash", "/v1/{a}:b/c", "has text beside a variable in a segment"},
		{"a variable in a variable", "/v1/{a=x/{b}}", "has a variable inside a variable"},
		{"a variable without name", "/v1/{}", `has a variable whose name "" is no field path`},
		{"a variable with only a template", "/v1/{=x}", `has a variable whose name "" is no field path`},
		{"an empty part of a name", "/v1/{a..b}", `has a variable whose name "a..b" is no field path`},
		{"a name that ends with a dot", "/v1/{a.}", `has a variable whose name "a." is no field path`},
		{"a name with a digit first", "/v1/{1a}", `has a variable whose name "1a" is no field path`},
		{"a name with a hyphen", "/v1/{a-b}", `has a variable whose name "a-b" is no field path`},
		{"a name in RFC 6570 form", "/v1/{+name}", `has a variable whose name "+name" is no field path`},
		{"a dot segment", "/v1/./x", `has the segment ".", which is a dot segment`},
		{"a parent segment", "/v1/..", `has the segment "..", which is a dot segment`},
		{"an escaped dot segment", "/v1/%2e%2E", "which is a dot segment"},
		{"a bad escape", "/v1/%zz", "no path can hold (invalid percent escape)"},
		{"an escaped control character", "/v1/%0a", "no path can hold (encoded control byte)"},
		{"a control character", "/v1/a\nb", "no path can hold (control byte)"},
		{"an escaped backslash", "/v1/%5C", "no path can hold (encoded backslash)"},
		{"a NUL", "/v1/%00", "no path can hold (encoded NUL)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			template, err := httprule.ParseTemplate(tt.text)
			var e *httprule.Error
			if !errors.As(err, &e) || template != nil {
				t.Fatalf("ParseTemplate(%q) = %v, %v, want an *Error", tt.text, template, err)
			}
			if code, _ := errcode.CodeOf(err); code != descriptor.CodeUnusable {
				t.Errorf("the code is %q, want %q", code, descriptor.CodeUnusable)
			}
			if !strings.Contains(e.Msg, tt.want) || e.Method != "" {
				t.Errorf("ParseTemplate(%q) says %q of method %q, want %q", tt.text, e.Msg, e.Method, tt.want)
			}
			if strings.ContainsAny(e.Msg, "\n") || len(e.Msg) > 512 {
				t.Errorf("ParseTemplate(%q) says %q, which is no short sentence", tt.text, e.Msg)
			}
		})
	}
}

// parseTemplate parses a template that is right.
func parseTemplate(tb testing.TB, text string) *httprule.Template {
	tb.Helper()
	template, err := httprule.ParseTemplate(text)
	if err != nil {
		tb.Fatal(err)
	}
	return template
}

// values returns what the variables of t hold for the normalized path, which t
// matches.
func values(tb testing.TB, t *httprule.Template, path string) []string {
	tb.Helper()
	raw, ok := t.Match(path, nil)
	if !ok || len(raw) != len(t.Variables()) {
		tb.Fatalf("Match(%s) of %q = %q, %t, want %d values", path, t, raw, ok, len(t.Variables()))
	}
	for i := range raw {
		raw[i] = t.Variables()[i].Decode(raw[i])
	}
	return raw
}

// TestVariablesHoldWhatTheyMatch reads the variables of paths, and writes the
// path of the same values again.
func TestVariablesHoldWhatTheyMatch(t *testing.T) {
	for _, tt := range []struct {
		name, template, path string
		want                 []string
		// expanded is the path the values expand to, path itself for "".
		expanded string
	}{
		{name: "no variable", template: "/v1/messages", path: "/v1/messages"},
		{name: "one segment", template: "/v1/{id}", path: "/v1/123456", want: []string{"123456"}},
		{name: "several segments", template: "/v1/{name=messages/*}", path: "/v1/messages/123456", want: []string{"messages/123456"}},
		{name: "a slash in one segment", template: "/v1/{id}", path: "/v1/a%2Fb", want: []string{"a/b"}},
		{name: "a slash in several segments", template: "/v1/{name=messages/*}", path: "/v1/messages/a%2Fb", want: []string{"messages/a%2Fb"}, expanded: "/v1/messages/a%252Fb"},
		{name: "a slash in the rest", template: "/v1/{name=**}", path: "/v1/a%2Fb/c%20d", want: []string{"a%2Fb/c d"}, expanded: "/v1/a%252Fb/c%20d"},
		{name: "an escaped percent sign before 2F", template: "/v1/{name=**}", path: "/v1/a%252Fb/c", want: []string{"a%2Fb/c"}},
		{name: "an escaped percent sign in one segment", template: "/v1/{id}", path: "/v1/a%252Fb", want: []string{"a%2Fb"}},
		{name: "every escape in one segment", template: "/v1/{id}", path: "/v1/%C3%A9%20%3A%3F%23%25", want: []string{"é :?#%"}},
		{name: "characters a client may leave", template: "/v1/{id}", path: "/v1/a:b@c+d", want: []string{"a:b@c+d"}, expanded: "/v1/a%3Ab%40c%2Bd"},
		{name: "a verb", template: "/v1/{name=messages/*}:cancel", path: "/v1/messages/7:cancel", want: []string{"messages/7"}},
		{name: "a colon before the verb", template: "/v1/{id}:cancel", path: "/v1/a:b:cancel", want: []string{"a:b"}, expanded: "/v1/a%3Ab:cancel"},
		{name: "no segment for the rest", template: "/v1/{name=**}", path: "/v1", want: []string{""}},
		{name: "an empty segment for the rest", template: "/v1/{name=**}", path: "/v1/", want: []string{""}, expanded: "/v1"},
		{name: "a leading empty segment in the rest", template: "/v1/{name=**}", path: "/v1//a", want: []string{"/a"}},
		{name: "empty segments in the rest", template: "/v1/{name=**}", path: "/v1/a//b/", want: []string{"a//b/"}},
		{name: "the rest after a literal", template: "/v1/{name=a/**}", path: "/v1/a", want: []string{"a"}},
		{name: "the rest after a literal and a slash", template: "/v1/{name=a/**}", path: "/v1/a/", want: []string{"a/"}},
		{name: "the rest after a segment", template: "/v1/{name=*/**}", path: "/v1/a/b/c", want: []string{"a/b/c"}},
		{name: "the rest and a verb", template: "/v1/{name=**}:undelete", path: "/v1/a/b:undelete", want: []string{"a/b"}},
		{name: "no segment and a verb", template: "/v1/{name=**}:undelete", path: "/v1:undelete", want: []string{""}},
		{name: "the root path", template: "/{name=**}", path: "/", want: []string{""}},
		{name: "only a verb", template: "/{name=**}:undelete", path: "/:undelete", want: []string{""}},
		{name: "two empty segments", template: "/{name=**}", path: "//", want: []string{"/"}},
		{name: "several variables", template: "/v1/{parent=shelves/*}/books/{book.id}", path: "/v1/shelves/s%201/books/b%2F2", want: []string{"shelves/s 1", "b/2"}},
		{name: "a wildcard between variables", template: "/{a}/{b=x/*}/y/{c}", path: "/1/x/2/y/3", want: []string{"1", "x/2", "3"}},
		{name: "a literal alone", template: "/v1/{kind=shelves}/{id}", path: "/v1/shelves/2", want: []string{"shelves", "2"}},
		{name: "an escape in a literal", template: "/v1/{name=a%2Fb/*}", path: "/v1/a%2Fb/c", want: []string{"a%2Fb/c"}},
		{name: "an escape in a literal alone", template: "/v1/{name=a%2Fb}", path: "/v1/a%2Fb", want: []string{"a/b"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if norm, err := routematch.NormalizePath(tt.path); err != nil || norm != tt.path {
				t.Fatalf("the path is not normal: %q, %v", norm, err)
			}
			template := parseTemplate(t, tt.template)
			got := values(t, template, tt.path)
			if !slices.Equal(got, tt.want) {
				t.Errorf("the variables of %q hold %q, want %q", tt.path, got, tt.want)
			}
			want := tt.expanded
			if want == "" {
				want = tt.path
			}
			if !template.Expandable() {
				t.Fatalf("Expandable() = false")
			}
			path, bad := expand(t, template, "GET ", got)
			if bad != -1 || path != "GET "+want {
				t.Errorf("Expand(%q) = %q, %d, want %q", got, path, bad, "GET "+want)
			}
			if again := values(t, template, want); !slices.Equal(again, tt.want) {
				t.Errorf("the variables of the expanded path hold %q, want %q", again, tt.want)
			}
		})
	}
}

// expand returns what Expand appends to before, and checks that it has room for that,
// and for a path that it refuses, in as many bytes as ExpandedLen says.
func expand(t *testing.T, template *httprule.Template, before string, values []string) (path string, bad int) {
	t.Helper()
	room := append(make([]byte, 0, len(before)+template.ExpandedLen(values)), before...)
	dst, bad := template.Expand(room, values)
	if &dst[:1][0] != &room[:1][0] {
		t.Errorf("Expand(%.100q) takes more than the %d bytes of ExpandedLen", values, template.ExpandedLen(values))
	}
	return string(dst), bad
}

func TestMatchRefusesOtherPaths(t *testing.T) {
	for _, tt := range []struct{ name, template, path string }{
		{"another literal", "/v1/{id}", "/v2/7"},
		{"a literal in another case", "/v1/{id}", "/V1/7"},
		{"too few segments", "/v1/{a}/{b}", "/v1/7"},
		{"too many segments", "/v1/{id}", "/v1/7/8"},
		{"a trailing slash", "/v1/{id}", "/v1/7/"},
		{"an empty segment", "/v1/{id}", "/v1/"},
		{"an empty segment for a wildcard", "/v1/*/x", "/v1//x"},
		{"another literal in a variable", "/v1/{name=messages/*}", "/v1/books/7"},
		{"another literal after a variable", "/v1/{id}/books", "/v1/7/shelves"},
		{"the root path", "/v1", "/"},
		{"more than the root path", "/", "/v1"},
		{"a path without the verb", "/v1/{id}:cancel", "/v1/7"},
		{"another verb", "/v1/{id}:cancel", "/v1/7:undelete"},
		{"a longer verb", "/v1/{id}:cancel", "/v1/7:xcancel"},
		{"only the verb", "/v1/{id}:cancel", "/v1/:cancel"},
		{"an escaped colon", "/v1/{id}:cancel", "/v1/7%3Acancel"},
		{"an escaped slash", "/v1/{a}/{b}", "/v1/a%2Fb"},
		{"no path", "/{name=**}", ""},
		{"no path but a verb", "/{name=**}:cancel", ":cancel"},
		{"no leading slash", "/{name=**}", "v1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if raw, ok := parseTemplate(t, tt.template).Match(tt.path, []string{"before"}); ok || !slices.Equal(raw, []string{"before"}) {
				t.Errorf("Match(%s) = %q, %t, want no match", tt.path, raw, ok)
			}
		})
	}
}

func TestExpandRefusesWhatNoPathHolds(t *testing.T) {
	for _, tt := range []struct {
		name, template string
		values         []string
		// want is the variable at fault.
		want int
	}{
		{"no value for a segment", "/v1/{id}", []string{""}, 0},
		{"no value for several segments", "/v1/{name=messages/*}", []string{""}, 0},
		{"too few segments", "/v1/{name=messages/*}", []string{"messages"}, 0},
		{"an empty last segment", "/v1/{name=messages/*}", []string{"messages/"}, 0},
		{"too many segments", "/v1/{name=messages/*}", []string{"messages/1/2"}, 0},
		{"a trailing slash", "/v1/{name=messages/*}", []string{"messages/1/"}, 0},
		{"another literal", "/v1/{name=messages/*}", []string{"books/1"}, 0},
		{"another literal alone", "/v1/{kind=shelves}", []string{"books"}, 0},
		{"a leading slash", "/v1/{name=messages/*}", []string{"/messages/1"}, 0},
		{"a leading slash before one segment and the rest", "/v1/{name=*/**}", []string{"/a"}, 0},
		{"an escape in the place of a literal", "/v1/{name=a%2Fb/*}", []string{"a/b/c"}, 0},
		{"a dot segment", "/v1/{id}", []string{"."}, 0},
		{"a parent segment", "/v1/{id}", []string{".."}, 0},
		{"a parent segment in the rest", "/v1/{name=**}", []string{"a/../b"}, 0},
		{"a control character", "/v1/{id}", []string{"a\nb"}, 0},
		{"a NUL", "/v1/{id}", []string{"a\x00"}, 0},
		{"a backslash", "/v1/{id}", []string{`a\b`}, 0},
		{"the second value", "/v1/{a}/{b}", []string{"1", ""}, 1},
		{"a dot segment in the second value", "/v1/{a}/x/{b}/{c}", []string{"1", "..", "2"}, 1},
		{"a control character in the last value", "/v1/{a}/x/{b}/{c}:verb", []string{"1", "2", "a\x7f"}, 2},
		{"a control character in the rest", "/v1/{a}/{b=x/**}", []string{"1", "x/2/\t"}, 1},
		{"a value longer than a path", "/v1/{a}/{b}", []string{"1", strings.Repeat("a", httprule.MaxPath+1)}, 1},
		{"a value longer than a path when it is escaped", "/v1/{a}/{b}", []string{strings.Repeat("/", httprule.MaxPath/3), "1"}, 0},
		{"values longer than a path together", "/v1/{a}/{b}", []string{strings.Repeat("a", httprule.MaxPath/2), strings.Repeat("a", httprule.MaxPath/2)}, 1},
		{"a verb that takes the path over its length", "/{a}:verb", []string{strings.Repeat("a", httprule.MaxPath-1)}, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path, bad := expand(t, parseTemplate(t, tt.template), "GET ", tt.values)
			if bad != tt.want || path != "GET " {
				t.Errorf("Expand(%q) = %q, %d, want nothing and %d", tt.values, path, bad, tt.want)
			}
		})
	}
	t.Run("the longest path", func(t *testing.T) {
		value := strings.Repeat("a", httprule.MaxPath-len("/:verb"))
		if path, bad := expand(t, parseTemplate(t, "/{a}:verb"), "", []string{value}); bad != -1 || len(path) != httprule.MaxPath {
			t.Errorf("Expand returns %d bytes and %d, want %d bytes", len(path), bad, httprule.MaxPath)
		}
	})
	t.Run("a dot segment before the verb is none", func(t *testing.T) {
		if path, bad := expand(t, parseTemplate(t, "/{a}:verb"), "", []string{".."}); bad != -1 || path != "/..:verb" {
			t.Errorf("Expand = %q, %d, want /..:verb", path, bad)
		}
	})
}

func TestExpandable(t *testing.T) {
	for text, want := range map[string]bool{
		"/": true, "/v1/x": true, "/v1/{a}/x/{b=y/**}": true, "/v1/{a}:verb": true,
		"/v1/*": false, "/v1/**": false, "/*/{a}": false, "/{a}/*/{b}": false, "/{a}/**": false,
	} {
		if got := parseTemplate(t, text).Expandable(); got != want {
			t.Errorf("Expandable() of %q = %t, want %t", text, got, want)
		}
	}
}
