// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"math"
	"math/rand/v2"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/open-policy-agent/opa/v1/ast"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// heapNoise is what the runtime may allocate beside a test that measures the heap in
// use.
const heapNoise = 512

// measureHeap makes the test one that measures the heap in use, on one processor.
func measureHeap(t *testing.T) {
	t.Helper()
	if raceEnabled {
		t.Skip("the race detector changes what is allocated")
	}
	procs := runtime.GOMAXPROCS(1)
	t.Cleanup(func() { runtime.GOMAXPROCS(procs) })
}

// decoded returns the tree of a JSON text as the body of a request has it.
func decoded(tb testing.TB, text string) any {
	tb.Helper()
	v, _, err := jsonval.Decode([]byte(text), jsonval.Options{MapObjects: true})
	if err != nil {
		tb.Fatal(err)
	}
	return v
}

// flat returns the text of an object of n members, each with the value.
func flat(n int, value string) string {
	members := make([]string, n)
	for i := range members {
		members[i] = `"name` + strconv.Itoa(i) + `":` + value
	}
	return "{" + strings.Join(members, ",") + "}"
}

// list returns the text of an array of n times the value.
func list(n int, value string) string {
	return "[" + strings.TrimSuffix(strings.Repeat(value+",", n), ",") + "]"
}

// The most that inputSize may say for each byte that an OPA value holds. It counts a
// text that OPA keeps ready, such as "id", and the whole of the block that a single
// hash shares with others; and of a map of more than one table it does not know how
// many tables were split.
const (
	above     = 1.08
	aboveMaps = 1.45
)

// TestInputSize checks for every shape of value that what inputSize says is never less
// than what OPA's value holds, and not much more; and for an object whose map has one
// table that OPA takes nothing beside the value but two lists of its pairs. inputSize
// counts one of them: the first is gone before OPA makes the rest of the object, which
// takes more than it.
func TestInputSize(t *testing.T) {
	measureHeap(t)
	shapes := map[string]string{
		"null": "null", "true": "true", "text": `"text"`, "empty text": `""`, "small number": "7", "number": "1234.5",
		"empty array": "[]", "empty object": "{}",
		"array of one": "[1]", "digits": list(5000, "1"), "largest number kept ready": list(5000, "512"), "numbers": list(5000, "513"),
		"negative numbers": list(5000, "-2"), "texts": list(5000, `"ab"`), "empty texts": list(5000, `""`),
		"empty arrays": list(5000, "[]"), "empty objects": list(5000, "{}"),
		"objects of one member": list(5000, `{"a":1}`), "empty names": list(5000, `{"":1}`),
		"arrays in arrays":   list(200, strings.Repeat("[", 60)+strings.Repeat("]", 60)),
		"objects in objects": list(200, strings.Repeat(`{"a":`, 60)+"1"+strings.Repeat("}", 60)),
		"orders":             list(500, `{"id":"o-1001","total":125.50,"paid":true,"items":[{"sku":"a-1","count":2},{"sku":"b-22","count":1}],"note":null}`),
		"long text":          list(3, `"`+strings.Repeat("x", 100000)+`"`),
		"long fractions":     list(3, "0."+strings.Repeat("7", 100000)),
		"long integers":      list(3, strings.Repeat("7", 100000)),
	}
	for _, n := range []int{1, 2, 7, 8, 9, 14, 15, 28, 29, 100, 448, 449, 896, 897, 1792, 1793, 3000, 7168, 7169, 30000} {
		shapes["object of "+strconv.Itoa(n)] = flat(n, "1")
	}
	for name, text := range shapes {
		tree := decoded(t, text)
		var s size
		s.add(tree)
		var took uint64
		held := allocs.Held(func() any {
			var v ast.Value
			took = allocs.Bytes(func() { v, _ = ast.InterfaceToValue(tree) })
			return v
		})
		most := above
		if m, ok := tree.(map[string]any); ok && len(m) > 896 {
			most = aboveMaps
		}
		if held > s.values+heapNoise || float64(s.values) > most*float64(held)+heapNoise {
			t.Errorf("%s: %d bytes, OPA's value holds %d", name, s.values, held)
		}
		if got := inputSize(tree); got != s.values+s.beside+s.number {
			t.Errorf("%s: inputSize = %d, want %d, %d and %d", name, got, s.values, s.beside, s.number)
		}
		m, ok := tree.(map[string]any)
		if !ok || len(m) > 896 {
			continue
		}
		if all := int64(took); all > s.values+2*s.beside+heapNoise || all-held < 2*s.beside-heapNoise {
			t.Errorf("%s: OPA took %d bytes for a value of %d, want two lists of %d beside it", name, all, held, s.beside)
		}
		terms := jsonval.AllocSize(int64(len(m))*2*termBytes, true) + int64(len(m))*textBytes
		if rest := s.values - terms; s.beside > rest {
			t.Errorf("%s: a list of %d bytes, more than the %d that OPA takes after it", name, s.beside, rest)
		}
	}
}

