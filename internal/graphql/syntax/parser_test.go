// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package syntax

import (
	"errors"
	"strconv"
	"strings"
	"testing"
)

// canonical returns the canonical text of the first operation of src with
// every fragment.
func canonical(t *testing.T, src string) string {
	t.Helper()
	d, err := ParseExecutable(src, 0)
	if err != nil {
		t.Fatalf("ParseExecutable(%q): %v", src, err)
	}
	return printDocument(d)
}

// printDocument writes every operation and fragment of d.
func printDocument(d *Document) string {
	var out []byte
	for i := range d.Operations {
		out = AppendOperation(out, &d.Operations[i], nil)
	}
	fs := make([]*Fragment, len(d.Fragments))
	for i := range d.Fragments {
		fs[i] = &d.Fragments[i]
	}
	w := string(AppendOperation(nil, &Operation{Selections: []Selection{{Name: "x"}}}, fs))
	return string(out) + strings.TrimPrefix(w, "{x}")
}

// TestCanonicalText: what the grammar allows, and the one text each document
// has whatever its spaces, commas, comments, descriptions and quotes.
func TestCanonicalText(t *testing.T) {
	for _, c := range []struct{ name, src, want string }{
		{"shorthand", `{a}`, `query{a}`},
		{"spaces, commas, comments and a byte order mark", "\uFEFF # c\n query\tQ {\r\n a,,b # x\r c\uFEFF }", `query Q{a b c}`},
		{"mutation", `mutation M { a }`, `mutation M{a}`},
		{"subscription", `subscription { a }`, `subscription{a}`},
		{"alias", `{ x : a }`, `query{x:a}`},
		{
			"arguments of every kind", `{ a(i: -1, z: 0, f: 1.5e-3, s: "t", b: true, n: null, e: RED, v: $v, l: [1 2], o: {k: "v" m: {}} el: []) }`,
			`query{a(i:-1 z:0 f:1.5e-3 s:"t" b:true n:null e:RED v:$v l:[1 2]o:{k:"v" m:{}}el:[])}`,
		},
		{"variables", `query Q($a: Int! = 1 @d(x: 2), $b: [ID!]! $c: In = {k: [RED]}) { a }`, `query Q($a:Int!=1@d(x:2)$b:[ID!]!$c:In={k:[RED]}){a}`},
		{
			"directives everywhere", `query Q @a { f @b(x: $v) ...F @c ... @d { g } ... on T @e { h } } fragment F on T @f { i }`,
			`query Q@a{f@b(x:$v)...F@c ...@d{g}...on T@e{h}}fragment F on T@f{i}`,
		},
		{"a name before a spread", `{ a ...F b } fragment F on T { c }`, `query{a ...F b}fragment F on T{c}`},
		{"descriptions of operations, variables and fragments", `"d" query Q("v" $a: Int) { a } """f""" fragment F on T { b }`, `query Q($a:Int){a}fragment F on T{b}`},
		{"several operations", `query A { a } mutation B { b }`, `query A{a}mutation B{b}`},
		{
			"keywords as names", `query query { fragment: on(type: input) { query mutation subscription true null } } fragment fragment on on { on }`,
			`query query{fragment:on(type:input){query mutation subscription true null}}fragment fragment on on{on}`,
		},
		{"adjacent strings", `{ a(l: ["" "" "x"]) }`, `query{a(l:["" "" "x"])}`},
		{"underscores and digits", `{ __typename _1 a1_ }`, `query{__typename _1 a1_}`},
		{"repeated selections stay", `{ a a a: a }`, `query{a a a:a}`},
		{"a comment without a line end", `{a}#c`, `query{a}`},
		{"an exponent without a point", `{a(b:[2e-3 -1E+9 0e0 1.5e2 0.0])}`, `query{a(b:[2.0e-3 -1.0E+9 0.0e0 1.5e2 0.0])}`},
		{"a space after a dollar", `query($ a:A){b(c:$ a)}`, `query($a:A){b(c:$a)}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := canonical(t, c.src)
			if got != c.want {
				t.Fatalf("canonical text of %q:\n got %s\nwant %s", c.src, got, c.want)
			}
			if again := canonical(t, got); again != got {
				t.Errorf("the canonical text of the canonical text is\n     %s\nwant %s", again, got)
			}
		})
	}
}

// TestStrings: the value of every form of string, and that it is written
// between single quotes whatever its form was.
func TestStrings(t *testing.T) {
	for _, c := range []struct{ name, src, value, written string }{
		{"empty", `""`, "", `""`},
		{"plain", `"héllo 😀"`, "héllo 😀", `"héllo 😀"`},
		{"tab", "\"a\tb\"", "a\tb", `"a\tb"`},
		{"escapes", `"\"\\\/\b\f\n\r\tz"`, "\"\\/\b\f\n\r\tz", `"\"\\/\b\f\n\r\tz"`},
		{"four digits", `"\u0041\u00e9\u0000"`, "Aé\x00", `"Aé\u0000"`},
		{"two halves", `"\uD83D\uDE00"`, "😀", `"😀"`},
		{"braces", `"\u{1F600}\u{41}\u{00000041}"`, "😀AA", `"😀AA"`},
		{"escapes at both ends", `"\nab\n"`, "\nab\n", `"\nab\n"`},
		{"empty block", `""""""`, "", `""`},
		{"block on one line", `"""  a "b" \n """`, `  a "b" \n `, `"  a \"b\" \\n "`},
		{"block with quotes", `"""a \""" b"""`, `a """ b`, `"a \"\"\" b"`},
		{"block indentation", "\"\"\"\n    a\n      b\n\n    c\n  \"\"\"", "a\n  b\n\nc", `"a\n  b\n\nc"`},
		{"block first line keeps its own", "\"\"\"  a\n    b\n   c\"\"\"", "  a\n b\nc", `"  a\n b\nc"`},
		{"block of blank lines", "\"\"\"\n  \n\t\n\"\"\"", "", `""`},
		{"block line ends", "\"\"\"a\r\nb\rc\nd\"\"\"", "a\nb\nc\nd", `"a\nb\nc\nd"`},
		{"block short blank line", "\"\"\"\n    a\n \n    b\"\"\"", "a\n\nb", `"a\n\nb"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			d, err := ParseExecutable("{a(s:"+c.src+")}", 0)
			if err != nil {
				t.Fatal(err)
			}
			v := d.Operations[0].Selections[0].Arguments[0].Value
			if v.Kind != StringValue || v.Text != c.value {
				t.Errorf("value of %s = %q, want %q", c.src, v.Text, c.value)
			}
			if got := string(AppendString(nil, v.Text)); got != c.written {
				t.Errorf("AppendString(%q) = %s, want %s", v.Text, got, c.written)
			}
		})
	}
}

// TestRefusals: every rule that refuses an executable document, with its
// message and the offset of its cause, marked by a ▮ before it.
func TestRefusals(t *testing.T) {
	for _, c := range []struct{ name, src, msg string }{
		{"empty", `▮`, "the document is empty"},
		{"only ignored text", `, # c▮`, "the document is empty"},
		{"a NUL", "{a}▮\x00{b}", "the document holds a control character"},
		{"a NUL in a comment", "{a}#▮\x00\n{b}", "a comment holds a control character"},
		{"a NUL in a string", "{a(s:\"x▮\x00\")}", "a string holds a control character"},
		{"a control character in a block string", "{a(s:\"\"\"x▮\x1b\"\"\")}", "a string holds a control character"},
		{"invalid UTF-8", "{a(s:\"é▮\xff\")}", "the document is not valid UTF-8"},
		{"a character that starts no token", `{a▮;b}`, "the document holds a character that starts no token"},
		{"a name outside ASCII", `{▮é}`, "the document holds a character that starts no token"},
		{"a hyphen in a name", `{a-▮b}`, "a number has no digit after its sign"},
		{"a lone point", `{▮.F}`, "a lone . has no meaning here: a spread is written ..."},
		{"two points", `{▮..F}`, "a lone . has no meaning here: a spread is written ..."},
		{"a leading zero", `{a(i:0▮1)}`, "a number has a digit after its leading 0"},
		{"a number without digits", `{a(i:-▮)}`, "a number has no digit after its sign"},
		{"a point without digits", `{a(i:1.▮)}`, "a number has no digit after its point"},
		{"a point before no digits", `{a(i:▮.5)}`, "a lone . has no meaning here: a spread is written ..."},
		{"an exponent without digits", `{a(i:1e+▮)}`, "a number has no digit in its exponent"},
		{"a number that runs into a name", `{a(i:1▮a)}`, "a number runs into the text after it"},
		{"a number that runs into a point", `{a(i:1.5▮.)}`, "a number runs into the text after it"},
		{"a string over its line", "{a(s:\"x▮\n\")}", "a string runs over the end of its line"},
		{"a string over its line, carriage return", "{a(s:\"x▮\r\")}", "a string runs over the end of its line"},
		{"a string without its end", `{a(s:▮"x)}`, "a string has no closing quote"},
		{"a block string without its end", `{a(s:▮"""x"")}`, "a string has no closing quote"},
		{"an unknown escape", `{a(s:"x▮\a")}`, `a string holds an escape other than \" \\ \/ \b \f \n \r \t and \u`},
		{"a cut escape", `{a(s:"x▮\`, `a string holds an escape other than \" \\ \/ \b \f \n \r \t and \u`},
		{"an escape without digits", `{a(s:"▮\u00g0")}`, `a string holds a \u escape without its hexadecimal digits`},
		{"an escape in empty braces", `{a(s:"▮\u{}")}`, `a string holds a \u escape without its hexadecimal digits`},
		{"an escape in open braces", `{a(s:"▮\u{41")}`, `a string holds a \u escape without its hexadecimal digits`},
		{"a first half alone", `{a(s:"▮\uD83D")}`, `a string holds a \u escape of no Unicode character`},
		{"a first half before a letter", `{a(s:"▮\uD83D\u0041")}`, `a string holds a \u escape of no Unicode character`},
		{"a second half alone", `{a(s:"▮\uDE00")}`, `a string holds a \u escape of no Unicode character`},
		{"a half in braces", `{a(s:"▮\u{D83D}")}`, `a string holds a \u escape of no Unicode character`},
		{"braces beyond Unicode", `{a(s:"▮\u{110000}")}`, `a string holds a \u escape of no Unicode character`},
		{"braces beyond any number", `{a(s:"▮\u{FFFFFFFFFFFFFFFFFFFF}")}`, `a string holds a \u escape of no Unicode character`},
		{"no selection", `{▮}`, "expected a selection, found }"},
		{"no selection in a field", `{a{▮}}`, "expected a selection, found }"},
		{"no argument", `{a(▮)}`, "expected a name, found )"},
		{"no variable", `query Q(▮){a}`, "expected a variable, found )"},
		{"no closing brace", `{a▮`, "expected a selection, found the end of the document"},
		{"a closing brace too many", `{a}▮}`, "expected an operation or a fragment, found }"},
		{"a bare name", `▮a`, "expected an operation or a fragment, found a name"},
		{"an operation without selections", `query Q▮`, "expected {, found the end of the document"},
		{"a value that is none", `{a(b:▮!)}`, "expected a value, found !"},
		{"an argument without a value", `{a(b▮)}`, "expected :, found )"},
		{"a dollar without a name", `{a(b:$▮1)}`, "expected a name, found a number"},
		{"a directive without a name", `{a@▮(b:1)}`, "expected a name, found ("},
		{"a type that is none", `query($a:▮1){a}`, "expected a type, found a number"},
		{"a list type without its end", `query($a:[A▮){a}`, "expected ], found )"},
		{"a double bang", `query($a:A!▮!){a}`, "expected a variable, found !"},
		{"a variable in a default value", `query($a:A=[▮$b]){a}`, "a variable stands where only a constant may"},
		{"a variable in a variable's directive", `query($a:A@d(x:▮$b)){a}`, "a variable stands where only a constant may"},
		{"a fragment called on", `{a}fragment ▮on on T{a}`, "a fragment is called on, which starts a type condition"},
		{"a fragment without a type", `{a}fragment F▮{a}`, "expected on and the type of the fragment, found {"},
		{"a fragment with variables", `{a}fragment F▮($a:A) on T{a}`, "expected on and the type of the fragment, found ("},
		{"a type system definition", `{a} ▮type T{a:Int}`, "the document holds a type system definition, and only operations and fragments run"},
		{"a described type system definition", `{a} "d" ▮scalar T`, "the document holds a type system definition, and only operations and fragments run"},
		{"a described shorthand", `▮"d" {a}`, "a description stands before something other than an operation or a fragment"},
		{"a description alone", `{a} ▮"d"`, "a description stands before something other than an operation or a fragment"},
		{"a description of a selection", `{▮"d" a}`, "expected a selection, found a string"},
		{"two arguments of one name", `{a(x:1 y:2 ▮x:3)}`, "two arguments have one name"},
		{"two directive arguments of one name", `{a@d(x:1 ▮x:3)}`, "two arguments have one name"},
		{"two input fields of one name", `{a(o:{x:1 ▮x:3})}`, "two fields of an input object have one name"},
		{"two variables of one name", `query($a:A ▮$a:B){a}`, "two variables have one name"},
		{"two operations of one name", `query Q{a} ▮mutation Q{a}`, "two operations have one name"},
		{"two fragments of one name", `{a}fragment F on T{a} ▮fragment F on T{b}`, "two fragments have one name"},
		{"an anonymous operation beside another", `query Q{a} ▮{b}`, "an operation without a name stands beside another one"},
		{"two anonymous operations", `▮{a} {b}`, "an operation without a name stands beside another one"},
	} {
		t.Run(c.name, func(t *testing.T) {
			at := strings.Index(c.src, "▮")
			src := strings.Replace(c.src, "▮", "", 1)
			_, err := ParseExecutable(src, 0)
			var e *Error
			if !errors.As(err, &e) {
				t.Fatalf("ParseExecutable(%q) = %v, want an *Error", src, err)
			}
			if e.Msg != c.msg || e.Offset != at {
				t.Errorf("ParseExecutable(%q) refuses at %d: %s\nwant at %d: %s", src, e.Offset, e.Msg, at, c.msg)
			}
			if want := "graphql: " + c.msg + " at offset " + strconv.Itoa(at); err.Error() != want {
				t.Errorf("error text = %q, want %q", err, want)
			}
		})
	}
}

