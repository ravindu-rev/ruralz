// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package diag

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/corpus"
)

// Tests for the diagnostic model, key-aware paths, the text form and the
// JSON form with its sort and cap. FuzzHumanPath covers path printing
// (diag.Path is the only path type).

// cmExample is the pair of diagnostics of docs/architecture/02-configuration-model.md
// "Diagnostics and source map".
func cmExample() List {
	return List{
		{
			Code: "RZ-CFG-009", Severity: SeverityError,
			Location: Location{File: "routes/orders-summary.yaml", Line: 23, Column: 19},
			Resource: &ResourceID{Kind: "Route", Name: "orders-summary"},
			Path:     Path{Field("spec"), Field("composition"), Field("steps"), Keyed("name", "stock"), Field("upstream")},
			Message:  `Upstream "inventroy" not found`,
			Hint:     `did you mean "inventory"?`,
		},
		{
			Code: "RZ-CFG-019", Severity: SeverityError,
			Location: Location{File: "routes/cart-grpc.yaml", Line: 11, Column: 7},
			Resource: &ResourceID{Kind: "Route", Name: "cart-grpc"},
			Path:     Path{Field("spec"), Field("excludePolicies"), Keyed("name", "ratelimit-global")},
			Message:  "cannot exclude a Policy with overridable: false",
			Related:  []Related{{Location: Location{File: "policies/common.yaml", Line: 46, Column: 3}, Message: "declared in"}},
		},
	}
}

// goldenPair is one run's diagnostics as the golden corpus pins them, in
// both forms.
type goldenPair struct {
	// name is the JSON file's path relative to the corpus directory.
	name       string
	json, text []byte
	// list is the JSON form read back.
	list List
}

// goldenPairs returns every pair of diagnostics files of the golden corpus
// (docs/engineering/03-testing-and-quality-strategy.md "Golden tests"),
// which pins what the configuration pipeline writes: each golden entry's
// diagnostics/<render>.json and .txt at every level, and each negative
// fixture's expected.json and expected.txt. The corpus is the one golden
// corpus of pipeline outputs, so this package keeps no copy of them. The
// pairs hold every part of a diagnostic and every shape of a list
// (checkCoverage), so neither form can drop one unnoticed.
func goldenPairs(t *testing.T) []goldenPair {
	t.Helper()
	c, err := corpus.Default()
	if err != nil {
		t.Fatal(err)
	}
	var out []goldenPair
	add := func(name string, js, text []byte) {
		l, err := decodeJSON(js)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		out = append(out, goldenPair{name: name, json: js, text: text, list: l})
	}
	for i := range c.Entries {
		e := &c.Entries[i]
		switch e.Kind {
		case corpus.Golden:
			for j := range e.Levels {
				l := &e.Levels[j]
				for _, f := range l.Files {
					stem, ok := strings.CutSuffix(f.Name, ".json")
					if !ok || !strings.HasPrefix(f.Name, "diagnostics/") {
						continue
					}
					text, ok := l.File(stem + ".txt")
					if !ok {
						t.Fatalf("%s/%s/%s has no text form beside it", e.Name, corpus.LevelDir(l.N), f.Name)
					}
					add(e.Name+"/"+corpus.LevelDir(l.N)+"/"+f.Name, f.Data, text)
				}
			}
		case corpus.Negative:
			if e.Expected == nil || e.ExpectedText == nil {
				t.Fatalf("%s lacks %s or %s", e.Name, corpus.ExpectedFile, corpus.ExpectedTextFile)
			}
			add(e.Name+"/"+corpus.ExpectedFile, e.Expected, e.ExpectedText)
		case corpus.JSONSubset:
			// A JSON subset pair renders without diagnostics and pins none.
		}
	}
	checkCoverage(t, out)
	return out
}

// checkCoverage fails t unless the pairs hold every shape of a list (empty,
// and more than one diagnostic in list order) and every part of a
// diagnostic the forms write: a resource, a key-aware path with keyed and
// index elements, a location without a line, a warning, a hint, related
// locations and an Environment.
func checkCoverage(t *testing.T, pairs []goldenPair) {
	t.Helper()
	have := map[string]bool{}
	mark := func(part string, holds bool) {
		if holds {
			have[part] = true
		}
	}
	for _, p := range pairs {
		mark("an empty list", len(p.list) == 0)
		mark("a list of two diagnostics or more", len(p.list) > 1)
		for _, d := range p.list {
			mark("a resource", d.Resource != nil)
			mark("a location without a line", d.File != "" && d.Line == 0)
			mark("a warning", d.Severity == SeverityWarning)
			mark("a hint", d.Hint != "")
			mark("related locations", len(d.Related) > 0)
			mark("an Environment", d.Environment != "")
			for _, e := range d.Path {
				mark("a keyed path element", e.Kind == ElemKeyed)
				mark("an index path element", e.Kind == ElemIndex)
			}
		}
	}
	for _, part := range []string{
		"an empty list", "a list of two diagnostics or more", "a resource", "a location without a line", "a warning",
		"a hint", "related locations", "an Environment", "a keyed path element", "an index path element",
	} {
		if !have[part] {
			t.Errorf("no diagnostics pair of the golden corpus holds %s", part)
		}
	}
}

// decodeJSON reads a whole JSON form, a bare array, back into a List with
// Diagnostic.UnmarshalJSON: anything after the array is an error.
func decodeJSON(data []byte) (List, error) {
	if !bytes.HasPrefix(data, []byte("[")) {
		return nil, errors.New("not an array")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	var out List
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	if tok, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("data after the array: %v", tok)
	}
	return out, nil
}

// TestGoldenText checks the text form against every pair of the golden
// corpus: WriteText of the JSON form read back writes the text file's
// bytes, one line per diagnostic in list order with location, severity,
// code, resource, key-aware path, message, hint, related locations and
// Environment. With TestGoldenJSON it shows the JSON form lossless on
// every diagnostic the corpus pins.
func TestGoldenText(t *testing.T) {
	for _, p := range goldenPairs(t) {
		var buf bytes.Buffer
		if err := WriteText(&buf, p.list); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(buf.Bytes(), p.text) {
			t.Errorf("%s: WriteText =\n%s\nwant\n%s", p.name, buf.Bytes(), p.text)
		}
	}
}

