// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"slices"
	"strings"
	"testing"

	"github.com/open-policy-agent/opa/v1/ast"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
)

// The primes of xxHash64.
const (
	prime1 uint64 = 11400714785074694791
	prime2 uint64 = 14029467366897019727
	prime3 uint64 = 1609587929392839161
	prime4 uint64 = 9650029242287828579
	prime5 uint64 = 2870177450012600261
)

// inverse returns the number that takes a product with the odd number x back.
func inverse(x uint64) uint64 {
	y := x
	for range 6 {
		y *= 2 - x*y
	}
	return y
}

// textsWithHash returns n different texts of 16 letters, digits and signs whose xxHash64
// is hash, as a client makes them: the first half of a text is a number, and the second
// one is what leads from there to the hash.
func textsWithHash(hash uint64, n int) []string {
	unshift := func(x uint64, by int) uint64 {
		y := x
		for range 64 / by {
			y = x ^ y>>by
		}
		return y
	}
	step := func(h, half uint64) uint64 {
		return bits.RotateLeft64(h^bits.RotateLeft64(half*prime2, 31)*prime1, 27)*prime1 + prime4
	}
	i1, i2, i3 := inverse(prime1), inverse(prime2), inverse(prime3)
	last := unshift(unshift(unshift(hash, 32)*i3, 29)*i2, 33)
	last = bits.RotateLeft64((last-prime4)*i1, -27)
	texts := make([]string, 0, n)
	var text [16]byte
	for i := 0; len(texts) < n; i++ {
		copy(text[:], fmt.Sprintf("%08x", i))
		first := step(prime5+16, binary.LittleEndian.Uint64(text[:8]))
		binary.LittleEndian.PutUint64(text[8:], bits.RotateLeft64((last^first)*i1, -31)*i2)
		if !slices.ContainsFunc(text[8:], func(c byte) bool { return c <= ' ' || c > '~' || c == '"' || c == '\\' }) {
			texts = append(texts, string(text[:]))
		}
	}
	return texts
}

// quoted returns the texts as those of JSON strings, each followed by what comes after.
func quoted(texts []string, after string) string {
	parts := make([]string, len(texts))
	for i, text := range texts {
		parts[i] = `"` + text + `"` + after
	}
	return strings.Join(parts, ",")
}

// ordinary returns n texts whose hashes nobody chose.
func ordinary(n int) []string {
	texts := make([]string, n)
	for i := range texts {
		texts[i] = fmt.Sprintf("name %d", i)
	}
	return texts
}