// TestManyNames: the names of a long list are compared as those of a short
// one, a repetition at its very end included.
func TestManyNames(t *testing.T) {
	args := func(n int) string {
		var b strings.Builder
		for i := range n {
			b.WriteString(" a" + strconv.Itoa(i) + ":1")
		}
		return b.String()
	}
	for _, n := range []int{1, indexed - 1, indexed, 5000} {
		if _, err := ParseExecutable("{f("+args(n)+")}", 0); err != nil {
			t.Errorf("%d distinct arguments: %v", n, err)
		}
		_, err := ParseExecutable("{f("+args(n)+" a0:2)}", 0)
		var e *Error
		if !errors.As(err, &e) || e.Msg != "two arguments have one name" || e.Offset != len("{f("+args(n)+" ") {
			t.Errorf("%d arguments and a repetition of the first: %v, want it refused at the last one", n, err)
		}
	}
}

// TestNesting: each kind of nesting holds MaxNesting levels and no more,
// and the kinds count together.
func TestNesting(t *testing.T) {
	r := strings.Repeat
	for _, c := range []struct {
		name string
		doc  func(n int) string
	}{
		{"selection sets", func(n int) string { return r("{a", n) + r("}", n) }},
		{"inline fragments", func(n int) string { return "{" + r("...{", n-1) + "a" + r("}", n) }},
		{"a fragment's selection sets", func(n int) string { return "{a}fragment F on T" + r("{a", n) + r("}", n) }},
		{"list values", func(n int) string { return "{a(l:" + r("[", n-1) + r("]", n-1) + ")}" }},
		{"object values", func(n int) string { return "{a(l:" + r("{k:", n-1) + "1" + r("}", n-1) + ")}" }},
		{"list types", func(n int) string { return "query($a:" + r("[", n) + "A" + r("]", n) + "){a}" }},
		{"default values", func(n int) string { return "query($a:A=" + r("[", n) + r("]", n) + "){a}" }},
		{"all together", func(n int) string {
			return r("{a", 100) + "(l:" + r("[{k:", (n-100)/2) + "1" + r("}]", (n-100)/2) + ")" + r("}", 100)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := ParseExecutable(c.doc(MaxNesting), 0); err != nil {
				t.Errorf("%d levels: %v", MaxNesting, err)
			}
			over := MaxNesting + 1
			if c.name == "all together" {
				over++
			}
			_, err := ParseExecutable(c.doc(over), 0)
			var e *Error
			if !errors.As(err, &e) || e.Msg != "the document nests more than 200 levels" {
				t.Errorf("%d levels: %v, want them refused", over, err)
			}
		})
	}
	// Depth goes down again: siblings do not add up.
	if _, err := ParseExecutable("{"+r("a(l:[[1]]){b{c}}", 1000)+"}", 0); err != nil {
		t.Errorf("1000 shallow siblings: %v", err)
	}
	// A document of millions of brackets ends at the limit, not in a stack
	// that grows with it.
	if _, err := ParseExecutable(r("{a", 5_000_000), 0); err == nil {
		t.Error("five million levels parse")
	}
}