// TestGoldenJSON checks the JSON form against every pair of the golden
// corpus: WriteJSON of the JSON form read back writes its bytes again, a
// bare array with members in order, a two-space indent, no HTML escaping
// and a final newline.
func TestGoldenJSON(t *testing.T) {
	for _, p := range goldenPairs(t) {
		var buf bytes.Buffer
		if err := WriteJSON(&buf, p.list); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(buf.Bytes(), p.json) {
			t.Errorf("%s: WriteJSON =\n%s\nwant\n%s", p.name, buf.Bytes(), p.json)
		}
	}
}

// everyForm returns a diagnostic holding every member of the JSON form and
// every element form of a path.
func everyForm() Diagnostic {
	return Diagnostic{
		Code: "RZ-CFG-005", Severity: SeverityWarning,
		Location: Location{File: "a.yaml", Line: 2, Column: 3},
		Resource: &ResourceID{Kind: "Route", Name: "r"},
		Path: Path{
			Field("spec"), Field("a.b"), Index(4), Keyed("name", "x y"), Item("GET"), Item(json.Number("7")),
			Item(true), Item(json.RawMessage(`{"a":[1,2]}`)),
		},
		Message: "m <&>", Hint: "h", Environment: "prod",
		Related: []Related{{Location: Location{File: "b.yaml", Line: 1}, Message: "declared in"}},
	}
}

// TestUnmarshalJSON checks the reader of the JSON form: WriteJSON's array
// reads back to the list written, every element form of a path included,
// and what WriteJSON never writes is refused.
func TestUnmarshalJSON(t *testing.T) {
	l := List{everyForm()}
	var buf bytes.Buffer
	if err := WriteJSON(&buf, l); err != nil {
		t.Fatal(err)
	}
	got, err := decodeJSON(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, l) {
		t.Errorf("decodeJSON(WriteJSON(l)) =\n%+v\nwant\n%+v", got, l)
	}
	for _, bad := range []string{
		``, `{}`, `null`, `[] []`, `[null]`,
		`[{"code":"RZ-CFG-005","message":"m"}]`,
		`[{"code":"RZ-CFG-005","severity":"fatal","message":"m"}]`,
		`[{"code":"RZ-CFG-005","severity":"error","message":"m","extra":1}]`,
		`[{"code":"RZ-CFG-005","severity":"error","message":"m","path":[{"a":"b","c":"d"}]}]`,
		`[{"code":"RZ-CFG-005","severity":"error","message":"m","path":[{"name":1}]}]`,
		`[{"code":"RZ-CFG-005","severity":"error","message":"m","path":[1.5]}]`,
		`[{"code":"RZ-CFG-005","severity":"error","message":"m","path":[null]}]`,
		`[{"code":"RZ-CFG-005","severity":"error","message":"m","path":"spec"}]`,
	} {
		if _, err := decodeJSON([]byte(bad)); err == nil {
			t.Errorf("decodeJSON(%q) = nil error", bad)
		}
	}
}

// TestSignatureFailedIsNotShown: that a signature did not pass is for the audit
// log, so it changes neither form of a diagnostic.
func TestSignatureFailedIsNotShown(t *testing.T) {
	d := everyForm()
	d.SignatureFailed = true
	if got, want := string(d.AppendText(nil)), string(everyForm().AppendText(nil)); got != want {
		t.Errorf("AppendText = %s, want %s", got, want)
	}
	if got, want := string(encodeNoHTML(t, d)), string(encodeNoHTML(t, everyForm())); got != want {
		t.Errorf("MarshalJSON = %s, want %s", got, want)
	}
}

// encodeNoHTML encodes v as the log sink does: encoding/json without HTML
// escaping, which json.Marshal would add around a Marshaler's output.
func encodeNoHTML(t *testing.T, v any) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		t.Fatal(err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

// TestMarshalJSONOneMember checks the one-line form log records carry
// (docs/architecture/03-data-plane.md "Activation"): MarshalJSON writes the
// member WriteJSON writes for the diagnostic, compact and without HTML
// escaping, and a list of them reads back losslessly.
func TestMarshalJSONOneMember(t *testing.T) {
	d := everyForm()
	got := encodeNoHTML(t, d)
	var full bytes.Buffer
	if err := WriteJSON(&full, List{d}); err != nil {
		t.Fatal(err)
	}
	var want bytes.Buffer
	if err := json.Compact(&want, bytes.TrimSuffix(bytes.TrimPrefix(bytes.TrimSpace(full.Bytes()), []byte("[")), []byte("]"))); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want.Bytes()) {
		t.Errorf("json.Marshal(d) = %s\nwant %s", got, want.Bytes())
	}
	// The escape encoding/json writes for "<" with HTML escaping on.
	escaped := []byte{'\\', 'u', '0', '0', '3', 'c'}
	if bytes.Contains(got, escaped) || bytes.ContainsAny(got, "\n") {
		t.Errorf("json.Marshal(d) = %s: escaped HTML or spans lines", got)
	}
	l := List{d, cmExample()[0], cmExample()[1], {Code: "RZ-CFG-045", Message: "fault"}}
	var back List
	if err := json.Unmarshal(encodeNoHTML(t, l), &back); err != nil {
		t.Fatal(err)
	}
	var a, b bytes.Buffer
	for _, w := range []func(io.Writer, List) error{WriteText, WriteJSON} {
		a.Reset()
		b.Reset()
		if err := w(&a, l); err != nil {
			t.Fatal(err)
		}
		if err := w(&b, back); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(a.Bytes(), b.Bytes()) {
			t.Errorf("read back, the list writes\n%s\nwritten, it writes\n%s", b.Bytes(), a.Bytes())
		}
	}
}

