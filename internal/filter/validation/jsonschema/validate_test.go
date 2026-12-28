// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonschema

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"

	sjs "github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
)

// decodeInstance decodes body as the Filter does.
func decodeInstance(t testing.TB, body string) any {
	t.Helper()
	v, _, err := jsonval.Decode([]byte(body), jsonval.Options{MapObjects: true})
	if err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return v
}

// TestValidateKeywordLocation checks that the detail names the
// absolute keyword location (references resolved) of the first failing
// leaf in pointer order, never instance data.
func TestValidateKeywordLocation(t *testing.T) {
	for _, tc := range []struct {
		name, schema, body, want string
	}{
		{"type", `{"type":"object"}`, `[]`, "/type"},
		{"false root", `false`, `1`, ""},
		{"false property", `{"properties":{"secret":false}}`, `{"secret":1}`, "/properties/secret"},
		{"first of several properties", `{"properties":{"b":{"type":"string"},"a":{"type":"string"},"c":{"minimum":3}}}`, `{"c":1,"b":1,"a":1}`, "/properties/a/type"},
		{"required before a sibling", `{"required":["x"],"properties":{"y":{"type":"string"}}}`, `{"y":1}`, "/properties/y/type"},
		{"required", `{"required":["x"]}`, `{}`, "/required"},
		{"additionalProperties", `{"additionalProperties":false}`, `{"leaked-name":1}`, "/additionalProperties"},
		{"reference resolved", `{"$defs":{"pos":{"type":"integer","minimum":0}},"properties":{"n":{"$ref":"#/$defs/pos"}}}`, `{"n":-1}`, "/$defs/pos/minimum"},
		{"not", `{"not":{"type":"string"}}`, `"x"`, "/not"},
		{"oneOf matched twice", `{"oneOf":[{"type":"integer"},{"minimum":0}]}`, `1`, "/oneOf"},
		{"anyOf leaves", `{"anyOf":[{"type":"string"},{"type":"boolean"}]}`, `1`, "/anyOf/0/type"},
		{"items by numeric order", `{"prefixItems":[true,true,true,true,true,true,true,true,true,true,true,{"type":"string"}],"items":{"type":"string"}}`, `[0,1,2,3,4,5,6,7,8,9,10,11,12]`, "/items/type"},
		{"allOf numeric order", `{"allOf":[true,true,{"maximum":1},true,true,true,true,true,true,true,{"minimum":5}]}`, `3`, "/allOf/2/maximum"},
		{"propertyNames", `{"propertyNames":{"maxLength":3}}`, `{"toolong":1}`, "/propertyNames/maxLength"},
		{"pointer escapes", `{"properties":{"a/b":{"properties":{"~":{"type":"null"}}}}}`, `{"a/b":{"~":1}}`, "/properties/a~1b/properties/~0/type"},
		{"embedded resource", `{"$id":"https://example.com/r","$defs":{"x":{"$id":"x.json","maxLength":1}},"$ref":"x.json"}`, `"ab"`, "/$defs/x/maxLength"},
		{"uniqueItems", `{"uniqueItems":true}`, `[1,1.0]`, "/uniqueItems"},
		{"const", `{"const":{"a":[1]}}`, `{"a":[2]}`, "/const"},
		// The library keeps the legacy dependencies keyword under draft
		// 2020-12 and names it "dependency" in its errors.
		{"dependencies array", `{"dependencies":{"a":["b"]}}`, `{"a":1}`, "/dependencies/a"},
		{"dependencies schema", `{"dependencies":{"a":{"required":["b"]}}}`, `{"a":1}`, "/dependencies/a/required"},
		// It keeps the draft 2019-09 $recursiveRef too, enforced statically
		// as $ref is, since no compiled schema may have a $recursiveAnchor
		// of true (doc.go); a string $recursiveAnchor changes nothing.
		{"recursive reference", `{"$recursiveRef":"#/x","x":{"type":"string"}}`, `5`, "/x/type"},
		{"recursive reference to the root", `{"$recursiveAnchor":"a","items":{"$recursiveRef":"#"},"type":"array","maxItems":1}`, `[[1,2]]`, "/maxItems"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := mustCompile(t, tc.schema)
			v := decodeInstance(t, tc.body)
			for range 20 {
				got, ok := s.Validate(v)
				if ok || got != tc.want {
					t.Fatalf("Validate(%s) = %q, %v, want %q, false", tc.body, got, ok, tc.want)
				}
			}
		})
	}
}