// TestCostlyRequestsDoNotDecide sends bodies and claims with which OPA would compute for
// longer than it looks for its deadline. They cannot decide, before anything is reserved
// for them, and requests that are next to them decide. Where the Rego does not read them,
// each of them decides.
func TestCostlyRequestsDoNotDecide(t *testing.T) {
	const hash = 1 << 40
	same := textsWithHash(hash, 200)
	for _, text := range same {
		if got := uint64(ast.String(text).Hash()); got != hash { //nolint:gosec // G115: the bits of a hash.
			t.Fatalf("%q has the hash %d, want %d", text, got, uint64(hash))
		}
	}
	var pairs, seconds []string // Two texts for each of 100 hashes in a row.
	for i := range uint64(100) {
		two := textsWithHash(hash+i, 2)
		pairs, seconds = append(pairs, two[0]), append(seconds, two[1])
	}
	pairs = append(pairs, seconds...)
	many := ordinary(5000)
	digits := strings.Repeat("7", maxDigits)
	for name, tt := range map[string]struct {
		body string
		err  error
	}{
		"longest number":                {`[` + digits + `]`, nil},
		"longer number":                 {`[` + digits + `0]`, errDigits},
		"longer fraction":               {`[0.` + digits + `]`, errDigits},
		"largest exponent":              {`[1e4299,1E-4299,10e+4298]`, nil},
		"larger exponent":               {`{"a":[{"b":1e4300}]}`, errDigits},
		"smaller exponent":              {`[1.5e-4300]`, errDigits},
		"exponent past an integer":      {`[1e99999999999999999999999999]`, errDigits},
		"as many zeros as may be":       {list(1724, "1e308"), nil},
		"more zeros":                    {list(1725, "1e308"), errDigits},
		"many digits, all written":      {list(200, digits), nil},
		"many ordinary numbers":         {list(50000, "1.5e-7"), nil},
		"names of one hash":             {`{` + quoted(same, ":1") + `,` + quoted(many, ":1") + `}`, errHashes},
		"names of one hash, apart":      {`[{` + quoted(same[:100], ":1") + `},[{` + quoted(many, ":1") + `},{` + quoted(same[100:], ":1") + `}]]`, errHashes},
		"texts of one hash":             {`[` + quoted(same, "") + `,` + quoted(many, "") + `]`, errHashes},
		"texts of hashes in a row":      {`[` + quoted(many, "") + `,` + quoted(pairs, "") + `]`, errHashes},
		"few texts of one hash":         {`[` + quoted(same[:maxNear], "") + `,` + quoted(many, "") + `]`, nil},
		"nothing but texts of one hash": {`[` + quoted(same[:maxNear+2], "") + `]`, errHashes},
		"one text many times":           {list(5000, `"`+same[0]+`"`), nil},
		"ordinary texts":                {`[` + quoted(ordinary(100000), "") + `]`, nil},
		"objects with the same names":   {list(5000, `{"id":"a","name":"b"}`), nil},
	} {
		t.Run(name, func(t *testing.T) {
			rec := &decisions{}
			onBody := withBody(t, tt.body)
			onClaims := vars(t)
			onClaims.Auth = &expr.Auth{Method: filter.MethodJWT, Claims: celtest.JSON(t, `{"a":`+tt.body+`}`)}
			for reads, v := range map[string]*expr.Vars{"input.request.body": onBody, "input.auth.claims.a": onClaims} {
				p := phase.OnRequestHeaders
				if v == onBody {
					p = phase.OnRequestBody
				}
				decide := func(rego string) (filter.Result, int) {
					x := exchange(v, nil)
					f := build(t, Factory{}, env(t, "package ruralz\nallow if "+rego, nil, phase.Set(1<<p), rec))
					return f.Handle(t.Context(), p, x), x.Budget.Calls
				}
				if res, calls := decide("input.route.name == \"orders\""); res.Outcome != filter.Continue || calls != 0 {
					t.Errorf("Rego that does not read %s: %+v after %d reservations, want an allow without one", reads, res, calls)
				}
				res, calls := decide(reads + " == 0")
				if tt.err == nil {
					if res.Outcome != filter.Respond {
						t.Errorf("%s: %+v, want a denial", reads, res)
					}
					continue
				}
				ee, ok := errors.AsType[*evalError](res.Err)
				if res.Outcome != filter.CannotDecide || !ok || ee.ErrorType() != errTypeInput || !errors.Is(ee, tt.err) || calls != 0 {
					t.Errorf("%s: %+v after %d reservations, want %v without one", reads, res, calls, tt.err)
				}
			}
		})
	}
}

// TestPlacesAreSecret checks that a client would have to know the secret of a Filter,
// which is its own, to hide texts of one hash: by one between each two of them that takes
// the place of the last.
func TestPlacesAreSecret(t *testing.T) {
	const hash, secret, other = 1 << 40, 0x9e3779b97f4a7c15, 0xc2b2ae3d27d4eb4f
	place := func(hash int) uint64 {
		return uint64(hash>>nearBits) * secret >> (64 - lastBits) //nolint:gosec // G115: the bits of a hash.
	}
	hiding := slices.DeleteFunc(ordinary(200000), func(text string) bool { return place(ast.String(text).Hash()) != place(hash) })
	var texts []string
	for i, text := range textsWithHash(hash, 200) {
		texts = append(texts, text, hiding[i])
	}
	in := decoded(t, `{"auth":[`+quoted(texts, "")+`]}`).(map[string]any)
	if _, err := inputSize(in, secret); err != nil {
		t.Errorf("with the secret that the client knows: %v, want none", err)
	}
	if _, err := inputSize(in, other); !errors.Is(err, errHashes) {
		t.Errorf("with another one: %v, want errHashes", err)
	}
	e := env(t, "package ruralz\nallow := true", nil, headersOnly, nil)
	if one, two := build(t, Factory{}, e), build(t, Factory{}, e); one.secret == two.secret || one.secret&two.secret&1 == 0 {
		t.Errorf("two Filters have the secrets %d and %d, want two odd ones", one.secret, two.secret)
	}
}

// TestWritten checks how long numbers are that are written out without an exponent.
func TestWritten(t *testing.T) {
	for text, want := range map[string]int{
		"0": 1, "-1234.5": 7, "1e0": 1, "1e10": 11, "1E10": 11, "1.5e+3": 6, "1.5e-3": 6, "-2.5E-300": 304, "1e0005": 6,
		"1e4299": maxDigits, "1e4300": maxDigits + 1, "1e999999999999999999999999": maxExponent + 1, "1e-999999999999999999999999": maxExponent + 1,
	} {
		if got := written(text); got != want {
			t.Errorf("written(%s) = %d, want %d", text, got, want)
		}
	}
}