func TestWriteJSONEmptyAndEscaping(t *testing.T) {
	for _, l := range []List{nil, {}} {
		var buf bytes.Buffer
		if err := WriteJSON(&buf, l); err != nil {
			t.Fatal(err)
		}
		if buf.String() != "[]\n" {
			t.Fatalf("WriteJSON(empty) = %q, want \"[]\\n\"", buf.String())
		}
	}
	var buf bytes.Buffer
	err := WriteJSON(&buf, List{{Code: "RZ-CFG-013", Severity: SeverityWarning, Message: "<a> & <b>", Environment: "prod"}})
	if err != nil {
		t.Fatal(err)
	}
	want := "[\n  {\n    \"code\": \"RZ-CFG-013\",\n    \"severity\": \"warning\",\n    \"message\": \"<a> & <b>\",\n    \"environment\": \"prod\"\n  }\n]\n"
	if buf.String() != want {
		t.Fatalf("WriteJSON = %q, want %q (no HTML escaping, empty members omitted)", buf.String(), want)
	}

	// Paths follow the same rule as every other member: no HTML escaping.
	buf.Reset()
	err = WriteJSON(&buf, List{{Code: "RZ-CFG-005", Severity: SeverityError, Path: Path{Field("a<b"), Keyed("name", "x&y"), Item(">")}, Message: "m"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, esc := range []string{`\u003c`, `\u003e`, `\u0026`} {
		if strings.Contains(buf.String(), esc) {
			t.Fatalf("WriteJSON HTML-escaped a path: %s", buf.String())
		}
	}
}

func TestSeverity(t *testing.T) {
	tests := []struct {
		s    Severity
		want string
	}{{SeverityError, "error"}, {SeverityWarning, "warning"}, {0, "error"}}
	for _, tt := range tests {
		if got := tt.s.String(); got != tt.want {
			t.Errorf("Severity(%d).String() = %q, want %q", tt.s, got, tt.want)
		}
		b, err := tt.s.MarshalText()
		if err != nil || string(b) != tt.want {
			t.Errorf("Severity(%d).MarshalText() = %q, %v", tt.s, b, err)
		}
	}
	// Compare tells errors, of whatever number, from warnings alone.
	for _, tt := range []struct {
		a, b Severity
		want int
	}{
		{SeverityError, SeverityWarning, -1},
		{SeverityWarning, SeverityError, 1},
		{0, SeverityWarning, -1},
		{SeverityError, 0, 0},
		{SeverityWarning, SeverityWarning, 0},
	} {
		if got := tt.a.Compare(tt.b); got != tt.want {
			t.Errorf("Severity(%d).Compare(%d) = %d, want %d", tt.a, tt.b, got, tt.want)
		}
	}
}

func TestPathString(t *testing.T) {
	// Fields joined by ".", non-identifier fields ["<json>"], keyed
	// [k=v], set items [item=v], atomic [n]; values that are not bare
	// are JSON-quoted.
	tests := []struct {
		name string
		p    Path
		want string
	}{
		{"empty", nil, ""},
		{"fields", Path{Field("spec"), Field("routes")}, "spec.routes"},
		{"identifier characters", Path{Field("_a$b-c9"), Field("$ref")}, "_a$b-c9.$ref"},
		{"field starting with a digit", Path{Field("spec"), Field("9lives")}, `spec["9lives"]`},
		{"field with a dot", Path{Field("metadata"), Field("labels"), Field("ruralz.io/tier")}, `metadata.labels["ruralz.io/tier"]`},
		{"leading non-identifier field", Path{Field("a b"), Field("c")}, `["a b"].c`},
		{"empty field", Path{Field("")}, `[""]`},
		{"field with a quote", Path{Field(`a"b`)}, `["a\"b"]`},
		{"index", Path{Field("spec"), Field("hosts"), Index(0), Field("x")}, "spec.hosts[0].x"},
		{"keyed bare", Path{Field("routes"), Keyed("name", "checkout")}, "routes[name=checkout]"},
		{"keyed bare punctuation", Path{Keyed("name", "a_b./:@*-9")}, "[name=a_b./:@*-9]"},
		{"keyed quoted", Path{Keyed("name", "a b")}, `[name="a b"]`},
		{"keyed empty", Path{Keyed("name", "")}, `[name=""]`},
		{"keyed html", Path{Keyed("name", "<x>")}, `[name="<x>"]`},
		{"item string", Path{Field("capabilities"), Item("request.body.read")}, "capabilities[item=request.body.read]"},
		{"item quoted", Path{Item("GET /x")}, `[item="GET /x"]`},
		{"item number", Path{Item(json.Number("42"))}, "[item=42]"},
		{"item bool", Path{Item(true)}, "[item=true]"},
		{"item object", Path{Item(json.RawMessage(`{"a":1}`))}, `[item={"a":1}]`},
		{"item unencodable", Path{Item(func() {})}, "[item=?]"},
		{"item nil", Path{Item(nil)}, "[item=null]"},
		{"example", Path{Field("spec"), Field("composition"), Field("steps"), Keyed("name", "stock"), Field("upstream")}, "spec.composition.steps[name=stock].upstream"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.p.String(); got != tt.want {
				t.Fatalf("String = %s, want %s", got, tt.want)
			}
		})
	}
}

// TestPathStringFieldIsJSON checks the path form of a field that is not an
// identifier: it is written ["<json string>"], so the bracket contents are
// valid JSON decoding to the field name, quoted like keyed values, for
// control characters, DEL, invalid UTF-8 (U+FFFD, as encoding/json writes
// it), astral non-printables and line separators too. Such names reach paths
// from JSON files or YAML double-quoted escapes (unknown fields, labels).
func TestPathStringFieldIsJSON(t *testing.T) {
	tests := []struct {
		name  string
		field string
		// want is the exact form; "" leaves the bytes to the encoder (an
		// invalid byte is written as U+FFFD or as its \ufffd escape,
		// depending on the encoding/json implementation) and checks only
		// validity and the decoded string.
		want string
		// decoded is the string the bracket contents decode to.
		decoded string
	}{
		{"control character", "a\x01", `["a\u0001"]`, "a\x01"},
		{"bell", "a\a", `["a\u0007"]`, "a\a"},
		{"DEL", "a\x7f", "[\"a\x7f\"]", "a\x7f"},
		{"invalid UTF-8", "a\xff", "", "a\ufffd"},
		{"astral non-printable", "a\U000e0001", "[\"a\U000e0001\"]", "a\U000e0001"},
		{"line separator", "a\u2028", `["a\u2028"]`, "a\u2028"},
		{"newline", "a\nb", `["a\nb"]`, "a\nb"},
		{"html", "<&>", `["<&>"]`, "<&>"},
		{"quote and backslash", `a"\b`, `["a\"\\b"]`, `a"\b`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Path{Field(tt.field)}.String()
			if tt.want != "" && got != tt.want {
				t.Fatalf("String = %s, want %s", got, tt.want)
			}
			inner, ok := strings.CutPrefix(got, "[")
			inner, ok2 := strings.CutSuffix(inner, "]")
			if !ok || !ok2 || !json.Valid([]byte(inner)) {
				t.Fatalf("bracket contents %q are not valid JSON", inner)
			}
			var dec string
			if err := json.Unmarshal([]byte(inner), &dec); err != nil || dec != tt.decoded {
				t.Fatalf("bracket contents decode to %q (%v), want %q", dec, err, tt.decoded)
			}
			// The same string quotes alike as a field and as a keyed value.
			keyed := Path{Keyed("name", tt.field)}.String()
			if want := "[name=" + inner + "]"; keyed != want {
				t.Fatalf("keyed form %s, want %s", keyed, want)
			}
		})
	}
}

func TestPathMarshalJSON(t *testing.T) {
	p := Path{
		Field("spec"), Field("steps"), Keyed("name", "stock"), Index(2),
		Item("request.body.read"), Item(json.Number("1.5")), Item(false), Item(json.RawMessage(`{"b":[1,2]}`)),
	}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	want := `["spec","steps",{"name":"stock"},2,{"item":"request.body.read"},{"item":1.5},{"item":false},{"item":{"b":[1,2]}}]`
	if string(b) != want {
		t.Fatalf("MarshalJSON = %s, want %s", b, want)
	}
	if b, _ := json.Marshal(Path{}); string(b) != "[]" {
		t.Fatalf("empty path = %s, want []", b)
	}
}

func TestPathAppend(t *testing.T) {
	base := make(Path, 1, 8)
	base[0] = Field("spec")
	a := base.Append(Field("a"))
	b := base.Append(Field("b"), Index(1))
	if len(base) != 1 {
		t.Fatalf("Append modified its receiver: %v", base)
	}
	if a.String() != "spec.a" || b.String() != "spec.b[1]" {
		t.Fatalf("Append aliased: a=%s b=%s", a, b)
	}
}

func TestAppendText(t *testing.T) {
	// Absent parts are omitted; "-" for no file; <file> alone when the
	// line is unknown; messages are single-line.
	res := &ResourceID{Kind: "Gateway", Name: "main"}
	tests := []struct {
		name string
		d    Diagnostic
		want string
	}{
		{"no file", Diagnostic{Code: "RZ-CFG-016", Severity: SeverityError, Message: "no Gateway"}, "- error RZ-CFG-016: no Gateway"},
		{"file only", Diagnostic{Code: "RZ-CFG-001", Severity: SeverityError, Location: Location{File: "a.yaml", Column: 3}, Message: "m"}, "a.yaml error RZ-CFG-001: m"},
		{"file and line", Diagnostic{Code: "RZ-CFG-001", Severity: SeverityError, Location: Location{File: "a.yaml", Line: 4}, Message: "m"}, "a.yaml:4 error RZ-CFG-001: m"},
		{"resource without path", Diagnostic{Code: "RZ-CFG-016", Severity: SeverityError, Location: Location{File: "ruralz.yaml", Line: 1, Column: 1}, Resource: res, Message: "m"}, "ruralz.yaml:1:1 error RZ-CFG-016 Gateway/main: m"},
		{"path without resource", Diagnostic{Code: "RZ-CFG-005", Severity: SeverityError, Path: Path{Field("spec")}, Message: "m"}, "- error RZ-CFG-005 spec: m"},
		{"warning with environment", Diagnostic{Code: "RZ-CFG-025", Severity: SeverityWarning, Message: "deprecated", Environment: "prod"}, "- warning RZ-CFG-025: deprecated [environment=prod]"},
		{"newlines escaped", Diagnostic{Code: "RZ-CFG-014", Severity: SeverityError, Message: "a\nb\r\nc", Hint: "h\nh", Related: []Related{{Message: "r\nr"}}}, `- error RZ-CFG-014: a\nb\r\nc (h\nh) (r\nr -)`},
		{"two related", Diagnostic{Code: "RZ-CFG-008", Severity: SeverityError, Message: "duplicate", Related: []Related{
			{Location: Location{File: "a.yaml", Line: 1, Column: 1}, Message: "first in"},
			{Location: Location{File: "b.yaml", Line: 2}, Message: "also in"},
		}}, "- error RZ-CFG-008: duplicate (first in a.yaml:1:1) (also in b.yaml:2)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := string(tt.d.AppendText(nil))
			if got != tt.want {
				t.Fatalf("AppendText =\n%s\nwant\n%s", got, tt.want)
			}
			if strings.ContainsAny(got, "\r\n") {
				t.Fatalf("text form spans lines: %q", got)
			}
		})
	}
}