// TestTokenLimit: the limit counts every token of the text and nothing the
// grammar ignores, and a text of one token more is refused where that token
// starts.
func TestTokenLimit(t *testing.T) {
	const doc = "# five tokens\n{ a, b, c }  # and a comment"
	if _, err := ParseExecutable(doc, 5); err != nil {
		t.Errorf("5 tokens with a limit of 5: %v", err)
	}
	_, err := ParseExecutable(doc, 4)
	var e *Error
	if !errors.As(err, &e) || e.Msg != "the document has more than 4 tokens" || e.Offset != strings.Index(doc, "}") {
		t.Errorf("5 tokens with a limit of 4: %v, want them refused at the last one", err)
	}
	if _, err := ParseExecutable("{"+strings.Repeat("a ", 1_000_000)+"}", 15_000); err == nil {
		t.Error("a million tokens with a limit of 15,000 parse")
	}
}

// TestTree: what the tree holds of each part of a document, with the offset
// where it starts.
func TestTree(t *testing.T) {
	src := `query Q($v: [Int!] = [1]) @d { x: f(a: $v) @i(if: true) { ...F ... on T { g } } } fragment F on U { h }`
	d, err := ParseExecutable(src, 0)
	if err != nil {
		t.Fatal(err)
	}
	if d.Source != src {
		t.Error("Source is not the text")
	}
	at := func(off int, want string) {
		t.Helper()
		if !strings.HasPrefix(src[off:], want) {
			t.Errorf("offset %d is before %q, want %q", off, src[off:min(len(src), off+10)], want)
		}
	}
	op := &d.Operations[0]
	at(op.Offset, "query Q")
	v := &op.Variables[0]
	at(v.Offset, "$v: [")
	if v.Name != "v" || v.Type.String() != "[Int!]" || v.Type.Named() != "Int" || v.Type.NonNull || !v.Type.Elem.NonNull || v.Default.Kind != ListValue {
		t.Errorf("variable = %+v of type %s", v, v.Type)
	}
	at(v.Type.Offset, "[Int")
	at(v.Default.List[0].Offset, "1]")
	at(op.Directives[0].Offset, "@d")
	f := &op.Selections[0]
	at(f.Offset, "x: f")
	if f.Kind != Field || f.Alias != "x" || f.Name != "f" || f.ResponseKey() != "x" || f.Arguments[0].Value.Kind != VariableValue || f.Arguments[0].Value.Text != "v" {
		t.Errorf("field = %+v", f)
	}
	at(f.Arguments[0].Offset, "a: $v")
	if i := FindDirective(f.Directives, "i"); i == nil || i.Argument("if") == nil || i.Argument("if").Text != "true" || i.Argument("unless") != nil {
		t.Errorf("directive @i = %+v", i)
	}
	if FindDirective(f.Directives, "x") != nil {
		t.Error("FindDirective finds a directive that is not there")
	}
	s, in := &f.Selections[0], &f.Selections[1]
	at(s.Offset, "...F")
	at(in.Offset, "... on T")
	if s.Kind != Spread || s.Name != "F" || in.Kind != Inline || in.Name != "T" || in.Selections[0].ResponseKey() != "g" {
		t.Errorf("selections = %+v, %+v", s, in)
	}
	fr := d.Fragment("F")
	if fr == nil || fr.On != "U" || d.Fragment("G") != nil {
		t.Fatalf("Fragment(F) = %+v", fr)
	}
	at(fr.Offset, "fragment F")
}

