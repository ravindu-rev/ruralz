// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package cedar

import (
	"math"
	"math/rand/v2"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// heapNoise is what the runtime may allocate beside a test that measures the heap in
// use.
const heapNoise = 512

// measureHeap makes the test one that measures the heap in use, on one processor.
func measureHeap(t *testing.T) {
	t.Helper()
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

// valueOf returns the Cedar value of a decoded JSON value, whatever work it takes.
func valueOf(v any) (types.Value, bool) {
	w := &work{left: math.MaxInt64}
	return w.toValue(v)
}

// valueSize returns what the conversion of a decoded JSON value takes at most.
func valueSize(v any) int64 { return sizeOf(v).bytes() }

// flat returns the text of an object of n members, each with the value.
func flat(n int, value string) string {
	members := make([]string, n)
	for i := range members {
		members[i] = `"name` + strconv.Itoa(i) + `":` + value
	}
	return "{" + strings.Join(members, ",") + "}"
}

// list returns the text of an array of n times the value, in which each # stands for a
// number of its own.
func list(n int, value string) string {
	elems := make([]string, n)
	for i := range elems {
		elems[i] = strings.ReplaceAll(value, "#", strconv.Itoa(256+i))
	}
	return "[" + strings.Join(elems, ",") + "]"
}

// namesList returns what the list of the names of a record of n attributes takes at
// most while it grows name by name, as Cedar makes it.
func namesList(n int) int64 {
	most, before := int64(0), int64(0)
	var names []string
	for range n {
		if len(names) == cap(names) {
			names = append(names, "")
			now := jsonval.AllocSize(int64(cap(names))*16, true)
			most, before = max(most, before+now), now
			continue
		}
		names = append(names, "")
	}
	return most
}

// TestValueSize checks for every shape of value that what valueSize says is never less
// than what Cedar's value holds, and not much more: a number takes half of what counts
// for it. Beside a record there is the map that it is a copy of. Elements that are equal
// are there until the set is made, which then holds one of them.
func TestValueSize(t *testing.T) {
	measureHeap(t)
	shapes := map[string]string{
		"true": "true", "text": `"text"`, "empty text": `""`, "small number": "255", "number": "256", "decimal": "1234.5",
		"empty array": "[]", "empty object": "{}", "nulls": list(5000, "null"), "object of nulls": flat(5000, "null"),
		"numbers": list(5000, "#"), "texts": list(5000, `"ab#"`), "objects of one member": list(5000, `{"a":#}`),
		"arrays in arrays":   list(200, strings.Repeat("[", 60)+"#"+strings.Repeat("]", 60)),
		"objects in objects": list(200, strings.Repeat(`{"a":`, 60)+"#"+strings.Repeat("}", 60)),
		"orders":             list(500, `{"id":"o-#","total":125.50,"paid":true,"items":[{"sku":"a-1","count":#},{"sku":"b-22","count":1}],"note":null}`),
		"equal numbers":      list(5000, "1"), "equal objects": list(5000, `{"a":1}`), "equal arrays": list(5000, "[]"),
	}
	for _, n := range []int{1, 2, 7, 8, 9, 14, 15, 28, 29, 100, 448, 449, 896, 897, 1792, 1793, 3000, 7168, 7169, 30000} {
		shapes["object of "+strconv.Itoa(n)] = flat(n, "1")
		shapes["array of "+strconv.Itoa(n)] = list(n, "#")
	}
	for name, text := range shapes {
		tree := decoded(t, text)
		var s size
		s.add(tree)
		var took uint64
		held := allocs.Held(func() any {
			var v types.Value
			took = allocs.Bytes(func() { v, _ = valueOf(tree) })
			return v
		})
		most := 1.25
		entries := 0
		switch x := tree.(type) {
		case map[string]any:
			entries = len(x)
		case []any:
			entries = len(x)
		}
		if entries > 896 {
			most = 1.8
		}
		if held > s.values+heapNoise || float64(s.values) > most*float64(held)+heapNoise && !strings.HasPrefix(name, "equal") {
			t.Errorf("%s: %d bytes, Cedar's value holds %d", name, s.values, held)
		}
		if got := valueSize(tree); got != s.values+s.beside {
			t.Errorf("%s: valueSize = %d, want %d and %d", name, got, s.values, s.beside)
		}
		if beside := int64(took) - held; beside < s.beside-jsonval.MapSpare(int64(entries), elementBytes)-heapNoise {
			t.Errorf("%s: Cedar took %d bytes beside the value, less than the %d that count", name, beside, s.beside)
		}
		if m, ok := tree.(map[string]any); ok && namesList(len(m)) > jsonval.MapSizeOf(int64(len(m)), attributeBytes) {
			t.Errorf("%s: a list of names of %d bytes, more than the copy of the record", name, namesList(len(m)))
		}
	}
}

// TestValuesOfBodies checks what docs/architecture/08-security-and-identity.md "OPA and Cedar
// schemas" says of the memory of a body that Cedar reads whole: 5 to 7 bytes for each
// byte of a typical API document, with and without its spaces, and 28 for each byte of the
// raw limit at most, by a body that passes with values that cost four times that limit.
func TestValuesOfBodies(t *testing.T) {
	per := func(text string) (size, cost float64) {
		tree, n, err := jsonval.Decode([]byte(text), jsonval.Options{MapObjects: true})
		if err != nil {
			t.Fatal(err)
		}
		return float64(valueSize(tree)) / float64(len(text)), float64(n) / float64(len(text))
	}
	indented, err := os.ReadFile("../../../jsonval/testdata/orders.json")
	if err != nil {
		t.Fatal(err)
	}
	for text, want := range map[string]float64{
		string(indented): 5,
		list(1000, `{"id":"ord_81723","customer":{"id":"cus_112","email":"a.person@example.com","vip":false},"lines":[{"sku":"SKU-1","quantity":2,"price":19.95}],"total":44.9,"note":"Leave the parcel with the neighbor on the second floor, please."}`): 7,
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
	if most > 28 || most < 0.9*28 {
		t.Errorf("a body takes %.2f bytes for each of the raw limit, want 28 at most and about as many", most)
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
		return strconv.Itoa(r.IntN(256))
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

// TestValueSizeOfRandomTrees checks the same for 300 random documents.
func TestValueSizeOfRandomTrees(t *testing.T) {
	measureHeap(t)
	for seed := range uint64(300) {
		text := "[" + randomTree(rand.New(rand.NewPCG(seed, 1)), 4) + "]" //nolint:gosec // G404: a test document from a fixed seed.
		tree := decoded(t, text)
		var s size
		s.add(tree)
		held := allocs.Held(func() any {
			v, _ := valueOf(tree)
			return v
		})
		runtime.KeepAlive(tree)
		if held > s.values+heapNoise || float64(s.values) > 1.25*float64(held)+heapNoise {
			t.Errorf("seed %d: %d bytes, Cedar's value holds %d: %.200s", seed, s.values, held, text)
		}
	}
}

// TestLongNumberIsNotCopied checks that a number of any length becomes the text that
// it is, without a copy of it on the way.
func TestLongNumberIsNotCopied(t *testing.T) {
	measureHeap(t)
	long := strings.Repeat("7", 1<<20)
	for _, text := range []string{long, "-" + long, long + ".5", "1." + long, "1e" + long} {
		var v types.Value
		if n := allocs.Least(3, func() { v = number(text) }); n > heapNoise {
			t.Errorf("number of %d digits allocates %d bytes", len(text), n)
		}
		if v != types.String(text) {
			t.Errorf("number of %d digits is a %T, want its text", len(text), v)
		}
	}
}

// texts returns texts of n characters of each kind that strconv.Quote treats in a way
// of its own.
func texts(n int) map[string]string {
	kinds := map[string]string{
		"letters": "x", "quotes": `"`, "control characters": "\x01", "deleted": "\x7f", "accents": "é", "signs": "€",
		"no character": "\u0080", "marks of order": "\ufeff", "faces": "😀", "far away": "\U0010ffff",
	}
	for kind, c := range kinds {
		kinds[kind] = strings.Repeat(c, n)
	}
	return kinds
}

// TestQuotedRune checks that quotedRune counts what strconv.Quote writes.
func TestQuotedRune(t *testing.T) {
	for kind, text := range texts(100) {
		count := int64(0)
		for _, r := range text {
			count += quotedRune(r)
		}
		if got := int64(len(strconv.Quote(text)) - 2); got != count {
			t.Errorf("%s: %d bytes in quotes, counted %d", kind, got, count)
		}
	}
	// A line feed has a shorter escape.
	if got := quotedRune('\n'); got < int64(len(`\n`)) {
		t.Errorf("a line feed counts %d", got)
	}
}

// quoting returns what cedar-go holds at most while it makes the error of a text: what
// strconv.ParseInt keeps of it, and beside that the array that strconv.Quote writes to,
// which starts at one and a half times the text, with the one that takes its place or
// the text that it makes of it.
func quoting(text string) int64 {
	alloc := func(n int) int64 { return jsonval.AllocSize(int64(n), false) }
	buf := make([]byte, 0, 3*len(text)/2)
	most := alloc(cap(buf))
	for _, r := range text {
		before := cap(buf)
		quoted := strconv.Quote(string(r))
		if buf = append(buf, quoted[1:len(quoted)-1]...); cap(buf) != before {
			most = max(most, alloc(before)+alloc(cap(buf)))
		}
	}
	return alloc(len(text)) + max(most, alloc(cap(buf))+alloc(len(buf)))
}

// TestQuotedText checks that quotedText covers all that is there at the same time while
// the error of a text is made, and is no more than half as much above it.
func TestQuotedText(t *testing.T) {
	for _, n := range []int{100, 1000, 30000, 100000, 262144} {
		for kind, text := range texts(n) {
			got, want := quotedText(text), quoting(text)
			if got < want || float64(got) > 1.5*float64(want)+5*messageBytes {
				t.Errorf("%d %s: %d bytes, want at least %d", n, kind, got, want)
			}
		}
	}
}

// TestUnknownTypeIsNotCounted checks that valueSize and quotedText know every type of a
// decoded value and do not pass over another one, of which they cannot say what it takes.
func TestUnknownTypeIsNotCounted(t *testing.T) {
	known := decoded(t, `[null,true,"a",1,[],{},{"a":[1.5,{"b":null}]}]`)
	valueSize(known)
	quotedText(map[string]any{"a": known})
	for name, count := range map[string]func(any) int64{"valueSize": valueSize, "quotedText": quotedText} {
		for _, v := range []any{1, 1.5, []byte("a"), []string{"a"}, map[string]string{"a": "b"}, &jsonval.Object{}} {
			for _, v := range []any{v, map[string]any{"a": v}} {
				func() {
					defer func() {
						if recover() == nil {
							t.Errorf("%s takes a %T for a decoded value", name, v)
						}
					}()
					count(v)
				}()
			}
		}
	}
}

// TestQuoteSize checks which texts of a body count for the error of one that does not
// parse: those at the paths and below them, a number among them that Cedar has as a
// String of its text, and of an array none.
func TestQuoteSize(t *testing.T) {
	const long = "0123456789012345678901234567890123456789012345678901234567890123456789"
	const digits = "1." + long + "e1"
	body := decoded(t, `{"a":"`+long+`","b":{"c":"12.5","d":{"e":"1234567890123456"},"f":["`+long+`",`+digits+`]},"n":5,"m":12.5,
		"p":{"q":`+digits+`,"r":1.5},"s":1`+long+`,"t":{"u":true,"v":null}}`)
	for name, tt := range map[string]struct {
		paths [][]string
		want  string
	}{
		"none":                      {nil, ""},
		"absent":                    {[][]string{{"x", "y"}}, ""},
		"a member":                  {[][]string{{"b", "c"}}, "12.5"},
		"the longer of two":         {[][]string{{"b", "c"}, {"a"}}, long},
		"below a member":            {[][]string{{"b"}}, "1234567890123456"},
		"all":                       {[][]string{nil}, long},
		"a long":                    {[][]string{{"n"}}, ""},
		"a decimal":                 {[][]string{{"m"}}, ""},
		"a number with an exponent": {[][]string{{"p", "q"}}, digits},
		"a number below a member":   {[][]string{{"p"}}, digits},
		"a number of many digits":   {[][]string{{"s"}}, "1" + long},
		"no text":                   {[][]string{{"t"}}, ""},
		"a member of what is none":  {[][]string{{"a", "x"}}, ""},
	} {
		want := int64(0)
		if tt.want != "" {
			want = quotedText(tt.want)
		}
		if got := quoteSize(body, tt.paths); got != want {
			t.Errorf("%s: %d, want %d as for %q", name, got, want, tt.want)
		}
	}
}