type failWriter struct{ n int }

func (w *failWriter) Write(p []byte) (int, error) {
	if w.n == 0 {
		return 0, errors.New("disk full")
	}
	w.n--
	return len(p), nil
}

func TestWriteTextError(t *testing.T) {
	w := &failWriter{n: 1}
	if err := WriteText(w, cmExample()); err == nil || err.Error() != "disk full" {
		t.Fatalf("WriteText = %v, want the writer's error", err)
	}
	if err := WriteJSON(&failWriter{}, cmExample()); err == nil {
		t.Fatal("WriteJSON ignored the writer's error")
	}
}

func TestSortOrder(t *testing.T) {
	// (environment, file, line, column, code, path, message).
	d := func(env, file string, line, col int, code string, path Path, msg string) Diagnostic {
		return Diagnostic{Environment: env, Location: Location{File: file, Line: line, Column: col}, Code: code, Path: path, Message: msg, Severity: SeverityError}
	}
	want := List{
		d("", "", 0, 0, "RZ-CFG-016", nil, "m"),
		d("", "a.yaml", 1, 1, "RZ-CFG-005", nil, "m"),
		d("", "a.yaml", 1, 2, "RZ-CFG-005", nil, "m"),
		d("", "a.yaml", 2, 1, "RZ-CFG-002", nil, "m"),
		d("", "a.yaml", 2, 1, "RZ-CFG-005", Path{Field("a")}, "m"),
		d("", "a.yaml", 2, 1, "RZ-CFG-005", Path{Field("b")}, "a"),
		d("", "a.yaml", 2, 1, "RZ-CFG-005", Path{Field("b")}, "b"),
		d("", "b.yaml", 1, 1, "RZ-CFG-001", nil, "m"),
		d("dev", "a.yaml", 1, 1, "RZ-CFG-001", nil, "m"),
		d("prod", "", 0, 0, "RZ-CFG-001", nil, "m"),
	}
	got := slices.Clone(want)
	slices.Reverse(got)
	got[0], got[3] = got[3], got[0]
	got.Sort()
	for i := range want {
		if string(got[i].AppendText(nil)) != string(want[i].AppendText(nil)) {
			t.Fatalf("position %d: %s, want %s", i, got[i].AppendText(nil), want[i].AppendText(nil))
		}
	}
}