// reading returns what math/big and strconv hold at most, and what they take in all,
// while OPA reads the number text to check it: the integer of the digits before the
// exponent, 19 of them at a time, in an array with four words to spare; the digits of the
// exponent, one by one; and the errors of an exponent that no integer has room for.
func reading(text string) (most, all int64) {
	alloc := func(n int) int64 {
		size := jsonval.AllocSize(int64(n), false)
		all += size
		return size
	}
	mantissa, exponent, _ := strings.Cut(text, "e")
	alloc(len(exponent)) // The error of the first look at the exponent.
	integer, room := int64(0), 0
	for digits := 19; digits < len(mantissa); digits += 19 {
		if words := int(float64(digits)*math.Log2(10)/64) + 1; words > room {
			room = words + 4
			before := integer
			integer = alloc(8 * room)
			most = max(most, before+integer)
		}
	}
	var digits []byte
	held := int64(0)
	for i := range len(exponent) {
		before := cap(digits)
		if digits = append(digits, exponent[i]); cap(digits) != before {
			grown := alloc(cap(digits))
			most = max(most, integer+held+grown)
			held = grown
		}
	}
	return max(most, integer+held+alloc(len(exponent))+alloc(len(exponent))), all
}

// TestNumberSize checks what counts for a number whose digits OPA reads to know whether
// it is too large: never less than what is there at the same time, and no more than half
// as much above it. That reading says the same as the libraries take in all shows that
// it does what they do.
func TestNumberSize(t *testing.T) {
	measureHeap(t)
	for _, n := range []int{30000, 60000, 200000} {
		sevens, zeros := strings.Repeat("7", n), strings.Repeat("0", n)
		for name, text := range map[string]string{
			"ones and zeros": "1." + zeros + "e1", "a long mantissa": "7." + sevens + "e1", "a long exponent": "1e" + sevens,
			"both": sevens + "e" + sevens, "half and half": sevens[:n/2] + "e" + sevens[:n/2],
		} {
			most, all := reading(text)
			if got := numberSize(text); got < most || float64(got) > 1.5*float64(most) {
				t.Errorf("%s of %d: %d bytes count, want at least %d", name, n, got, most)
			}
			took := allocs.Least(3, func() { _, _ = ast.NumberChecked(text) })
			if float64(took) > 1.05*float64(all) || float64(took) < 0.95*float64(all) {
				t.Errorf("%s of %d: OPA took %d bytes in all, reading says %d", name, n, took, all)
			}
		}
	}
	for _, text := range []string{"7", "1234.5", "1e5", "-1.5e+300", strings.Repeat("7", shortNumber)} {
		if got := numberSize(text); got != 0 {
			t.Errorf("%s: %d bytes count beside the value, want none", text, got)
		}
	}
}

// TestUnknownTypeIsNotCounted checks that inputSize knows every type of a decoded value
// and does not pass over another one, of which it cannot say what it takes.
func TestUnknownTypeIsNotCounted(t *testing.T) {
	inputSize(decoded(t, `[null,true,"a",1,[],{},{"a":[1.5,{"b":null}]}]`))
	for _, v := range []any{1, 1.5, []byte("a"), []string{"a"}, map[string]string{"a": "b"}, &jsonval.Object{}} {
		for _, v := range []any{v, []any{v}, map[string]any{"a": v}} {
			func() {
				defer func() {
					if recover() == nil {
						t.Errorf("inputSize takes a %T for a decoded value", v)
					}
				}()
				inputSize(v)
			}()
		}
	}
}

