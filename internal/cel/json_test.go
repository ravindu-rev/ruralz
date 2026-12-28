// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package cel

import (
	"errors"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// bodyVars returns an activation whose request body is v.
func bodyVars(v expr.Value) *expr.Vars {
	vars := testVars()
	vars.Request.Body = v
	return vars
}

// TestDecodeJSONReadsInCEL checks the decoded values CEL sees: integers
// within int64 as int, other numbers as double, keys in ascending order.
func TestDecodeJSONReadsInCEL(t *testing.T) {
	c := newCompiler(t)
	v, _, err := c.DecodeJSON([]byte(`{"b": 1, "a": 9007199254740993, "f": 1.5, "e": 1e3, "s": "x", "n": null, "l": [true]}`), 0, nil)
	if err != nil {
		t.Fatalf("DecodeJSON: %v", err)
	}
	cases := []string{
		`request.body.map(k, k) == ["a", "b", "e", "f", "l", "n", "s"]`,
		`request.body.a == 9007199254740993 && type(request.body.a) == int`,
		`type(request.body.f) == double && type(request.body.e) == double && request.body.e == 1000.0`,
		`request.body.s == "x" && request.body.n == null && request.body.l[0]`,
	}
	for _, src := range cases {
		got, err := mustProgram(t, c, at(expr.PlaceAuthzCELRule), src).EvalBool(bodyVars(v))
		if err != nil || !got {
			t.Errorf("%q = %v, %v; want true", src, got, err)
		}
	}
}

// TestDecodeJSONIsStrict checks that invalid UTF-8 and a repeated member
// name at any depth are errors, and that the returned value then fails an
// expression that reads it with KindBody.
func TestDecodeJSONIsStrict(t *testing.T) {
	c := newCompiler(t)
	cases := map[string]struct {
		data []byte
		kind error
	}{
		"duplicate name":        {[]byte(`{"a": 1, "a": 2}`), jsonval.ErrDuplicateName},
		"nested duplicate name": {[]byte(`{"x": {"model": "a", "model": "b"}}`), jsonval.ErrDuplicateName},
		"invalid UTF-8":         {[]byte("{\"a\": \"\xff\"}"), jsonval.ErrInvalidUTF8},
		"not JSON":              {[]byte(`{"a": }`), jsonval.ErrSyntax},
	}
	prg := mustProgram(t, c, at(expr.PlaceAuthzCELRule), `request.body.a == 1`)
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			v, _, err := c.DecodeJSON(tc.data, 0, nil)
			if !errors.Is(err, tc.kind) {
				t.Fatalf("DecodeJSON error = %v, want %v", err, tc.kind)
			}
			if errors.Is(err, expr.ErrTooLarge) {
				t.Errorf("a malformed body reads as too large: %v", err)
			}
			_, evalErr := prg.EvalBool(bodyVars(v))
			var ee *expr.EvalError
			if !errors.As(evalErr, &ee) || ee.Kind != expr.KindBody {
				t.Errorf("reading the failed body = %v, want KindBody", evalErr)
			}
		})
	}
}