// TestPositionOf: lines end at any of the three line ends, and columns count
// characters.
func TestPositionOf(t *testing.T) {
	const src = "aé\nb\r\nc\rd"
	for _, c := range []struct{ off, line, column int }{
		{-1, 1, 1}, {0, 1, 1}, {1, 1, 2}, {3, 1, 3}, {4, 2, 1}, {5, 2, 2}, {6, 2, 3}, {7, 3, 1}, {8, 3, 2}, {9, 4, 1}, {10, 4, 2}, {99, 4, 2},
	} {
		if got := PositionOf(src, c.off); got != (Position{c.line, c.column}) {
			t.Errorf("PositionOf(%d) = %v, want %d:%d", c.off, got, c.line, c.column)
		}
	}
}

// TestPositionOffset: a place leads back to the offset it was made of, and one
// that the text does not have to the end of its line or of the text.
func TestPositionOffset(t *testing.T) {
	const src = "aé\nb\r\nc\rd"
	for _, c := range []struct{ line, column, off int }{
		{0, 0, 0},
		{1, 1, 0},
		{1, 2, 1},
		{1, 3, 3},
		{2, 1, 4},
		{2, 2, 5},
		{3, 1, 7},
		{3, 2, 8},
		{4, 1, 9},
		{4, 2, 10},
		{1, 9, 3},
		{2, 3, 5},
		{4, 9, 10},
		{9, 1, 10},
	} {
		if got := (Position{c.line, c.column}).Offset(src); got != c.off {
			t.Errorf("Position{%d, %d}.Offset = %d, want %d", c.line, c.column, got, c.off)
		}
	}
}

// TestIsName: a name is one or more ASCII letters, digits and underscores,
// no digit first.
func TestIsName(t *testing.T) {
	for s, want := range map[string]bool{"a": true, "_": true, "A9_z": true, "": false, "9a": false, "a-b": false, "é": false, "a b": false, "aé": false} {
		if got := IsName(s); got != want {
			t.Errorf("IsName(%q) = %v, want %v", s, got, want)
		}
	}
}