// TestInputOfBodies checks what docs/architecture/08-security-and-identity.md "OPA and Cedar
// schemas" says of the memory of a body as OPA reads it: 7 to 9 bytes for each byte
// of a typical API document, with and without its spaces, and 18 for each byte of the
// raw limit at most, by a body that passes with values that cost four times that limit.
func TestInputOfBodies(t *testing.T) {
	per := func(text string) (size, cost float64) {
		tree, n, err := jsonval.Decode([]byte(text), jsonval.Options{MapObjects: true})
		if err != nil {
			t.Fatal(err)
		}
		return float64(inputSize(tree)) / float64(len(text)), float64(n) / float64(len(text))
	}
	indented, err := os.ReadFile("../../../jsonval/testdata/orders.json")
	if err != nil {
		t.Fatal(err)
	}
	for text, want := range map[string]float64{
		string(indented): 7,
		list(1000, `{"id":"ord_81723","customer":{"id":"cus_112","email":"a.person@example.com","vip":false},"lines":[{"sku":"SKU-1","quantity":2,"price":19.95}],"total":44.9,"note":"Leave the parcel with the neighbor on the second floor, please."}`): 9,
	} {
		if got, _ := per(text); math.Round(got) != want {
			t.Errorf("%.2f bytes for each of a document, want about %v: %.80s", got, want, text)
		}
	}
	most := 0.0
	for _, item := range []string{
		"1", "600", `"ab"`, "[]", "{}", `{"a":1}`, `{"":1}`, `{"a":300}`, `{"a":1,"b":2,"c":3,"d":4,"e":5,"f":6,"g":7,"h":8,"i":9}`,
		strings.Repeat("[", 60) + strings.Repeat("]", 60),
		strings.Repeat(`{"":`, 60) + "1" + strings.Repeat("}", 60),
		strings.Repeat(`{"a":`, 60) + "1" + strings.Repeat("}", 60),
	} {
		size, cost := per(list(2000, item))
		most = max(most, size*min(1, 4/cost))
	}
	if most > 18 || most < 0.9*18 {
		t.Errorf("a body takes %.2f bytes for each of the raw limit, want 18 at most and about as many", most)
	}
}

// randomTree returns a random JSON value whose arrays and objects are at most deep
// levels deep.
func randomTree(r *rand.Rand, deep int) string {
	kind := r.IntN(8)
	if deep == 0 {
		kind %= 6
	}
	switch kind {
	case 0:
		return "null"
	case 1:
		return "true"
	case 2:
		return `"` + strings.Repeat("x", r.IntN(40)) + `"`
	case 3:
		return strconv.Itoa(r.IntN(2000) - 1000)
	case 4:
		return strconv.Itoa(r.IntN(100)) + "." + strconv.Itoa(r.IntN(100))
	case 5:
		return strconv.Itoa(r.IntN(512))
	case 6:
		elems := make([]string, r.IntN(20))
		for i := range elems {
			elems[i] = randomTree(r, deep-1)
		}
		return "[" + strings.Join(elems, ",") + "]"
	default:
		members := make([]string, r.IntN(20))
		for i := range members {
			members[i] = `"` + strings.Repeat("m", r.IntN(3)) + strconv.Itoa(i) + `":` + randomTree(r, deep-1)
		}
		return "{" + strings.Join(members, ",") + "}"
	}
}

// TestInputSizeOfRandomTrees checks the same for 300 random documents.
func TestInputSizeOfRandomTrees(t *testing.T) {
	measureHeap(t)
	for seed := range uint64(300) {
		text := "[" + randomTree(rand.New(rand.NewPCG(seed, 1)), 4) + "]" //nolint:gosec // G404: a test document from a fixed seed.
		tree := decoded(t, text)
		var s size
		s.add(tree)
		held := allocs.Held(func() any {
			v, _ := ast.InterfaceToValue(tree)
			return v
		})
		runtime.KeepAlive(tree)
		if held > s.values+heapNoise || float64(s.values) > above*float64(held)+heapNoise {
			t.Errorf("seed %d: %d bytes, OPA's value holds %d: %.200s", seed, s.values, held, text)
		}
	}
}