// TestDecodeJSONLimit checks that a document past the limit fails with
// expr.ErrTooLarge and leaves nothing reserved, and that the limit counts by
// jsonval's cost model: what the document costs is enough.
func TestDecodeJSONLimit(t *testing.T) {
	c := newCompiler(t)
	data := []byte(`{"items": ["a", "b", "c", "d"], "total": 12}`)
	_, cost, err := jsonval.Decode(data, jsonval.Options{MapObjects: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.DecodeJSON(data, cost, nil); err != nil {
		t.Errorf("DecodeJSON at its cost of %d: %v", cost, err)
	}
	l := &allocs.Ledger{}
	v, held, err := c.DecodeJSON(data, cost-1, l)
	if !errors.Is(err, expr.ErrTooLarge) || !errors.Is(err, jsonval.ErrTooLarge) {
		t.Errorf("DecodeJSON past its limit = %v, want expr.ErrTooLarge", err)
	}
	if held != 0 || l.Reserved != 0 || v == nil {
		t.Errorf("held %d, reserved %d, value %v; want nothing held and a value that fails", held, l.Reserved, v)
	}
}

// flatObject returns a JSON object of n members.
func flatObject(n int) []byte {
	b := []byte{'{'}
	for i := range n {
		if i > 0 {
			b = append(b, ',')
		}
		b = strconv.AppendInt(append(b, '"'), int64(i), 10)
		b = append(b, `":1`...)
	}
	return append(b, '}')
}

// TestDecodeJSONBudget checks that a budget without room for a document ends the
// decode with its own error, which reads neither as a document that is too large
// nor as one that is no JSON, and gets everything back; what fits stays reserved.
func TestDecodeJSONBudget(t *testing.T) {
	c := newCompiler(t)
	errNoRoom := errors.New("no room")
	data := flatObject(5000)
	open := &allocs.Ledger{}
	v, held, err := c.DecodeJSON(data, 0, open)
	if err != nil || open.Reserved != held {
		t.Fatalf("DecodeJSON = %v, held %d with %d reserved", err, held, open.Reserved)
	}
	prg := mustProgram(t, c, at(expr.PlaceAuthzCELRule), `request.body["17"] == 1`)
	if ok, err := prg.EvalBool(bodyVars(v)); err != nil || !ok {
		t.Errorf("reading the body = %v, %v", ok, err)
	}
	refused := 0
	for limit := int64(1); limit <= open.Peak; limit += open.Peak / 100 {
		l := &allocs.Ledger{Limit: limit, Refusal: errNoRoom}
		v, held, err := c.DecodeJSON(data, 0, l)
		if l.Peak > limit || l.Reserved != held {
			t.Errorf("limit %d: up to %d reserved, %d in the end for %d", limit, l.Peak, l.Reserved, held)
		}
		if err == nil {
			continue
		}
		refused++
		if err != errNoRoom || held != 0 { //nolint:errorlint // the error of the budget itself, not one that wraps it
			t.Errorf("limit %d: %v, held %d; want the budget's error and nothing held", limit, err, held)
		}
		var ee *expr.EvalError
		if _, err := prg.EvalBool(bodyVars(v)); !errors.As(err, &ee) || ee.Kind != expr.KindBody {
			t.Errorf("limit %d: reading the body = %v, want KindBody", limit, err)
		}
	}
	if refused == 0 {
		t.Error("no budget was too small")
	}
}

// TestLongNumberAsText checks that an expression makes the short text of its value of a
// number, for a header, a path or a key, however long the number is written, and that
// this takes nothing in proportion to what was written.
func TestLongNumberAsText(t *testing.T) {
	c := newCompiler(t)
	v, _, err := c.DecodeJSON([]byte(`{"n":1.`+strings.Repeat("0", 1<<20)+`e1}`), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	prg, iss := c.NewBuilder(nil, expr.InputCaps{}).Compile(transformValueSite(expr.ResultString), `"n=" + string(request.body.n)`)
	if prg == nil {
		t.Fatalf("Compile = %+v", iss)
	}
	vars, text := bodyVars(v), ""
	took := allocs.Least(3, func() { text, err = prg.EvalString(vars) })
	if err != nil || text != "n=10" {
		t.Errorf("the text is %.20q, %v; want n=10", text, err)
	}
	if took > 16<<10 {
		t.Errorf("the text of a number of 1 MiB takes %d bytes", took)
	}
}

// TestDecodeJSONHoldsWhatItReserves checks that what stays reserved for a document
// covers its values and the list of names that an expression makes to go through
// an object in order, or that writing it makes, and that the heap in use never
// passes what is reserved while the document is decoded.
func TestDecodeJSONHoldsWhatItReserves(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes what small allocations take")
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	const noise = 4 << 10
	c := newCompiler(t)
	data := flatObject(50000)
	prg := mustProgram(t, c, at(expr.PlaceAuthzCELRule), `request.body.exists(k, k != "none")`)
	l := &allocs.Ledger{Heap: allocs.Watch()}
	var (
		v    expr.Value
		held int64
	)
	values := allocs.Held(func() (tree any) {
		var err error
		if v, held, err = c.DecodeJSON(data, 0, l); err != nil {
			t.Fatal(err)
		}
		return v
	})
	if l.Heap.Over > noise {
		t.Errorf("the heap was %d bytes above what was reserved", l.Heap.Over)
	}
	dst := make([]byte, 0, len(data))
	vars := bodyVars(v)
	for name, f := range map[string]func() error{
		"an ordered walk": func() error { _, err := prg.EvalBool(vars); return err },
		"writing it":      func() error { _, err := v.AppendBody(dst); return err },
	} {
		_ = f() // The first evaluation fills the pools.
		var err error
		if took := int64(allocs.Bytes(func() { err = f() })); err != nil || values+took > held+noise { //nolint:gosec // G115: a few megabytes.
			t.Errorf("%s: %v: %d bytes beside the %d of the values, %d are reserved", name, err, took, values, held)
		}
	}
	runtime.KeepAlive(data)
}
