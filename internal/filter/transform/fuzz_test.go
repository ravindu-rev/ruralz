// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transform

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/transform/dotpath"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// FuzzOperations runs the JSON body operations over arbitrary bodies: a
// call either continues, its body strict JSON in the transform form when
// it changed, or cannot decide and leaves the message as it was.
func FuzzOperations(f *testing.F) {
	in, _ := ordersBody()
	for _, seed := range []string{in, `{}`, `[]`, `{"items": []}`, `{"a": {"b": [1, {"c": "x"}]}}`, `"s"`, `{"internal": 1, "items": [{"sku": 1}]}`, `{`, ""} {
		f.Add(seed)
	}
	cfg := &v1alpha1.TransformRequestConfig{
		ArrayOps: []v1alpha1.ArrayOp{arrayOp("move", "items.*.sku", "skus"), arrayOp("append", "a.b", "list"), arrayOp("delete", "items.0", "")},
		Set:      []v1alpha1.TransformRequestSet{reqSet("body", "meta.seen", "true"), reqSet("header", "x-a", `"1"`)},
		Remove:   []v1alpha1.TransformRequestRemove{reqRemove("body", "internal")},
		Replace:  []v1alpha1.Replace{pattern("customer.email", "^[^@]+", "***"), literally("a.b.*.c", "x", "y")},
	}
	flt := build(f, cfg, phase.ScopeRoute)
	var ed dotpath.Editor
	f.Fuzz(func(t *testing.T, body string) {
		h := jsonHeader()
		x, m := onRequest(t, h, body, "")
		res := flt.Handle(context.Background(), phase.OnRequestBody, x)
		switch res.Outcome {
		case filter.Continue:
			if m.setBodies == 0 {
				if string(m.Raw) != body && (body != "" || m.Raw != nil) {
					t.Fatalf("body %q changed without a write", m.Raw)
				}
				return
			}
			var norm jsonval.Buffer
			if err := ed.Normalize(&norm, m.Raw); err != nil || string(norm.Bytes()) != string(m.Raw) {
				t.Fatalf("rewritten body %q is not strict JSON in the transform form: %v", m.Raw, norm.Err())
			}
			if h.Get("X-A") != "1" {
				t.Fatalf("header %v", h)
			}
		case filter.CannotDecide:
			if string(m.Raw) != body && (body != "" || m.Raw != nil) || m.setBodies != 0 || h.Get("X-A") != "" {
				t.Fatalf("edited after a failure: body %q, header %v", m.Raw, h)
			}
		default:
			t.Fatalf("Handle = %+v", res)
		}
	})
}

// FuzzCheckPath covers the path rule over arbitrary results: an accepted
// path starts with "/", holds no "?" or "#" and no dot segment, is at most
// MaxPathBytes long and is its own normalized form.
func FuzzCheckPath(f *testing.F) {
	for _, seed := range []string{"/", "/a/b", "/a/../b", "/%2e", "/a?b", "/caf\xc3\xa9", "/a%2F%7e", "a", "//x/./"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, p string) {
		got, err := checkPath(p)
		if err != nil {
			return
		}
		if got == "" || got[0] != '/' || strings.ContainsAny(got, "?#") || len(got) > MaxPathBytes {
			t.Fatalf("checkPath(%q) = %q", p, got)
		}
		if again, err := routematch.NormalizePath(got); err != nil || again != got {
			t.Fatalf("checkPath(%q) = %q, normalizing again %q, %v", p, got, again, err)
		}
		if err := routematch.CheckForwardPath(got); err != nil {
			t.Fatalf("checkPath(%q) = %q, which a forwarded path may not be: %v", p, got, err)
		}
	})
}

// FuzzReplacers covers the replacers against the standard library
// (checkReplacers): the literal replacer equals bytes.ReplaceAll, the pattern
// replacer regexp.ReplaceAll, and each reports a change exactly when the output
// differs.
func FuzzReplacers(f *testing.F) {
	for _, seed := range [][3]string{{"abcabc", "b", "x"}, {"aaa", "", "-"}, {"héllo", "l+", "$0$0"}, {"", "", "x"}, {"x", "(", "y"}} {
		f.Add(seed[0], seed[1], seed[2])
	}
	f.Fuzz(func(t *testing.T, s, old, repl string) {
		checkReplacers(t, s, old, repl)
	})
}