func TestHasErrorsAndFirstError(t *testing.T) {
	// Only warnings (RZ-CFG-013, -025) let a Revision through; every other
	// severity, the zero value included, is an error, exactly as
	// Severity.String prints it.
	warn := Diagnostic{Code: "RZ-CFG-013", Severity: SeverityWarning}
	tests := []struct {
		name      string
		l         List
		hasErrors bool
		first     string
	}{
		{"empty", List{}, false, ""},
		{"nil", nil, false, ""},
		{"warnings only", List{warn, {Code: "RZ-CFG-025", Severity: SeverityWarning}}, false, ""},
		{"errors after a warning", List{warn, {Code: "RZ-CFG-009", Severity: SeverityError}, {Code: "RZ-CFG-005", Severity: SeverityError}}, true, "RZ-CFG-009"},
		{"zero severity is an error", List{{Code: "RZ-CFG-005"}}, true, "RZ-CFG-005"},
		{"zero severity after a warning", List{warn, {Code: "RZ-CFG-006"}}, true, "RZ-CFG-006"},
		{"unknown severity is an error", List{{Code: "RZ-CFG-007", Severity: Severity(9)}}, true, "RZ-CFG-007"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.l.HasErrors(); got != tt.hasErrors {
				t.Errorf("HasErrors = %v, want %v", got, tt.hasErrors)
			}
			if got := tt.l.FirstErrorCode(); got != tt.first {
				t.Errorf("FirstErrorCode = %q, want %q", got, tt.first)
			}
			if d, ok := tt.l.FirstError(); d.Code != tt.first || ok != tt.hasErrors {
				t.Errorf("FirstError = %+v, %v, want %q, %v", d, ok, tt.first, tt.hasErrors)
			}
			// What blocks must be what prints as "error" (and the reverse).
			for _, d := range tt.l {
				if printed := d.Severity.String() == "error"; printed != (List{d}).HasErrors() {
					t.Errorf("severity %d prints %q but HasErrors = %v", d.Severity, d.Severity, (List{d}).HasErrors())
				}
			}
		})
	}
}

// TestWithout: a run's findings less those its caller reports once: one per
// copy that shared holds, by the whole text of a finding, and the rest in
// their order.
func TestWithout(t *testing.T) {
	at := func(line int, message string) Diagnostic {
		return Diagnostic{Code: "RZ-CFG-005", Severity: SeverityError, Location: Location{File: "a.yaml", Line: line}, Message: message}
	}
	all := List{at(1, "x"), at(1, "x"), at(2, "x"), at(1, "y"), at(3, "z")}
	for _, tt := range []struct {
		name         string
		shared, want List
	}{
		{"nothing is shared", nil, all},
		{"one of two copies", List{at(1, "x")}, List{at(1, "x"), at(2, "x"), at(1, "y"), at(3, "z")}},
		{"both copies and another", List{at(3, "z"), at(1, "x"), at(1, "x")}, List{at(2, "x"), at(1, "y")}},
		{"one that the run does not hold", List{at(9, "x")}, all},
		{"everything", all, List{}},
	} {
		got := all.Without(tt.shared)
		if !slices.EqualFunc(got, tt.want, func(a, b Diagnostic) bool { return string(a.AppendText(nil)) == string(b.AppendText(nil)) }) {
			t.Errorf("%s: Without = %v, want %v", tt.name, got, tt.want)
		}
	}
	if len(all) != 5 || all[0].Message != "x" || all[4].Line != 3 {
		t.Errorf("Without changed its receiver: %v", all)
	}
}

