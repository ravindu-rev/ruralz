// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dotpath

import (
	"bytes"
	"encoding/base64"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Tests for the Editor (docs/architecture/03-data-plane.md "Transform
// Policies": "Paths", "Operations", "JSON writing"): each operation on
// named documents, checked against the tree oracle too, its path errors,
// the output cap, normalization and the allocations of the literal
// operations.

// literal replaces every occurrence of old, which is not empty, with new,
// allocating nothing beyond the growth of dst.
type literal struct{ old, new []byte }

// lit returns the literal replacer of old with repl.
func lit(old, repl string) literal { return literal{[]byte(old), []byte(repl)} }

func (r literal) Replace(dst *jsonval.Buffer, s []byte, escaped bool) bool {
	i := bytes.Index(s, r.old)
	if i < 0 {
		return false
	}
	for i >= 0 {
		put(dst, s[:i], escaped)
		put(dst, r.new, escaped)
		s = s[i+len(r.old):]
		i = bytes.Index(s, r.old)
	}
	put(dst, s, escaped)
	return true
}

// put appends p to dst, escaped or as it is.
func put(dst *jsonval.Buffer, p []byte, escaped bool) {
	if escaped {
		dst.AppendEscaped(p)
		return
	}
	dst.Append(p)
}

// pattern replaces the matches of an RE2 pattern.
type pattern struct {
	re   *regexp.Regexp
	repl string
}

func (r pattern) Replace(dst *jsonval.Buffer, s []byte, escaped bool) bool {
	if !r.re.Match(s) {
		return false
	}
	put(dst, r.re.ReplaceAll(s, []byte(r.repl)), escaped)
	return true
}

// tokenizer rewrites an object as a JSON string, its prefix and the
// base64url of the object's text, as auth.jwt-sign replaces a claims
// object with its token; with fail set it refuses every object.
type tokenizer struct {
	prefix string
	fail   error
}

func (r tokenizer) Rewrite(dst *jsonval.Buffer, obj []byte) error {
	if r.fail != nil {
		return r.fail
	}
	token, err := jsonval.AppendString(nil, r.prefix+base64.RawURLEncoding.EncodeToString(obj))
	dst.Append(token)
	return err
}

// tok returns the JSON string tokenizer{prefix: "t."} writes for obj.
func tok(obj string) string {
	return `"t.` + base64.RawURLEncoding.EncodeToString([]byte(obj)) + `"`
}

// mustPath parses a path or stops the test.
func mustPath(tb testing.TB, s string) Path {
	tb.Helper()
	p, err := Parse(s)
	if err != nil {
		tb.Fatalf("Parse(%q) = %v", s, err)
	}
	return p
}

// holding returns a Buffer that has text already.
func holding(text string) *jsonval.Buffer {
	b := limited(0)
	b.Append([]byte(text))
	return b
}

// limited returns an empty Buffer whose text has at most so many bytes, 0 for any
// number.
func limited(most int) *jsonval.Buffer {
	b := &jsonval.Buffer{}
	b.Reset(nil, most)
	return b
}

// opCase is one operation on a document.
type opCase struct {
	name    string
	doc     string
	path    string
	op      opKind
	payload string
	r       Replacer
	// rw rewrites objects for RewriteObjects; nil is tokenizer{prefix: "t."}.
	rw Rewriter
	// want is the edited document; captured the captured values.
	want     string
	captured string
	n        int
	// reason is the path error's reason, 0 for none; segment its segment.
	reason  Reason
	segment int
}

// runEditor runs c on e and returns what it wrote.
func runEditor(tb testing.TB, e *Editor, c opCase) oracleResult {
	tb.Helper()
	dst, capture := limited(0), limited(0)
	res := oracleResult{}
	res.n, res.err = c.run(tb, e, dst, capture)
	res.doc, res.captured = dst.Bytes(), capture.Bytes()
	if c.op == opCollect {
		res.doc = []byte(c.doc)
	}
	return res
}

// run runs the operation on e with dst and capture, and returns how many values it
// acted on.
func (c opCase) run(tb testing.TB, e *Editor, dst, capture *jsonval.Buffer) (int, error) {
	tb.Helper()
	p, doc := mustPath(tb, c.path), []byte(c.doc)
	switch c.op {
	case opRemove:
		return e.Remove(dst, doc, p)
	case opExtract:
		return e.Extract(dst, doc, p, capture)
	case opCollect:
		return e.Collect(doc, p, capture)
	case opSet:
		return e.Set(dst, doc, p, []byte(c.payload))
	case opAppend:
		if err := e.Append(dst, doc, p, []byte(c.payload)); err != nil || bytes.Equal(dst.Bytes(), doc) {
			return 0, err
		}
		return 1, nil
	case opReplace:
		return e.Replace(dst, doc, p, c.r)
	case opRewrite:
		return e.RewriteObjects(dst, doc, p, c.rewriter())
	default:
		tb.Fatalf("unknown op %d", c.op)
		return 0, nil
	}
}

// rewriter returns the case's Rewriter: rw, or tokenizer{prefix: "t."}.
func (c opCase) rewriter() Rewriter {
	if c.rw != nil {
		return c.rw
	}
	return tokenizer{prefix: "t."}
}

// checkResult compares an outcome with the case.
func checkResult(t *testing.T, who string, c opCase, got oracleResult) {
	t.Helper()
	if c.reason != 0 {
		var pe *PathError
		if !errors.As(got.err, &pe) || !errors.Is(got.err, ErrPath) || pe.Reason != c.reason || pe.Segment != c.segment {
			t.Errorf("%s: error = %v, want %s at segment %d", who, got.err, c.reason, c.segment)
		}
		return
	}
	if got.err != nil {
		t.Fatalf("%s: error = %v", who, got.err)
	}
	if string(got.doc) != c.want {
		t.Errorf("%s: document = %s, want %s", who, got.doc, c.want)
	}
	if string(got.captured) != c.captured {
		t.Errorf("%s: captured = %s, want %s", who, got.captured, c.captured)
	}
	if c.op != opAppend && got.n != c.n {
		t.Errorf("%s: n = %d, want %d", who, got.n, c.n)
	}
}

// editorCases are the named operations.
func editorCases() []opCase {
	orders := `{"items":[{"sku":"a","q":1},{"sku":"b"}],"total":1.50E+02}`
	return []opCase{
		// Remove.
		{name: "remove a member", doc: `{"a":1,"internal":{"x":1},"b":2}`, path: "internal", op: opRemove, want: `{"a":1,"b":2}`, n: 1},
		{name: "remove the first member", doc: `{"a":1,"b":2}`, path: "a", op: opRemove, want: `{"b":2}`, n: 1},
		{name: "remove the only member", doc: `{"a":1}`, path: "a", op: opRemove, want: `{}`, n: 1},
		{name: "remove a nested member", doc: `{"a":{"b":1,"c":2}}`, path: "a.b", op: opRemove, want: `{"a":{"c":2}}`, n: 1},
		{name: "remove an element moves later ones up", doc: `{"items":[1,2,3]}`, path: "items.1", op: opRemove, want: `{"items":[1,3]}`, n: 1},
		{name: "remove the first element", doc: `{"items":[1,2,3]}`, path: "items.0", op: opRemove, want: `{"items":[2,3]}`, n: 1},
		{name: "remove the last element", doc: `{"items":[1,2,3]}`, path: "items.2", op: opRemove, want: `{"items":[1,2]}`, n: 1},
		{name: "remove through a star", doc: orders, path: "items.*.sku", op: opRemove, want: `{"items":[{"q":1},{}],"total":1.50E+02}`, n: 2},
		{name: "remove every element", doc: `{"items":[1,{"a":[2]},"x"]}`, path: "items.*", op: opRemove, want: `{"items":[]}`, n: 3},
		{name: "remove a missing member", doc: `{"a":1}`, path: "nope", op: opRemove, want: `{"a":1}`},
		{name: "remove below a missing member", doc: `{"a":1}`, path: "x.y", op: opRemove, want: `{"a":1}`},
		{name: "remove an index past the end", doc: `{"items":[1]}`, path: "items.9", op: opRemove, want: `{"items":[1]}`},
		{name: "remove a name on an array", doc: `{"items":[{"sku":1}]}`, path: "items.sku", op: opRemove, want: `{"items":[{"sku":1}]}`},
		{name: "remove through a star over an empty array", doc: `{"items":[]}`, path: "items.*.sku", op: opRemove, want: `{"items":[]}`},
		{name: "remove a numeric member of an object", doc: `{"0":"x","a":1}`, path: "0", op: opRemove, want: `{"a":1}`, n: 1},
		{name: "remove an escaped-dot member", doc: `{"a.b":1,"a":{"b":2}}`, path: `a\.b`, op: opRemove, want: `{"a":{"b":2}}`, n: 1},
		{name: "remove a member whose name is escaped", doc: `{"a\nb":1,"c":2}`, path: "a\nb", op: opRemove, want: `{"c":2}`, n: 1},
		{name: "remove keeps numbers and escapes", doc: `{"x":0.10,"s":"q\"\\","d":1}`, path: "d", op: opRemove, want: `{"x":0.10,"s":"q\"\\"}`, n: 1},
		{name: "remove through a scalar", doc: `{"a":1}`, path: "a.b", op: opRemove, reason: ThroughScalar, segment: 1},
		{name: "remove through null", doc: `{"a":null}`, path: "a.b", op: opRemove, reason: ThroughScalar, segment: 1},
		{name: "remove through a scalar element", doc: `{"items":[{"sku":1},2]}`, path: "items.*.sku", op: opRemove, reason: ThroughScalar, segment: 2},
		{name: "remove star on an object", doc: `{"a":{"x":1}}`, path: "a.*", op: opRemove, reason: StarOnNonArray, segment: 1},
		{name: "remove star on the root object", doc: `{"a":1}`, path: "*", op: opRemove, reason: StarOnNonArray, segment: 0},
		{name: "remove from a scalar document", doc: `"str"`, path: "a", op: opRemove, reason: ThroughScalar, segment: 0},
		// Extract and Collect.
		{name: "extract through a star", doc: orders, path: "items.*.sku", op: opExtract, want: `{"items":[{"q":1},{}],"total":1.50E+02}`, captured: `"a","b"`, n: 2},
		{name: "extract one value", doc: orders, path: "items.0", op: opExtract, want: `{"items":[{"sku":"b"}],"total":1.50E+02}`, captured: `{"sku":"a","q":1}`, n: 1},
		{name: "extract a missing value", doc: orders, path: "nope", op: opExtract, want: orders},
		{name: "collect through a star", doc: orders, path: "items.*.sku", op: opCollect, want: orders, captured: `"a","b"`, n: 2},
		{name: "collect a number verbatim", doc: orders, path: "total", op: opCollect, want: orders, captured: `1.50E+02`, n: 1},
		{name: "collect star on an object", doc: orders, path: "total.*", op: opCollect, reason: ThroughScalar, segment: 1},
		// Set.
		{name: "set an existing member", doc: `{"a":1,"b":2}`, path: "a", op: opSet, payload: `{"x":[1]}`, want: `{"a":{"x":[1]},"b":2}`, n: 1},
		{name: "set a new member at the end", doc: `{"a":1,"b":2}`, path: "c", op: opSet, payload: `3`, want: `{"a":1,"b":2,"c":3}`, n: 1},
		{name: "set creates missing objects", doc: `{"a":1}`, path: "x.y.z", op: opSet, payload: `true`, want: `{"a":1,"x":{"y":{"z":true}}}`, n: 1},
		{name: "set into an existing object", doc: `{"x":{"k":1}}`, path: "x.y", op: opSet, payload: `2`, want: `{"x":{"k":1,"y":2}}`, n: 1},
		{name: "set into an empty object", doc: `{}`, path: "a", op: opSet, payload: `"v"`, want: `{"a":"v"}`, n: 1},
		{name: "set an element", doc: `{"l":[1,2]}`, path: "l.1", op: opSet, payload: `9`, want: `{"l":[1,9]}`, n: 1},
		{name: "set through a star", doc: `{"items":[{"a":1},{}]}`, path: "items.*.cur", op: opSet, payload: `"EUR"`, want: `{"items":[{"a":1,"cur":"EUR"},{"cur":"EUR"}]}`, n: 2},
		{name: "set every element", doc: `{"l":[1,2]}`, path: "l.*", op: opSet, payload: `0`, want: `{"l":[0,0]}`, n: 2},
		{name: "set through a star over an empty array", doc: `{"items":[]}`, path: "items.*.x", op: opSet, payload: `1`, want: `{"items":[]}`},
		{name: "set creates nothing below a star", doc: `{}`, path: "items.*.x", op: opSet, payload: `1`, want: `{}`},
		{name: "set a numeric segment as a member name", doc: `{}`, path: "a.0", op: opSet, payload: `1`, want: `{"a":{"0":1}}`, n: 1},
		{name: "set a member with an escaped name", doc: `{}`, path: `a\.b."q"`, op: opSet, payload: `1`, want: `{"a.b":{"\"q\"":1}}`, n: 1},
		{name: "set an index past the end", doc: `{"l":[1,2]}`, path: "l.2", op: opSet, payload: `9`, reason: IndexPastEnd, segment: 1},
		{name: "set a name on an array", doc: `{"l":[1]}`, path: "l.x", op: opSet, payload: `9`, reason: NameOnArray, segment: 1},
		{name: "set a name on the root array", doc: `[1]`, path: "a", op: opSet, payload: `9`, reason: NameOnArray, segment: 0},
		{name: "set through a scalar", doc: `{"a":"s"}`, path: "a.b", op: opSet, payload: `1`, reason: ThroughScalar, segment: 1},
		{name: "set star on an object", doc: `{"a":{}}`, path: "a.*.b", op: opSet, payload: `1`, reason: StarOnNonArray, segment: 1},
		// Append.
		{name: "append to an array", doc: `{"tags":["x"]}`, path: "tags", op: opAppend, payload: `"y","z"`, want: `{"tags":["x","y","z"]}`},
		{name: "append to an empty array", doc: `{"tags":[]}`, path: "tags", op: opAppend, payload: `"y"`, want: `{"tags":["y"]}`},
		{name: "append creates the array and its objects", doc: `{"k":0}`, path: "a.tags", op: opAppend, payload: `1,{"b":[]}`, want: `{"k":0,"a":{"tags":[1,{"b":[]}]}}`},
		{name: "append to a nested array", doc: `{"m":[[1],[2]]}`, path: "m.1", op: opAppend, payload: `3`, want: `{"m":[[1],[2,3]]}`},
		{name: "append to a value that is not an array", doc: `{"tags":"x"}`, path: "tags", op: opAppend, payload: `1`, reason: NotArray, segment: 0},
		{name: "append at an index past the end", doc: `{"m":[[1]]}`, path: "m.1", op: opAppend, payload: `1`, reason: IndexPastEnd, segment: 1},
		// Replace.
		{name: "replace with a pattern", doc: `{"customer":{"email":"alice@example.com"}}`, path: "customer.email", op: opReplace, r: pattern{regexp.MustCompile(`^[^@]+`), "***"}, want: `{"customer":{"email":"***@example.com"}}`, n: 1},
		{name: "replace groups", doc: `{"d":"2026-10-30"}`, path: "d", op: opReplace, r: pattern{regexp.MustCompile(`(\d+)-(\d+)-(\d+)`), "$3/$2/$1"}, want: `{"d":"30/10/2026"}`, n: 1},
		{name: "replace through a star", doc: `{"l":["ab","cb","x"]}`, path: "l.*", op: opReplace, r: lit("b", "X"), want: `{"l":["aX","cX","x"]}`, n: 2},
		{name: "replace without a match", doc: `{"a":"x"}`, path: "a", op: opReplace, r: lit("q", "z"), want: `{"a":"x"}`},
		{name: "replace escapes its output", doc: `{"a":"x"}`, path: "a", op: opReplace, r: lit("x", "\"q\"\n"), want: `{"a":"\"q\"\n"}`, n: 1},
		{name: "replace inside an escaped string", doc: `{"a":"line\nbreak"}`, path: "a", op: opReplace, r: lit("\n", " "), want: `{"a":"line break"}`, n: 1},
		{name: "replace a missing value", doc: `{"a":"x"}`, path: "b", op: opReplace, r: lit("x", "y"), want: `{"a":"x"}`},
		{name: "replace a value that is not a string", doc: `{"a":1}`, path: "a", op: opReplace, r: lit("1", "2"), reason: NotString, segment: 0},
		{name: "replace an element that is not a string", doc: `{"l":["a",2]}`, path: "l.*", op: opReplace, r: lit("a", "b"), reason: NotString, segment: 1},
		// RewriteObjects (docs/architecture/08-security-and-identity.md
		// "JWT signing": each object a path matches becomes its token).
		{name: "rewrite a member object", doc: `{"a":1,"token":{"sub":"x","exp":1.0E3},"b":2}`, path: "token", op: opRewrite, want: `{"a":1,"token":` + tok(`{"sub":"x","exp":1.0E3}`) + `,"b":2}`, n: 1},
		{name: "rewrite a nested object", doc: `{"session":{"id":7,"claims":{"sub":"x"}}}`, path: "session.claims", op: opRewrite, want: `{"session":{"id":7,"claims":` + tok(`{"sub":"x"}`) + `}}`, n: 1},
		{name: "rewrite every element", doc: `{"items":[{"a":1},{"b":[2]}]}`, path: "items.*", op: opRewrite, want: `{"items":[` + tok(`{"a":1}`) + `,` + tok(`{"b":[2]}`) + `]}`, n: 2},
		{name: "rewrite through a star", doc: `{"items":[{"c":{"s":1}},{"x":0},{"c":{}}]}`, path: "items.*.c", op: opRewrite, want: `{"items":[{"c":` + tok(`{"s":1}`) + `},{"x":0},{"c":` + tok(`{}`) + `}]}`, n: 2},
		{name: "rewrite an indexed element", doc: `{"l":[{"a":1},{"b":2}]}`, path: "l.1", op: opRewrite, want: `{"l":[{"a":1},` + tok(`{"b":2}`) + `]}`, n: 1},
		{name: "rewrite keeps member order and number text", doc: `{"z":{"b":0.10,"a":"q\"x"}}`, path: "z", op: opRewrite, want: `{"z":` + tok(`{"b":0.10,"a":"q\"x"}`) + `}`, n: 1},
		{name: "rewrite a missing member", doc: `{"a":1}`, path: "token", op: opRewrite, want: `{"a":1}`},
		{name: "rewrite below a missing member", doc: `{"a":1}`, path: "x.claims", op: opRewrite, want: `{"a":1}`},
		{name: "rewrite a name on an array", doc: `{"l":[{"a":1}]}`, path: "l.a", op: opRewrite, want: `{"l":[{"a":1}]}`},
		{name: "rewrite an index past the end", doc: `{"l":[{"a":1}]}`, path: "l.3", op: opRewrite, want: `{"l":[{"a":1}]}`},
		{name: "rewrite through a star over an empty array", doc: `{"items":[]}`, path: "items.*.c", op: opRewrite, want: `{"items":[]}`},
		{name: "rewrite a string", doc: `{"token":"x"}`, path: "token", op: opRewrite, reason: NotObject, segment: 0},
		{name: "rewrite a number", doc: `{"a":{"token":1}}`, path: "a.token", op: opRewrite, reason: NotObject, segment: 1},
		{name: "rewrite null", doc: `{"token":null}`, path: "token", op: opRewrite, reason: NotObject, segment: 0},
		{name: "rewrite an array", doc: `{"token":[{"a":1}]}`, path: "token", op: opRewrite, reason: NotObject, segment: 0},
		{name: "rewrite an element that is not an object", doc: `{"l":[{"a":1},"x"]}`, path: "l.*", op: opRewrite, reason: NotObject, segment: 1},
		{name: "rewrite through a scalar", doc: `{"a":"s"}`, path: "a.b", op: opRewrite, reason: ThroughScalar, segment: 1},
		{name: "rewrite star on an object", doc: `{"a":{"b":{}}}`, path: "a.*", op: opRewrite, reason: StarOnNonArray, segment: 1},
	}
}

// TestEditorOperations runs every named operation on the Editor and on the
// oracle.
func TestEditorOperations(t *testing.T) {
	var e Editor
	for _, c := range editorCases() {
		t.Run(c.name, func(t *testing.T) {
			checkResult(t, "editor", c, runEditor(t, &e, c))
			checkResult(t, "oracle", c, oracleRun(t, []byte(c.doc), mustPath(t, c.path), c.op, []byte(c.payload), c.r, c.rewriter()))
		})
	}
}

// TestEditorAppendsToPrefix checks that an operation appends to dst after
// its existing bytes, which it leaves alone and never reads as part of
// the document.
func TestEditorAppendsToPrefix(t *testing.T) {
	var e Editor
	out := holding(`prefix,`)
	n, err := e.Remove(out, []byte(`[1,2]`), mustPath(t, "0"))
	if err != nil || n != 1 || string(out.Bytes()) != `prefix,[2]` {
		t.Errorf("Remove after a prefix = %s, %d, %v; want prefix,[2]", out.Bytes(), n, err)
	}
	out = holding(`{`)
	if _, err = e.Set(out, []byte(`{}`), mustPath(t, "a"), []byte(`1`)); err != nil || string(out.Bytes()) != `{{"a":1}` {
		t.Errorf("Set after a prefix = %s, %v", out.Bytes(), err)
	}
}

// TestEditorLimit checks the output cap: a write past what dst may hold stops with
// jsonval.ErrOutputTooLarge, also in Normalize, and an output of just that passes.
func TestEditorLimit(t *testing.T) {
	var e Editor
	for name, tc := range map[string]struct {
		run func(dst *jsonval.Buffer) error
		fit bool
	}{
		"Set past the limit": {run: func(dst *jsonval.Buffer) error {
			_, err := e.Set(dst, []byte(`{}`), mustPath(t, "a"), []byte(`"012345678"`))
			return err
		}},
		"Set at the limit": {fit: true, run: func(dst *jsonval.Buffer) error {
			_, err := e.Set(dst, []byte(`{}`), mustPath(t, "a"), []byte(`"01234567"`))
			return err
		}},
		"Set at the limit in place of a value": {fit: true, run: func(dst *jsonval.Buffer) error {
			_, err := e.Set(dst, []byte(`{"a":[1,2,3,4]}`), mustPath(t, "a"), []byte(`"01234567"`))
			return err
		}},
		"Set through a star": {run: func(dst *jsonval.Buffer) error {
			_, err := e.Set(dst, []byte(`{"l":[{},{}]}`), mustPath(t, "l.*.x"), []byte(`1`))
			return err
		}},
		"Normalize": {run: func(dst *jsonval.Buffer) error {
			return e.Normalize(dst, []byte(`{"a":"0123456789abcdef"}`))
		}},
		"Normalize at the limit": {fit: true, run: func(dst *jsonval.Buffer) error {
			return e.Normalize(dst, []byte(` { "a" : "01234567" } `))
		}},
		"Append": {run: func(dst *jsonval.Buffer) error {
			return e.Append(dst, []byte(`{"l":[]}`), mustPath(t, "l"), []byte(`"0123456789"`))
		}},
		"Replace": {run: func(dst *jsonval.Buffer) error {
			_, err := e.Replace(dst, []byte(`{"a":"x"}`), mustPath(t, "a"), lit("x", "0123456789"))
			return err
		}},
		"RewriteObjects": {run: func(dst *jsonval.Buffer) error {
			_, err := e.RewriteObjects(dst, []byte(`{"a":{}}`), mustPath(t, "a"), tokenizer{prefix: "012345"})
			return err
		}},
		"RewriteObjects at the limit": {fit: true, run: func(dst *jsonval.Buffer) error {
			_, err := e.RewriteObjects(dst, []byte(`{"a":{}}`), mustPath(t, "a"), tokenizer{prefix: "01234"})
			return err
		}},
	} {
		dst := limited(16)
		if err := tc.run(dst); tc.fit && (err != nil || len(dst.Bytes()) != 16) || !tc.fit && !errors.Is(err, jsonval.ErrOutputTooLarge) {
			t.Errorf("%s: %v, wrote %s", name, err, dst.Bytes())
		}
	}
}

// TestRewriteObjectsError checks that a Rewriter's error stops the
// operation and is returned as it is, after the objects before it were
// rewritten, and that RewriteObjects appends after dst's bytes.
func TestRewriteObjectsError(t *testing.T) {
	var e Editor
	refused := errors.New("refused")
	calls := 0
	rw := rewriterFunc(func(dst *jsonval.Buffer, _ []byte) error {
		calls++
		if calls == 2 {
			return refused
		}
		dst.AppendByte('1')
		return nil
	})
	if n, err := e.RewriteObjects(limited(0), []byte(`{"l":[{},{},{}]}`), mustPath(t, "l.*"), rw); !errors.Is(err, refused) || n != 1 || calls != 2 {
		t.Errorf("RewriteObjects = n %d, %v after %d calls; want the Rewriter's error after 2 calls, 1 rewritten", n, err, calls)
	}
	out := holding(`prefix,`)
	n, err := e.RewriteObjects(out, []byte(`{"a":{"b":1}}`), mustPath(t, "a"), tokenizer{prefix: "t."})
	if err != nil || n != 1 || string(out.Bytes()) != `prefix,{"a":`+tok(`{"b":1}`)+`}` {
		t.Errorf("RewriteObjects after a prefix = %s, %d, %v", out.Bytes(), n, err)
	}
}

// rewriterFunc adapts a function to Rewriter.
type rewriterFunc func(dst *jsonval.Buffer, obj []byte) error

func (f rewriterFunc) Rewrite(dst *jsonval.Buffer, obj []byte) error { return f(dst, obj) }

// TestNormalize checks the transform form and the strict JSON check: a
// body that CEL reads as null (invalid JSON, a duplicate member name,
// invalid UTF-8, nesting past 64 levels) is ErrNotJSON.
func TestNormalize(t *testing.T) {
	var e Editor
	got := limited(0)
	err := e.Normalize(got, []byte(" {\"b\" : [ 1 , \"\\u0041\" ] , \"a\" : 1.50E+02 } "))
	if err != nil || string(got.Bytes()) != `{"b":[1,"A"],"a":1.50E+02}` {
		t.Errorf("Normalize = %s, %v", got.Bytes(), err)
	}
	for name, in := range map[string]string{
		"invalid":   `{"a":`,
		"duplicate": `{"a":1,"a":2}`,
		"utf8":      "\"\xff\"",
		"deep":      strings.Repeat("[", 65) + strings.Repeat("]", 65),
		"empty":     ``,
		"two texts": `1 2`,
	} {
		if err := e.Normalize(limited(0), []byte(in)); !errors.Is(err, ErrNotJSON) {
			t.Errorf("Normalize(%s) = %v, want ErrNotJSON", name, err)
		}
		if err := e.Valid([]byte(in), nil); !errors.Is(err, ErrNotJSON) {
			t.Errorf("Valid(%s) = %v, want ErrNotJSON", name, err)
		}
	}
	for _, in := range []string{` {"a": [1, "x"]} `, strings.Repeat("[", 64) + strings.Repeat("]", 64)} {
		if err := e.Valid([]byte(in), nil); err != nil {
			t.Errorf("Valid refused strict JSON: %v", err)
		}
	}
}

// TestPathErrorText checks that a path error names the reason and segment
// and never document data.
func TestPathErrorText(t *testing.T) {
	err := &PathError{Reason: NotString, Segment: 2}
	if got := err.Error(); got != "dotpath: value is not a string at segment 2" {
		t.Errorf("Error() = %q", got)
	}
	for r := ThroughScalar; r <= NotObject; r++ {
		if strings.HasPrefix(r.String(), "reason") {
			t.Errorf("Reason %d has no description", r)
		}
	}
}

// ordersDoc is a 1 KiB order document, the body of the orders-shape
// example (docs/architecture/03-data-plane.md "Transform Policies").
func ordersDoc() []byte {
	var b strings.Builder
	b.WriteString(`{"id":"ord-42","status":"paid","customer":{"name":"Alice Example","email":"alice@example.com","tier":"gold"},`)
	b.WriteString(`"internal":{"warehouse":"w-7","margin":0.31,"notes":"fragile"},"items":[`)
	for i := range 8 {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"sku":"sku-0000`)
		b.WriteByte(byte('0' + i))
		b.WriteString(`","name":"Item number with a longer description","qty":2,"price":12.50,"tags":["a","b"]}`)
	}
	b.WriteString(`],"total":200.00,"currency":"EUR"}`)
	return []byte(b.String())
}

// TestEditorAllocations checks that remove, replace and arrayOps over
// pooled buffers add no allocations: with buffers grown once, normalizing
// a 1 KiB order and moving, appending, deleting and literally replacing in
// it allocate nothing.
func TestEditorAllocations(t *testing.T) {
	var e Editor
	doc := ordersDoc()
	var a, b, capture jsonval.Buffer
	skus, to, internal := mustPath(t, "items.*.sku"), mustPath(t, "skus"), mustPath(t, "internal")
	email, tags := mustPath(t, "customer.email"), mustPath(t, "items.0.tags")
	var repl Replacer = lit("alice", "*****") // boxed once, as a Filter keeps it
	elems := []byte(`"c"`)
	run := func() {
		a.Drop()
		b.Drop()
		capture.Drop()
		if err := e.Normalize(&a, doc); err != nil {
			t.Fatal(err)
		}
		// move from items.*.sku to skus: extract, then set the array.
		capture.AppendByte('[')
		if _, err := e.Extract(&b, a.Bytes(), skus, &capture); err != nil {
			t.Fatal(err)
		}
		capture.AppendByte(']')
		a.Drop()
		if _, err := e.Set(&a, b.Bytes(), to, capture.Bytes()); err != nil {
			t.Fatal(err)
		}
		b.Drop()
		if _, err := e.Remove(&b, a.Bytes(), internal); err != nil {
			t.Fatal(err)
		}
		a.Drop()
		if _, err := e.Replace(&a, b.Bytes(), email, repl); err != nil {
			t.Fatal(err)
		}
		b.Drop()
		if err := e.Append(&b, a.Bytes(), tags, elems); err != nil {
			t.Fatal(err)
		}
	}
	run()
	if n := testing.AllocsPerRun(50, run); n != 0 {
		t.Errorf("the literal operations allocate %v per run, want 0", n)
	}
}

// FuzzEditorMatchesOracle checks every operation on any normalizable
// document and parsable path against the tree oracle: the same document,
// captured values, count and path error.
func FuzzEditorMatchesOracle(f *testing.F) {
	for _, c := range editorCases() {
		f.Add([]byte(c.doc), c.path, byte(c.op), byte(0))
	}
	f.Add(ordersDoc(), "items.*.tags.0", byte(opRemove), byte(1))
	f.Add([]byte(`{"a":[{"b":[1,2]},{"b":[]}]}`), "a.*.b", byte(opAppend), byte(2))
	payloads := []string{`1`, `"s"`, `{"k":[true,null]}`, `[]`, `"x","y"`}
	var e Editor
	f.Fuzz(func(t *testing.T, raw []byte, path string, opByte, payloadByte byte) {
		normal := limited(0)
		if err := e.Normalize(normal, raw); err != nil {
			return
		}
		doc := normal.Bytes()
		p, err := Parse(path)
		if err != nil {
			return
		}
		c := opCase{doc: string(doc), path: path, op: opKind(opByte%7) + 1, r: lit("a", "b\""), rw: tokenizer{prefix: "t\"."}}
		c.payload = payloads[int(payloadByte)%len(payloads)]
		if c.op == opSet && strings.Contains(c.payload, `","`) {
			c.payload = `"x"`
		}
		if c.op == opAppend && p.HasStar() {
			return // to never holds a star (RZ-CFG-005)
		}
		got := runEditor(t, &e, c)
		want := oracleRun(t, doc, p, c.op, []byte(c.payload), c.r, c.rewriter())
		var gpe, wpe *PathError
		switch {
		case errors.As(want.err, &wpe):
			if !errors.As(got.err, &gpe) || *gpe != *wpe {
				t.Fatalf("doc %s path %q op %d: editor error %v, oracle %v", doc, path, c.op, got.err, want.err)
			}
			return
		case got.err != nil:
			t.Fatalf("doc %s path %q op %d: editor error %v, oracle none", doc, path, c.op, got.err)
		}
		if !bytes.Equal(got.doc, want.doc) || !bytes.Equal(got.captured, want.captured) || (c.op != opAppend && got.n != want.n) {
			t.Fatalf("doc %s path %q op %d payload %s:\neditor %s [%s] %d\noracle %s [%s] %d",
				doc, path, c.op, c.payload, got.doc, got.captured, got.n, want.doc, want.captured, want.n)
		}
		// The edited document is in the transform form.
		again := limited(0)
		if err := e.Normalize(again, got.doc); err != nil && !errors.Is(err, ErrNotJSON) || err == nil && !bytes.Equal(again.Bytes(), got.doc) {
			t.Fatalf("edited document %s is not in the transform form: %s, %v", got.doc, again.Bytes(), err)
		}
	})
}