// checkReplacers compares the replacers of old by repl with the standard library
// on s: what they append, as it is and escaped, is what that returns, or nothing
// when it is s. The pattern replacer tells beforehand how long it gets at most.
func checkReplacers(t *testing.T, s, old, repl string) {
	t.Helper()
	check := func(kind string, r dotpath.Replacer, want string) {
		t.Helper()
		raw, escaped := "pre:", []byte("pre:")
		if want != s {
			raw += want
			escaped, _ = jsonval.AppendEscaped(escaped, []byte(want))
		}
		var dst jsonval.Buffer
		dst.Append([]byte("pre:"))
		if changed := r.Replace(&dst, []byte(s), false); string(dst.Bytes()) != raw || changed != (want != s) || dst.Err() != nil {
			t.Errorf("%s %q→%q on %q wrote %q, %v, %v; want %q", kind, old, repl, s, dst.Bytes(), changed, dst.Err(), raw)
		}
		if !utf8.ValidString(s) || !utf8.ValidString(old) || !utf8.ValidString(repl) {
			return
		}
		dst.Drop()
		dst.Append([]byte("pre:"))
		if changed := r.Replace(&dst, []byte(s), true); !bytes.Equal(dst.Bytes(), escaped) || changed != (want != s) || dst.Err() != nil {
			t.Errorf("%s %q→%q on %q wrote %q, %v, %v; want %q", kind, old, repl, s, dst.Bytes(), changed, dst.Err(), escaped)
		}
	}
	check("literal", &literalReplacer{old: []byte(old), repl: []byte(repl)}, strings.ReplaceAll(s, old, repl))
	pr, err := compilePattern(old, repl)
	if err != nil {
		return
	}
	want := string(pr.re.ReplaceAll([]byte(s), []byte(repl)))
	check("pattern", pr, want)
	counted, err := pr.count(&jsonval.Buffer{}, []byte(s))
	if most := pr.longest(len(s)); err != nil || counted < len(want) || most < counted || pr.groups == 0 && counted != len(want) {
		t.Errorf("pattern %q→%q on %q: %d bytes, at most %d by the text's length and %d by its matches, %v", old, repl, s, len(want), most, counted, err)
	}
}

// compilePattern returns the pattern replacer of re and repl.
func compilePattern(re, repl string) (*patternReplacer, error) {
	f, err := Build(context.Background(), buildEnvNoCEL(), RequestSpec(&v1alpha1.TransformRequestConfig{Replace: []v1alpha1.Replace{pattern("", re, repl)}}))
	if err != nil {
		return nil, err
	}
	return f.ops[0].repl.(*patternReplacer), nil
}

// buildEnvNoCEL is the BuildEnv of a config without CEL fields.
func buildEnvNoCEL() filter.BuildEnv { return filter.BuildEnv{Scope: phase.ScopeRoute} }

// TestReplacersEqualStandardLibrary runs FuzzReplacers' property over
// fixed inputs, including the empty-match rules, and matches that are shorter than
// the pattern looks: of the other case of a letter, and of a byte that is not UTF-8.
func TestReplacersEqualStandardLibrary(t *testing.T) {
	for _, c := range [][3]string{
		{"abcabc", "b", "x"},
		{"aaa", "", "-"},
		{"héllo", "", "|"},
		{"", "", "x"},
		{"x", "x", "x"},
		{"abab", "a*", "-"},
		{"héllo", "l+", "[$0]"},
		{"a1b22", `(\d+)`, "<$1>"},
		{"aaa", "^", "^"},
		{"abc", "$", "!"},
		{"say \"x\"", `"`, `\"`},
		{"kkkk", "(?i)\u212a", "xyz"},
		{"\xff\xff\xff", "\ufffd", "xyz"},
		{"éééé", "é", "xyz"},
		{"éaéa", "[éa]", "xyz"},
		{"abababab", "(?:ab){2}", "0123456789"},
		{"aaabbb", "a{3}|b", "0123"},
		{"a-b-c", `(?P<first>\w)-(\w)`, "$2$2-${first}$first$$$9"},
		{"aXbX", "(?i)x", "$0$0$0"},
		{strings.Repeat("ab", 1000), "a(b)?", "$1$1$1"},
	} {
		checkReplacers(t, c[0], c[1], c[2])
	}
}