// TestCut cuts a list to a run's cap: errors before warnings, each the first
// in sort order, and one RZ-CFG-001, which is an error only when an error is
// left out. What the same cap cut before counts once and takes no place.
func TestCut(t *testing.T) {
	at := func(s Severity, lines ...int) List {
		var l List
		for _, n := range lines {
			l = append(l, Diagnostic{Code: "RZ-CFG-025", Severity: s, Location: Location{File: "a.yaml", Line: n}, Message: "m"})
		}
		return l
	}
	const (
		stopped = "- error RZ-CFG-001: too many diagnostics; stopped after 3"
		left    = "- warning RZ-CFG-001: too many diagnostics; warnings past 3 diagnostics are left out"
	)
	line := func(s Severity, n int) string {
		return "a.yaml:" + strconv.Itoa(n) + " " + s.String() + " RZ-CFG-025: m"
	}
	const e, w = SeverityError, SeverityWarning
	for _, tt := range []struct {
		name string
		l    List
		max  int
		want []string
	}{
		{"nothing", nil, 3, nil},
		{"up to the cap", slices.Concat(at(w, 3, 1), at(e, 2)), 3, []string{line(w, 1), line(e, 2), line(w, 3)}},
		{"a warning past it", slices.Concat(at(w, 4, 1, 3), at(e, 2)), 3, []string{left, line(w, 1), line(e, 2), line(w, 3)}},
		{"warnings alone", at(w, 5, 4, 3, 2, 1), 3, []string{left, line(w, 1), line(w, 2), line(w, 3)}},
		{"errors after more warnings", slices.Concat(at(w, 1, 2, 3, 4), at(e, 8, 9)), 3, []string{left, line(w, 1), line(e, 8), line(e, 9)}},
		{"errors at the cap", slices.Concat(at(w, 1), at(e, 7, 8, 9)), 3, []string{left, line(e, 7), line(e, 8), line(e, 9)}},
		{"an error past it", slices.Concat(at(w, 1), at(e, 9, 8, 7, 6)), 3, []string{stopped, line(e, 6), line(e, 7), line(e, 8)}},
		{"no cap", at(w, 2, 1), 0, []string{line(w, 1), line(w, 2)}},
		{"a list cut before", slices.Concat(at(w, 1, 2, 3, 4).Cut(3), at(e, 5)), 3, []string{left, line(w, 1), line(w, 2), line(e, 5)}},
		{"two lists cut before", slices.Concat(at(w, 1, 2, 3, 4).Cut(3), at(e, 5, 6, 7, 8).Cut(3)), 3, []string{stopped, line(e, 5), line(e, 6), line(e, 7)}},
		{"a list cut before that fits", slices.Concat(at(e, 5, 6, 7, 8).Cut(3)[:2], at(w, 1)), 3, []string{stopped, line(w, 1), line(e, 5)}},
		{"a list another cap cut", at(w, 1, 2).Cut(1), 3, []string{"- warning RZ-CFG-001: too many diagnostics; warnings past 1 diagnostics are left out", line(w, 1)}},
	} {
		var got []string
		before := slices.Clone(tt.l)
		for _, d := range tt.l.Cut(tt.max) {
			got = append(got, string(d.AppendText(nil)))
		}
		if !slices.Equal(got, tt.want) {
			t.Errorf("%s: Cut(%d) =\n%s\nwant\n%s", tt.name, tt.max, strings.Join(got, "\n"), strings.Join(tt.want, "\n"))
		}
		if !slices.EqualFunc(before, tt.l, func(a, b Diagnostic) bool { return a.Line == b.Line && a.Severity == b.Severity }) {
			t.Errorf("%s: Cut changed its receiver", tt.name)
		}
	}
}

// TestCollectorWarnings: warnings past the cap are left out and never make a
// Collector full, and the errors that follow them are kept.
func TestCollectorWarnings(t *testing.T) {
	c := NewCollector(3)
	for i := range 5000 {
		if !c.Add(Diagnostic{Code: "RZ-CFG-025", Severity: SeverityWarning, Location: Location{File: "a.yaml", Line: i + 1}}) {
			t.Fatalf("warning %d refused", i)
		}
	}
	if c.Full() || len(c.list) != 4 {
		t.Errorf("after 5000 warnings: full %v, %d held, want 4", c.Full(), len(c.list))
	}
	if !c.AddAll(List{{Code: "RZ-CFG-005"}, {Code: "RZ-CFG-006"}, {Code: "RZ-CFG-007"}}) || c.Full() {
		t.Error("the third error is refused")
	}
	l := c.List()
	if len(l) != 4 || !l.HasErrors() || l[0].Code != "RZ-CFG-001" || l[0].Severity != SeverityWarning || l[3].Code != "RZ-CFG-007" {
		t.Errorf("List = %v, want the three errors and a warning that warnings are left out", l)
	}
	if c.Add(Diagnostic{Code: "RZ-CFG-008"}) || !c.Full() || c.List()[0].Severity != SeverityError {
		t.Errorf("the fourth error does not end the run: %v", c.List())
	}
}

func TestCollectorCap(t *testing.T) {
	// On passing the cap, one RZ-CFG-001 "too many diagnostics".
	c := NewCollector(3)
	for i := range 3 {
		if !c.Add(Diagnostic{Code: "RZ-CFG-005", Severity: SeverityError, Location: Location{File: "f.yaml", Line: 3 - i}}) {
			t.Fatalf("Add %d refused below the cap", i)
		}
	}
	if c.Full() {
		t.Fatal("Full before the cap was exceeded")
	}
	if c.Add(Diagnostic{Code: "RZ-CFG-005", Location: Location{File: "z.yaml"}}) {
		t.Fatal("Add past the cap succeeded")
	}
	if c.Add(Diagnostic{Code: "RZ-CFG-006"}) || c.AddAll(List{{Code: "RZ-CFG-006"}}) {
		t.Fatal("Add after Full succeeded")
	}
	if !c.Full() {
		t.Fatal("Full = false after the cap")
	}
	l := c.List()
	if len(l) != 4 {
		t.Fatalf("List has %d diagnostics, want 3 plus the cap error", len(l))
	}
	var caps int
	for _, d := range l {
		if d.Code == "RZ-CFG-001" {
			caps++
			if d.Severity != SeverityError || !strings.HasPrefix(d.Message, "too many diagnostics") {
				t.Fatalf("cap diagnostic = %+v", d)
			}
		}
	}
	if caps != 1 {
		t.Fatalf("%d cap diagnostics, want exactly 1", caps)
	}
	// List is sorted and a copy.
	if l[1].Line != 1 || l[3].Line != 3 {
		t.Fatalf("List is not sorted: %v", l)
	}
	l[0].Code = "changed"
	if c.List()[0].Code == "changed" {
		t.Fatal("List returned the Collector's own slice")
	}
}