// keywordPointer returns the absolute keyword location of one error as a
// JSON Pointer into the document, as the location walk (locationOf) makes
// it: the location of the schema that failed plus the failing keyword.
func keywordPointer(e *sjs.ValidationError) (string, bool) {
	loc, kw, ok := keywordParts(e)
	if !ok {
		return "", false
	}
	return keywordAt(loc, kw)
}

// TestKeywordPointer covers the error shapes the location walk maps,
// including ones Validate only meets in unusual trees (the keyword
// location of a refusal).
func TestKeywordPointer(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  *sjs.ValidationError
		want string
		ok   bool
	}{
		{"nil kind", &sjs.ValidationError{SchemaURL: baseURL + "#"}, "", false},
		{"reference", &sjs.ValidationError{SchemaURL: baseURL + "#/a", ErrorKind: &kind.Reference{Keyword: "$ref", URL: baseURL + "#/$defs/x"}}, "/$defs/x", true},
		{"not", &sjs.ValidationError{SchemaURL: baseURL + "#/p", ErrorKind: &kind.Not{}}, "/p/not", true},
		{"outside", &sjs.ValidationError{SchemaURL: "https://json-schema.org/draft/2020-12/schema#", ErrorKind: &kind.Type{}}, "", false},
		{"keyword", &sjs.ValidationError{SchemaURL: baseURL + "#/properties/a%20b", ErrorKind: &kind.MinLength{}}, "/properties/a b/minLength", true},
		{"dependencies", &sjs.ValidationError{SchemaURL: baseURL + "#", ErrorKind: &kind.Dependency{Prop: "a/b"}}, "/dependencies/a~1b", true},
	} {
		got, ok := keywordPointer(tc.err)
		if got != tc.want || ok != tc.ok {
			t.Errorf("%s: keywordPointer = %q, %v, want %q, %v", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}

// TestValidateWithin covers the bounds a caller holding an untrusted value,
// such as an AI tool input, applies to it through ValidateWithin:
// it refuses as filter.ErrTooLarge, before the library runs, a value whose
// validation may hold more than the working-set limit, take more than the
// work limit, or nest past the nesting limit, and otherwise validates as
// Handle does.
func TestValidateWithin(t *testing.T) {
	s := mustCompile(t, recordsSchema)
	valid := decodeInstance(t, records(10))
	if loc, ok, err := s.ValidateWithin(valid, testLimit); !ok || loc != "" || err != nil {
		t.Errorf("valid: %q, %v, %v", loc, ok, err)
	}
	failing := decodeInstance(t, strings.Replace(records(10), `"qty":1,`, `"qty":0,`, 1))
	if loc, ok, err := s.ValidateWithin(failing, testLimit); ok || loc != "/$defs/item/properties/qty/minimum" || err != nil {
		t.Errorf("failing: %q, %v, %v", loc, ok, err)
	}
	if loc, ok, err := s.ValidateWithin(decodeInstance(t, `[{"sku":"x","qty":1e1001}]`), testLimit); ok || loc != "" || err != nil {
		t.Errorf("a number out of range: %q, %v, %v, want not ok at the root", loc, ok, err)
	}
	// A failing value whose location pass does not fit: the root. A limit
	// below MinScaledLimit has its working-set limit.
	_, scan := scanBody(t, s, records(1000))
	failingBody := strings.Replace(records(1000), `"qty":1,`, `"qty":0,`, 1)
	failing = decodeInstance(t, failingBody)
	if _, fs := scanBody(t, s, failingBody); fs.locateMemory() <= WorkingSetFactor*MinScaledLimit || scan.decideMemory() > WorkingSetFactor*MinScaledLimit {
		t.Fatalf("the location pass holds %d, the decision pass %d, want them past and within %d", fs.locateMemory(), scan.decideMemory(), WorkingSetFactor*MinScaledLimit)
	}
	if loc, ok, err := s.ValidateWithin(failing, 1000); ok || loc != "" || err != nil {
		t.Errorf("a location pass over the limit: %q, %v, %v, want not ok at the root", loc, ok, err)
	}
	// A failing value whose decision pass fits the work limit, but not
	// with the location pass and its walk, is not ok at the root, and the
	// location pass does not run.
	walkSchema, walkBody := walkCase()
	ws := mustCompile(t, walkSchema)
	wv, wscan := scanBody(t, ws, walkBody)
	wscan.workLimit = limitsOf(0).work
	if wscan.workOver() || !wscan.locateOver() || wscan.locateMemory() > limitsOf(0).workingSet {
		t.Fatalf("the walk case: work over %v, location over %v, location memory %d", wscan.workOver(), wscan.locateOver(), wscan.locateMemory())
	}
	if loc, ok, err := ws.ValidateWithin(wv, 0); ok || loc != "" || err != nil {
		t.Errorf("a location pass and walk over the work limit: %.40q, %v, %v, want not ok at the root", loc, ok, err)
	}
	for _, tc := range []struct {
		name, schema, body string
		rawLimit           int64
		want               error
	}{
		{"working set", `{"items":` + oneOfConsts(8) + `}`, denseArray(20000, `"x"`, 0), 1000, errWorkingSetTooLarge},
		{"work", allOfRefs(800, `{"minProperties":0}`), wideObject(3000), testLimit, errWorkTooLarge},
		{"nesting", richText, quotes(12), 0, errNestingTooDeep},
	} {
		_, ok, err := mustCompile(t, tc.schema).ValidateWithin(decodeInstance(t, tc.body), tc.rawLimit)
		if ok || !errors.Is(err, tc.want) || !errors.Is(err, filter.ErrTooLarge) {
			t.Errorf("%s: %v, %v, want %v", tc.name, ok, err, tc.want)
		}
	}
}

// TestValidateReserved covers the reservation of a caller on the request path,
// such as the arguments of a tool call: what the value and the pass that runs
// hold is reserved before the library runs, an accepted value keeps its own
// part until its caller drops it, every refusal leaves nothing reserved, and a
// value that does not fit is refused as Handle refuses a body.
func TestValidateReserved(t *testing.T) {
	s := mustCompile(t, recordsSchema)
	decode := func(t *testing.T, body string) (any, int64) {
		t.Helper()
		v, cost, err := jsonval.Decode([]byte(body), jsonval.Options{MapObjects: true})
		if err != nil {
			t.Fatal(err)
		}
		return v, cost
	}
	failingBody := strings.Replace(records(1000), `"qty":1,`, `"qty":0,`, 1)

	t.Run("an accepted value stays reserved", func(t *testing.T) {
		body := records(10)
		v, cost := decode(t, body)
		_, scan := scanBody(t, s, body)
		x := &recordingExchange{Exchange: &filtertest.Exchange{}}
		var asked int64
		x.onReserve = func(n int64) { asked += n }
		held, loc, ok, err := s.ValidateReserved(v, cost, testLimit, x)
		if !ok || loc != "" || err != nil {
			t.Fatalf("ValidateReserved = %q, %v, %v, want it accepted", loc, ok, err)
		}
		if want := cost + scan.extra; held != want || x.Budget.Reserved != want {
			t.Errorf("held %d, reserved %d, want the %d bytes of the value", held, x.Budget.Reserved, want)
		}
		if want := held + scan.decideMemory(); asked != want {
			t.Errorf("reserved %d while it ran, want %d with the working set", asked, want)
		}
		x.Release(held)
		if x.Budget.Reserved != 0 {
			t.Errorf("%d bytes left after the release of held", x.Budget.Reserved)
		}
	})
	t.Run("a refused value leaves nothing", func(t *testing.T) {
		v, cost := decode(t, failingBody)
		_, scan := scanBody(t, s, failingBody)
		x := &recordingExchange{Exchange: &filtertest.Exchange{}}
		var asked int64
		x.onReserve = func(n int64) { asked += n }
		held, loc, ok, err := s.ValidateReserved(v, cost, testLimit, x)
		if ok || loc != "/$defs/item/properties/qty/minimum" || err != nil {
			t.Errorf("ValidateReserved = %q, %v, %v, want the failing keyword", loc, ok, err)
		}
		if want := cost + scan.extra + scan.locateMemory(); scan.locateMemory() <= scan.decideMemory() || asked != want {
			t.Errorf("reserved %d while it ran, want %d with the location pass", asked, want)
		}
		if held != 0 || x.Budget.Reserved != 0 {
			t.Errorf("held %d, %d bytes left, want none", held, x.Budget.Reserved)
		}
	})
	t.Run("no room for the location pass", func(t *testing.T) {
		v, cost := decode(t, failingBody)
		x := &recordingExchange{Exchange: &filtertest.Exchange{}, reserveErr: filter.ErrBudget, reserveFrom: 2}
		held, loc, ok, err := s.ValidateReserved(v, cost, testLimit, x)
		if held != 0 || ok || loc != "" || err != nil || x.calls != 2 || x.Budget.Reserved != 0 {
			t.Errorf("ValidateReserved = %d, %q, %v, %v after %d reservations, %d bytes left, want not ok at the root", held, loc, ok, err, x.calls, x.Budget.Reserved)
		}
		// A location pass past the working-set limit never asks for room.
		x = &recordingExchange{Exchange: &filtertest.Exchange{}}
		if _, loc, ok, err := s.ValidateReserved(v, cost, 1000, x); ok || loc != "" || err != nil || x.calls != 1 || x.Budget.Reserved != 0 {
			t.Errorf("a location pass over the limit: %q, %v, %v after %d reservations, %d bytes left", loc, ok, err, x.calls, x.Budget.Reserved)
		}
	})
	t.Run("a number out of range", func(t *testing.T) {
		v, cost := decode(t, `[{"sku":"x","qty":1e1001}]`)
		x := &recordingExchange{Exchange: &filtertest.Exchange{}}
		if held, loc, ok, err := s.ValidateReserved(v, cost, testLimit, x); held != 0 || ok || loc != "" || err != nil || x.calls != 0 {
			t.Errorf("ValidateReserved = %d, %q, %v, %v after %d reservations, want not ok at the root before any", held, loc, ok, err, x.calls)
		}
	})
	t.Run("no room for the value", func(t *testing.T) {
		v, cost := decode(t, records(10))
		for name, reason := range map[string]error{"the budget": filter.ErrBudget, "another error": errors.New("boom")} {
			x := &recordingExchange{Exchange: &filtertest.Exchange{}, reserveErr: reason}
			held, _, ok, err := s.ValidateReserved(v, cost, testLimit, x)
			if held != 0 || ok || !errors.Is(err, filter.ErrBudget) || !errors.Is(err, reason) || x.Budget.Reserved != 0 {
				t.Errorf("%s: ValidateReserved = %d, %v, %v, %d bytes left, want filter.ErrBudget", name, held, ok, err, x.Budget.Reserved)
			}
		}
	})
	for _, tc := range []struct {
		name, schema, body string
		cost, rawLimit     int64
		want               error
	}{
		{"working set", `{"items":` + oneOfConsts(8) + `}`, denseArray(20000, `"x"`, 0), 0, 1000, errWorkingSetTooLarge},
		{"work", allOfRefs(800, `{"minProperties":0}`), wideObject(3000), 0, testLimit, errWorkTooLarge},
		{"nesting", richText, quotes(12), 0, 0, errNestingTooDeep},
		{"reservation", recordsSchema, records(10), ReservationFactor * testLimit, testLimit, errReservationTooLarge},
		{"a decoder's charge past the largest number", recordsSchema, records(10), math.MaxInt64, testLimit, errReservationTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := &recordingExchange{Exchange: &filtertest.Exchange{}}
			held, _, ok, err := mustCompile(t, tc.schema).ValidateReserved(decodeInstance(t, tc.body), tc.cost, tc.rawLimit, x)
			if held != 0 || ok || !errors.Is(err, tc.want) || !errors.Is(err, filter.ErrTooLarge) || x.calls != 0 {
				t.Errorf("ValidateReserved = %d, %v, %v after %d reservations, want %v before any", held, ok, err, x.calls, tc.want)
			}
		})
	}
}

// TestValidateExactNumbers checks that numbers stay literal, so values
// beyond a double and large integers validate exactly.
func TestValidateExactNumbers(t *testing.T) {
	for _, tc := range []struct {
		schema, body string
		ok           bool
	}{
		{`{"maximum":1e400}`, `1e400`, true},
		{`{"maximum":1e400}`, `1.0000000000000001e400`, false},
		{`{"exclusiveMaximum":1e308}`, `1e400`, false},
		{`{"multipleOf":10}`, `12345678901234567890`, true},
		{`{"multipleOf":10}`, `12345678901234567891`, false},
		{`{"type":"integer"}`, `12345678901234567890`, true},
		{`{"type":"integer"}`, `1.5e1`, true},
		{`{"type":"integer"}`, `1.25e1`, false},
		{`{"maximum":9007199254740992}`, `9007199254740993`, false},
		{`{"multipleOf":0.01}`, `19.99`, true},
	} {
		s := mustCompile(t, tc.schema)
		if _, ok := s.Validate(decodeInstance(t, tc.body)); ok != tc.ok {
			t.Errorf("schema %s, body %s: ok = %v, want %v", tc.schema, tc.body, ok, tc.ok)
		}
	}
}

// TestValidateNumberBounds checks that the exported Validate applies
// the number bounds (proposed, package documentation) before the
// library, which panics on an exponent past about 10^6: a number the
// library would parse outside the bounds is not ok at the root,
// without panicking, while one it never parses validates.
func TestValidateNumberBounds(t *testing.T) {
	s := mustCompile(t, `{"maximum":10,"properties":{"id":{"type":"string"}}}`)
	if loc, ok := s.Validate(json.Number("1e9999999999")); ok || loc != "" {
		t.Errorf("Validate(1e9999999999) = %q, %v, want not ok at the root", loc, ok)
	}
	if _, ok := s.Validate(map[string]any{"note": json.Number("1e9999999999")}); !ok {
		t.Error("a number no keyword parses was refused")
	}
}

// TestValidateMapModel checks that the decoder's data model is the one the
// library expects: json.Number, map[string]any, []any.
func TestValidateMapModel(t *testing.T) {
	s := mustCompile(t, `{"type":"object","properties":{"n":{"type":"number"},"l":{"type":"array"}}}`)
	if _, ok := s.Validate(map[string]any{"n": json.Number("1"), "l": []any{}}); !ok {
		t.Error("the decoded data model does not validate")
	}
}

// walkCase is a failing body whose error tree the location walk reads: a
// dense array of 40,000 items failing at two locations under
// 120,000-byte $defs names, reached through anchors, that differ only at
// their end, which the walk compares in full.
func walkCase() (schema, body string) {
	long := strings.Repeat("n", 120000)
	schema = `{"type":"array","items":{"anyOf":[{"$ref":"#a"},{"$ref":"#b"}]},"$defs":{"` + long + `a":{"$anchor":"a","type":"integer"},"` +
		long + `b":{"$anchor":"b","type":"integer"}}}`
	return schema, denseArray(40000, `"x"`, 0)
}

// TestHandleLocationWalk covers the location pass's walk over the error
// tree, which reads every leaf's location, so its work grows with the
// leaves times the length of the location: uncharged, and with nothing to
// stop it, a 160 KB body failing under a 250,000-byte $defs name would
// hold Handle for 23 s. The scan charges the walk walkWork per error
// unit; when the decision pass, the location pass and the walk do not fit
// the work limit together, the body is refused with DetailMismatch alone,
// as when the request ends during the walk. Through Factory.Build and
// Handle at the 10 MiB default.
func TestHandleLocationWalk(t *testing.T) {
	schema, body := walkCase()
	f := buildFilter(t, schema, 0)
	_, scan := scanBody(t, f.schema, body)
	if leaves := int64(2 * 40000); scan.walk < leaves*120000 {
		t.Errorf("the walk is charged %d, less than %d leaves of 120,000 bytes", scan.walk, leaves)
	}
	scan.workLimit = f.limits.work
	if got := detailOf(t, handle(t, f, body)); got != DetailMismatch || !scan.locateOver() || scan.workOver() {
		t.Errorf("Handle(%d failing items under long locations) = %q, want DetailMismatch alone", 40000, got)
	}
	// A few items fit: the location of the first failing leaf, cut back to
	// the longest ancestor within maxDetailLocation.
	small := denseArray(300, `"x"`, 0)
	if got := detailOf(t, handle(t, f, small)); got != DetailMismatch+" at /$defs" {
		t.Errorf("Handle(300 failing items) = %.60q, want the location", got)
	}
	// A long dependentRequired key lengthens every location the walk
	// reads under it.
	long := strings.Repeat("k", 10000)
	if _, scan := scanBody(t, mustCompile(t, `{"items":{"dependentRequired":{"`+long+`":["b"]}}}`), denseArray(10, `{"`+long+`":1}`, 0)); scan.walk < 10*2*10000 {
		t.Errorf("10 failing items under a 10,000-byte key: the walk is charged %d", scan.walk)
	}
	// So does a dependencies key.
	if _, scan := scanBody(t, mustCompile(t, `{"items":{"dependencies":{"`+long+`":["b"]}}}`), denseArray(10, `{"`+long+`":1}`, 0)); scan.walk < 10*2*10000 {
		t.Errorf("10 failing items under a 10,000-byte dependencies key: the walk is charged %d", scan.walk)
	}
	// The request ends during the walk, after Handle's and the location
	// pass's checks: the decision alone.
	x, _ := exchange("application/json", []byte(small))
	if got := detailOf(t, f.Handle(&endingContext{Context: t.Context(), live: 2}, phase.OnRequestBody, x)); got != DetailMismatch {
		t.Errorf("context ended during the walk: %.60q, want DetailMismatch alone", got)
	}
}