func TestCollectorUnlimitedAndConcurrent(t *testing.T) {
	c := NewCollector(0)
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 200 {
				c.Add(Diagnostic{Code: "RZ-CFG-005", Severity: SeverityError, Location: Location{File: fmt.Sprintf("w%d.yaml", w), Line: i + 1}})
			}
		}()
	}
	wg.Wait()
	if c.Full() || len(c.List()) != 1600 {
		t.Fatalf("Full %v, %d diagnostics; want unlimited", c.Full(), len(c.List()))
	}
	if !c.AddAll(List{{Code: "RZ-CFG-005"}, {Code: "RZ-CFG-006"}}) || len(c.List()) != 1602 {
		t.Fatal("AddAll did not add every diagnostic")
	}
	// Deterministic whatever the worker interleaving.
	a, b := c.List(), c.List()
	var ta, tb bytes.Buffer
	_ = WriteText(&ta, a)
	_ = WriteText(&tb, b)
	if !bytes.Equal(ta.Bytes(), tb.Bytes()) {
		t.Fatal("List is not deterministic")
	}
}

func TestNearest(t *testing.T) {
	many := func(n int, s string) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = s
		}
		return out
	}
	tests := []struct {
		name       string
		input      string
		candidates []string
		want       string
		ok         bool
	}{
		{"CM example transposition", "inventroy", []string{"orders", "inventory"}, "inventory", true},
		{"case-insensitive exact first", "GateWay", []string{"gateways", "gateway"}, "gateway", true},
		{"exact beyond the compare cap", "target", append(many(100, "xxxxxx"), "TARGET"), "TARGET", true},
		{"no candidates", "abc", nil, "", false},
		{"short input limit 1", "ab", []string{"ax"}, "ax", true},
		{"short input over limit", "ab", []string{"xy"}, "", false},
		{"length 6 limit 2", "abcdef", []string{"abcxyf"}, "abcxyf", true},
		{"length 6 over limit", "abcdef", []string{"abxyzf"}, "", false},
		{"limit capped at 3", "abcdefghijkl", []string{"abcdefghixyz"}, "abcdefghixyz", true},
		{"limit capped at 3, over", "abcdefghijkl", []string{"abcdefghwxyz"}, "", false},
		{"ties broken by byte order", "cat", []string{"cot", "bat", "cut"}, "bat", true},
		{"smaller distance wins", "config", []string{"confog", "config2x"}, "confog", true},
		{"length difference over 3 skipped", "ab", []string{"abcdef"}, "", false},
		{"at most 64 compared", "zzzz", append(many(64, "aaaa"), "zzza"), "", false},
		{"skipped candidates are not compared", "zzzz", append(many(100, "aaaaaaaaaa"), "zzza"), "zzza", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := Nearest(tt.input, tt.candidates)
			if ok != tt.ok || (ok && got != tt.want) {
				t.Fatalf("Nearest(%q) = %q, %v; want %q, %v", tt.input, got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestOSA(t *testing.T) {
	tests := []struct {
		a, b string
		want int
	}{
		{"", "", 0},
		{"a", "", 1},
		{"", "abc", 3},
		{"abc", "abc", 0},
		{"ab", "ba", 1},
		{"ca", "abc", 3},
		{"kitten", "sitting", 3},
	}
	for _, tt := range tests {
		if got := osa(tt.a, tt.b); got != tt.want {
			t.Errorf("osa(%q, %q) = %d, want %d", tt.a, tt.b, got, tt.want)
		}
	}
}

// decodePath is the reverse of Path.MarshalJSON for round-trip checks:
// strings are fields, integers indexes, {"item":v} set items and any
// other single-member object a keyed entry.
func decodePath(b []byte) (Path, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var raw []any
	if err := dec.Decode(&raw); err != nil {
		return nil, err
	}
	var p Path
	for _, e := range raw {
		switch v := e.(type) {
		case string:
			p = append(p, Field(v))
		case json.Number:
			i, err := strconv.Atoi(string(v))
			if err != nil {
				return nil, err
			}
			p = append(p, Index(i))
		case map[string]any:
			if len(v) != 1 {
				return nil, fmt.Errorf("object element with %d members", len(v))
			}
			for k, x := range v {
				if k == "item" {
					if m, ok := x.(map[string]any); ok {
						raw, _ := json.Marshal(m)
						p = append(p, Item(json.RawMessage(raw)))
					} else {
						p = append(p, Item(x))
					}
					continue
				}
				s, ok := x.(string)
				if !ok {
					return nil, fmt.Errorf("keyed value %T", x)
				}
				p = append(p, Keyed(k, s))
			}
		default:
			return nil, fmt.Errorf("element %T", e)
		}
	}
	return p, nil
}

// validUTF8 replaces each invalid byte with U+FFFD, as encoding/json does.
func validUTF8(s string) string { return string([]rune(s)) }

// checkQuoted asserts that a one-element human path is prefix, then raw
// verbatim when bare, or else a JSON string decoding to validUTF8(raw),
// then suffix.
func checkQuoted(t *testing.T, got, prefix, suffix, raw string, bare bool) {
	t.Helper()
	inner, ok := strings.CutPrefix(got, prefix)
	inner, ok2 := strings.CutSuffix(inner, suffix)
	if !ok || !ok2 {
		t.Fatalf("path %q is not %s...%s", got, prefix, suffix)
	}
	if bare {
		if inner != raw {
			t.Fatalf("bare %q printed as %q", raw, inner)
		}
		return
	}
	var dec string
	if !json.Valid([]byte(inner)) || json.Unmarshal([]byte(inner), &dec) != nil {
		t.Fatalf("quoted %q is not a JSON string: %q", raw, inner)
	}
	if dec != validUTF8(raw) {
		t.Fatalf("quoted %q decodes to %q, want %q", raw, dec, validUTF8(raw))
	}
}

// FuzzHumanPath checks that path printing never panics, the human form is
// one line and the JSON form round-trips.
func FuzzHumanPath(f *testing.F) {
	f.Add([]byte{0, 0, 2, 0}, "spec", "stock", 3)
	f.Add([]byte{0, 3, 4, 5, 6}, "a b", "request.body.read", -1)
	f.Add([]byte{1, 2, 1}, "\n\"\\\xff", "<&>", 1<<40)
	f.Add([]byte{0, 2}, "a\x01\x7f\xff\U000e0001", "b\a\xfe\u2028", 0)
	f.Fuzz(func(t *testing.T, kinds []byte, s1, s2 string, n int) {
		if len(kinds) > 32 {
			kinds = kinds[:32]
		}
		// Key fields are schema member names, never "item".
		keyFields := []string{"name", "port", "key", "id"}
		keyField := keyFields[uint(n)%uint(len(keyFields))]
		var p Path
		for i, k := range kinds {
			switch k % 7 {
			case 0:
				p = append(p, Field(validUTF8(s1)))
			case 1:
				p = append(p, Index(n+i))
			case 2:
				p = append(p, Keyed(keyField, validUTF8(s1)))
			case 3:
				p = append(p, Item(validUTF8(s2)))
			case 4:
				p = append(p, Item(k&8 != 0))
			case 5:
				p = append(p, Item(json.Number(strconv.Itoa(n))))
			case 6:
				raw, err := json.Marshal(map[string]string{validUTF8(s1): validUTF8(s2)})
				if err != nil {
					t.Fatal(err)
				}
				p = append(p, Item(json.RawMessage(raw)))
			}
		}
		// On raw input too, a non-identifier field and a non-bare keyed
		// value are valid JSON strings, whatever bytes they hold.
		if field := (Path{Field(s1)}).String(); isFieldName(s1) {
			if field != s1 {
				t.Fatalf("identifier field %q printed as %q", s1, field)
			}
		} else {
			checkQuoted(t, field, "[", "]", s1, false)
		}
		checkQuoted(t, Path{Keyed(keyField, s2)}.String(), "["+keyField+"=", "]", s2, isBare(s2))

		human := p.String()
		if strings.ContainsAny(human, "\r\n") {
			t.Fatalf("human path spans lines: %q", human)
		}
		if human != p.String() {
			t.Fatal("human path is not deterministic")
		}
		b, err := p.MarshalJSON()
		if err != nil {
			t.Fatal(err)
		}
		back, err := decodePath(b)
		if err != nil {
			t.Fatalf("decode %s: %v", b, err)
		}
		if back.String() != human || len(back) != len(p) {
			t.Fatalf("round trip %s -> %s, want %s", b, back, human)
		}
		b2, err := back.MarshalJSON()
		if err != nil || !bytes.Equal(b, b2) {
			t.Fatalf("JSON round trip %s -> %s (%v)", b, b2, err)
		}
	})
}

// TestCompact bounds the findings a record keeps, errors before warnings and
// both in their order, and says what it leaves out: a record has an error
// exactly when its list has one.
func TestCompact(t *testing.T) {
	many := func(s Severity, n int) List {
		var l List
		for i := range n {
			l = append(l, Diagnostic{Code: "RZ-CFG-013", Severity: s, Location: Location{File: "a.yaml", Line: i + 1, Column: 1}, Message: strings.Repeat("x", 80)})
		}
		return l
	}
	l := many(SeverityWarning, 5000)
	const limit = 256 << 10
	missing := List{{Code: "RZ-CFG-009", Severity: SeverityError, Location: Location{File: "z.yaml", Line: 1}, Message: "missing"}}
	for _, tc := range []struct {
		name string
		l    List
		last Severity
		errs int
	}{
		{"warnings", l, SeverityWarning, 0},
		{"an error after them", slices.Concat(l, missing), SeverityWarning, 1},
		{"an error between them", slices.Concat(l[:4000], missing, l[4000:]), SeverityWarning, 1},
		{"errors", slices.Concat(l[:10], many(SeverityError, 5000)), SeverityError, -1},
	} {
		b, err := tc.l.Compact(limit)
		var got List
		if err != nil || len(b) > limit+300 || len(b) < limit-300 || bytes.ContainsRune(b, '\n') {
			t.Fatalf("%s: %d bytes, %v", tc.name, len(b), err)
		}
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatal(err)
		}
		last := got[len(got)-1]
		if want := fmt.Sprintf("too many diagnostics to record: %d of %d are left out", len(tc.l)-len(got)+1, len(tc.l)); last.Code != "RZ-CFG-001" || last.Severity != tc.last || last.Message != want {
			t.Errorf("%s end with %+v, want %v %q", tc.name, last, tc.last, want)
		}
		errs := 0
		for i, d := range got[:len(got)-1] {
			if d.Severity == SeverityError {
				errs++
			}
			if i > 0 && d.File == got[i-1].File && d.Line <= got[i-1].Line {
				t.Fatalf("%s: line %d comes after line %d", tc.name, d.Line, got[i-1].Line)
			}
		}
		if tc.errs < 0 {
			tc.errs = len(got) - 1
		}
		if errs != tc.errs {
			t.Errorf("%s: %d errors among %d findings, want %d", tc.name, errs, len(got)-1, tc.errs)
		}
	}
	mixed := slices.Concat(l[:2], missing, l[2:3])
	b, err := mixed.Compact(limit)
	var got List
	if err != nil || json.Unmarshal(b, &got) != nil || !slices.EqualFunc(got, mixed, func(a, b Diagnostic) bool { return a.Line == b.Line && a.Message == b.Message }) {
		t.Errorf("Compact within the limit = %s, %v", b, err)
	}
	if b, err := List(nil).Compact(limit); b != nil || err != nil {
		t.Errorf("no findings encode as %s, %v", b, err)
	}
}
