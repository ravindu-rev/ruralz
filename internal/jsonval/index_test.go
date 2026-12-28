// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonval

import (
	"bytes"
	"errors"
	"hash/maphash"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

const indexSample = ` {"model" : "a~u0062c", "n":1e0, "messages":[ {"role":"user","content":[{"type":"text","text":"hi"},7,null]}, {}], "b": true} `

func newIndex(t *testing.T, text string) *Index {
	t.Helper()
	x, err := NewIndex([]byte(jsonEsc(text)), IndexOptions{})
	if err != nil {
		t.Fatalf("NewIndex(%s): %v", text, err)
	}
	return x
}

// TestIndexPositions checks that every accessor of an Index answers from
// the text itself: positions, raw text, decoded text and navigation.
func TestIndexPositions(t *testing.T) {
	x := newIndex(t, indexSample)
	if got := string(x.Raw(0)); got != strings.TrimSpace(jsonEsc(indexSample)) {
		t.Errorf("Raw(top) = %s", got)
	}
	if got := x.Text(x.Get(0, "model")); got != "abc" {
		t.Errorf("Text(model) = %q, want abc", got)
	}
	if !x.Is(x.Get(0, "model"), "abc") || x.Is(x.Get(0, "model"), "abd") || x.Is(x.Get(0, "n"), "1e0") {
		t.Error("Is does not compare the decoded value of a string")
	}
	content := x.Get(x.Get(0, "messages")+1, "content")
	if x.Kind(content) != KindArrayStart || x.Len(content) != 3 || x.Len(0) != 4 || x.Len(x.Get(0, "b")) != 0 {
		t.Errorf("Kind %v, Len %d and %d", x.Kind(content), x.Len(content), x.Len(0))
	}
	var kinds []Kind
	for i, v := range x.Elements(content) {
		if i != len(kinds) {
			t.Errorf("Elements position %d, want %d", i, len(kinds))
		}
		kinds = append(kinds, x.Kind(v))
	}
	if len(kinds) != 3 || kinds[0] != KindObjectStart || kinds[1] != KindNumber || kinds[2] != KindNull {
		t.Errorf("Elements kinds = %v", kinds)
	}
	var names []string
	for k, v := range x.Members(0) {
		names = append(names, x.Text(k))
		if x.Token(v).Offset <= x.Token(k).End {
			t.Errorf("value of %s starts at %d, its name ends at %d", x.Text(k), x.Token(v).Offset, x.Token(k).End)
		}
	}
	if got := strings.Join(names, " "); got != "model n messages b" {
		t.Errorf("Members = %s", got)
	}
	text := x.Get(content+1, "text")
	if got := x.Path(text); got != "messages[0].content[0].text" {
		t.Errorf("Path = %q", got)
	}
	n := 0
	for range x.All(content) {
		n++
	}
	if n != 8 {
		t.Errorf("All(content) yields %d values, want 8", n)
	}
	if x.Entries() != 22 || x.Cost() != 22*IndexEntryBytes {
		t.Errorf("Entries = %d, Cost = %d, want 22 of %d bytes", x.Entries(), x.Cost(), IndexEntryBytes)
	}
}

// TestIndexAbsentValues checks that a value that is not there reads as
// absent everywhere, so a caller chains lookups without a check at each.
func TestIndexAbsentValues(t *testing.T) {
	x := newIndex(t, indexSample)
	for name, p := range map[string]Pos{
		"missing member":     x.Get(0, "usage"),
		"member of a string": x.Get(0, "model", "id"),
		"member of nothing":  x.Get(x.Get(0, "usage"), "input"),
		"past the end":       Pos(1000),
	} {
		if x.Kind(p) != KindInvalid || x.Raw(p) != nil || x.Text(p) != "" || x.Is(p, "") || x.Len(p) != 0 || x.Path(p) != "" {
			t.Errorf("%s reads as a value", name)
		}
		if _, ok := x.Int(p); ok {
			t.Errorf("%s reads as a number", name)
		}
		for range x.Members(p) {
			t.Errorf("%s has members", name)
		}
		for range x.Elements(p) {
			t.Errorf("%s has elements", name)
		}
		for range x.All(p) {
			t.Errorf("%s holds values", name)
		}
	}
}

// TestIndexIsStrict checks that an Index refuses what a Scanner refuses,
// and keeps nothing of a refused text.
func TestIndexIsStrict(t *testing.T) {
	large := "[" + strings.Repeat("1,", 4*firstEntries) + "1]"
	for _, c := range []struct {
		name, text string
		options    IndexOptions
		want       error
	}{
		{"syntax", `{"a":1`, IndexOptions{}, ErrSyntax},
		{"duplicate name", `{"a":1,"~u0061":2}`, IndexOptions{}, ErrDuplicateName},
		{"invalid UTF-8", "\"\xff\"", IndexOptions{}, ErrInvalidUTF8},
		{"default depth", strings.Repeat("[", 65) + strings.Repeat("]", 65), IndexOptions{}, ErrDepth},
		{"set depth", `[[1]]`, IndexOptions{MaxDepth: 1}, ErrDepth},
		{"cost", `[1,2,3]`, IndexOptions{MaxCost: 3 * IndexEntryBytes}, ErrTooLarge},
		{"cost of a large text", large, IndexOptions{MaxCost: 2 * firstEntries * IndexEntryBytes}, ErrTooLarge},
		{"syntax behind the first entries", large + "]", IndexOptions{}, ErrSyntax},
		{"more entries than announced", `[1,2,3]`, IndexOptions{Entries: 3}, ErrTooLarge},
		{"announced entries over the budget", `[1,2,3]`, IndexOptions{Entries: 4, MaxCost: 3 * IndexEntryBytes}, ErrTooLarge},
		{"names over the budget", members(17, ""), IndexOptions{MaxCost: 35 * IndexEntryBytes}, ErrTooLarge},
		{"duplicate among many", members(17, `,"~u006b3":0`), IndexOptions{}, ErrDuplicateName},
		{"duplicate among announced", `{"a":1,"a":2}`, IndexOptions{Entries: 5}, ErrDuplicateName},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := newIndex(t, `{"old":true}`)
			err := x.Reset([]byte(jsonEsc(c.text)), c.options)
			var e *Error
			if !errors.Is(err, c.want) || !errors.As(err, &e) {
				t.Fatalf("Reset = %v, want %v", err, c.want)
			}
			if x.Kind(0) != KindInvalid || x.Data() != nil {
				t.Error("the Index still holds a text")
			}
		})
	}
	if _, err := NewIndex([]byte(`[1,2,3]`), IndexOptions{MaxCost: 4 * IndexEntryBytes}); err != nil {
		t.Errorf("a text at its cost budget: %v", err)
	}
	x, err := NewIndex([]byte(`{"a":1,"a":2}`), IndexOptions{AllowDuplicateNames: true})
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := x.Int(x.Get(0, "a")); v != 2 {
		t.Errorf("Get of a repeated name = %d, want the last", v)
	}
}

// members returns an object of n members k0, k1 and so on, with more behind
// them.
func members(n int, more string) string {
	var b strings.Builder
	for i := range n {
		b.WriteString(`,"k` + strconv.Itoa(i) + `":0`)
	}
	return "{" + b.String()[1:] + more + "}"
}

// TestIndexFindsTheFirstDuplicate checks that of several names that repeat
// another one the first is reported, with the member it repeats, in objects of
// a few and of many members.
func TestIndexFindsTheFirstDuplicate(t *testing.T) {
	for _, n := range []int{4, linearNames - 2, linearNames, 100, 5000} {
		text := jsonEsc(members(n, `,"k3":1,"~u006b1":2,"k1":3,"k3":4`))
		_, err := NewIndex([]byte(text), IndexOptions{})
		var e *Error
		if !errors.As(err, &e) || !errors.Is(err, ErrDuplicateName) {
			t.Fatalf("%d members: NewIndex = %v, want a duplicate name", n, err)
		}
		if want := strings.LastIndex(text, `"k3":1`); e.Offset != want || e.Other != strings.Index(text, `"k3":0`) {
			t.Errorf("%d members: the duplicate is at %d of %d, want %d of %d", n, e.Offset, e.Other, want, strings.Index(text, `"k3":0`))
		}
	}
	// The names of other objects are no duplicates.
	inner := members(100, "")
	if _, err := NewIndex([]byte(`{"a":`+inner+`,"b":`+inner+`,"k1":[`+inner+`,`+inner+`]}`), IndexOptions{}); err != nil {
		t.Errorf("one name in several objects: %v", err)
	}
}

// allocated returns the bytes that f allocates, whether they are still in use
// or not.
func allocated(f func()) int64 {
	return int64(allocs.Bytes(f)) //nolint:gosec // a test allocates less than MaxInt64 bytes
}

// TestIndexTakesWhatItSays checks that Cost says all the memory that an Index
// of a large text takes, storage that is gone when Reset returns included, but
// for a few KiB.
func TestIndexTakesWhatItSays(t *testing.T) {
	const small = 24 << 10
	many := strings.Repeat(`{"role":"user","content":"hello"},`, 20000)
	for name, text := range map[string]string{
		"one long string": `{"a":"` + strings.Repeat("x", 4<<20) + `"}`,
		"numbers":         "[" + strings.Repeat("1,", 1<<20) + "1]",
		"objects":         "[" + many[:len(many)-1] + "]",
		"names":           members(200000, ""),
		"nested names":    `{"a":` + members(50000, "") + `,"b":` + members(60000, "") + `,"c":` + members(70000, "") + `}`,
		"escaped names":   jsonEsc(strings.ReplaceAll(members(50000, ""), "k", "~u006b")),
		"one long name":   `{"` + strings.Repeat("n", 1<<20) + `":1,"` + strings.Repeat("n", 1<<20) + `m":1}`,
	} {
		t.Run(name, func(t *testing.T) {
			data := []byte(text)
			var x *Index
			took := allocated(func() {
				var err error
				if x, err = NewIndex(data, IndexOptions{}); err != nil {
					t.Fatal(err)
				}
			})
			if took > x.Cost()+small {
				t.Errorf("an Index of %d bytes takes %d, and Cost is %d", len(data), took, x.Cost())
			}
			if x.Cost() > 10*int64(len(data)) {
				t.Errorf("Cost of %d bytes = %d", len(data), x.Cost())
			}
			entries := x.Entries()
			took = allocated(func() {
				var err error
				if x, err = NewIndex(data, IndexOptions{Entries: entries, AllowDuplicateNames: true}); err != nil {
					t.Fatal(err)
				}
			})
			if want := int64(entries) * IndexEntryBytes; x.Cost() != want || took > want+small {
				t.Errorf("an Index of %d announced entries takes %d, and Cost is %d", entries, took, x.Cost())
			}
			if took = allocated(func() { _, _ = NewIndex(append(data, ']'), IndexOptions{}) }); took > int64(len(data))*2+small {
				t.Errorf("an Index of a text that is no JSON takes %d of %d bytes", took, len(data))
			}
		})
	}
}

// TestIndexReadsWithoutMemory checks that nothing that a reader does for each
// value of a text takes memory, so what an Index takes is all that reading it
// takes.
func TestIndexReadsWithoutMemory(t *testing.T) {
	long := strings.Repeat("~u0061b", 100)
	x := newIndex(t, `{"role":"user","~u0072ole2":"`+long+`","n":-12.50e1,"list":[1,"a",{"b":null}],"same":"`+strings.Repeat("ab", 100)+`","big":`+strings.Repeat("9", 300)+`}`)
	seed := maphash.MakeSeed()
	want := strings.Repeat("ab", 100)
	if got := testing.AllocsPerRun(10, func() {
		n := 0
		for k, v := range x.Members(0) {
			for i, e := range x.Elements(v) {
				n += i + x.Len(e)
			}
			for p := range x.All(v) {
				n += len(x.Raw(p))
			}
			if x.Is(k, "role2") && !x.Is(v, want) || x.Hash(seed, k) == 0 {
				t.Error("the text reads as another one")
			}
			_, _ = x.Int(v)
			_, _ = x.Float(v)
		}
		if a, b := x.Get(0, "role2"), x.Get(0, "same"); !x.Same(a, b) || x.Hash(seed, a) != x.Hash(seed, b) {
			t.Error("two strings that read the same differ")
		}
	}); got != 0 {
		t.Errorf("reading takes %v allocations", got)
	}
}

// TestIndexTextTakesOneString checks that the text of a string with escape
// sequences takes the memory of that text, and no copy on the way to it.
func TestIndexTextTakesOneString(t *testing.T) {
	for _, s := range []string{"a", "~u0061b", `\\n`, `~ud83d~ude00`} {
		x := newIndex(t, `["`+strings.Repeat(s, 1000)+`"]`)
		var text string
		if got := testing.AllocsPerRun(10, func() { text = x.Text(1) }); got != 1 {
			t.Errorf("the text of 1,000 times %s takes %v allocations, want 1", s, got)
		}
		if want := string(x.AppendText(nil, 1)); text != want {
			t.Errorf("Text of 1,000 times %s = %.20q, want %.20q", s, text, want)
		}
	}
}

// TestIndexComparesWhatStringsReadAs checks Is, Same and Hash of strings that
// differ in their escape sequences only, and of others that nearly do.
func TestIndexComparesWhatStringsReadAs(t *testing.T) {
	texts := []string{
		``, `a`, `~u0061`, `ab`, `~u0061b`, `a~u0062`, `~u0061~u0062`, `ab\n`, `ab~u000a`, `~ud83d~ude00`, "\U0001F600",
		`\/`, `/`, `~u002f`, `\\`, `~u005c`, `aa`, `~u0061~u0061~u0061`,
	}
	seed := maphash.MakeSeed()
	x := newIndex(t, `["`+strings.Join(texts, `","`)+`"]`)
	for i, p := range x.Elements(0) {
		for j, q := range x.Elements(0) {
			same := x.Text(p) == x.Text(q)
			if x.Same(p, q) != same || x.Is(p, x.Text(q)) != same || (x.Hash(seed, p) == x.Hash(seed, q)) != same {
				t.Errorf("%q and %q: Same %v, Is %v, want %v", texts[i], texts[j], x.Same(p, q), x.Is(p, x.Text(q)), same)
			}
		}
	}
	if x.Same(0, 0) || x.Same(NoPos, NoPos) || x.Hash(seed, 0) != 0 {
		t.Error("values that are no strings read the same")
	}
}

// TestIndexPathHidesNames checks that a path shows only plain member names,
// so that no text of a client gets into an error through it.
func TestIndexPathHidesNames(t *testing.T) {
	x := newIndex(t, `{"a b":{"$ref":1},"~u0061":{"x":2},"`+strings.Repeat("k", 65)+`":3}`)
	for p, want := range map[Pos]string{
		x.Get(0, "a b", "$ref"):           "*.$ref",
		x.Get(0, "a", "x"):                "*.x",
		x.Get(0, strings.Repeat("k", 65)): "*",
		x.Get(0, "a b") - 1:               "*",
		x.Get(0, "a b", "$ref") - 1:       "*.$ref",
		0:                                 "",
	} {
		if got := x.Path(p); got != want {
			t.Errorf("Path(%d) = %q, want %q", p, got, want)
		}
	}
}

// TestPathAtOffsets checks that PathAt finds a value and a member name by
// where they start, and nothing at any other offset.
func TestPathAtOffsets(t *testing.T) {
	text := `{"a": [ {"b": 1}, [2, {"c d":3}]], "e": {}}`
	want := map[int]string{
		strings.Index(text, `"a"`):   "a",
		strings.Index(text, `[ {`):   "a",
		strings.Index(text, `{"b"`):  "a[0]",
		strings.Index(text, `"b"`):   "a[0].b",
		strings.Index(text, `1}`):    "a[0].b",
		strings.Index(text, `[2`):    "a[1]",
		strings.Index(text, `2,`):    "a[1][0]",
		strings.Index(text, `{"c d`): "a[1][1]",
		strings.Index(text, `"c d"`): "a[1][1].*",
		strings.Index(text, `3}`):    "a[1][1].*",
		strings.Index(text, `"e"`):   "e",
		strings.Index(text, `{}`):    "e",
	}
	for i := -1; i <= len(text); i++ {
		if got := PathAt([]byte(text), i); got != want[i] {
			t.Errorf("PathAt(%d) = %q, want %q", i, got, want[i])
		}
	}
}

// TestIndexVisitsCountsWork checks that the counter sees every walk: over
// members, elements and whole values, by Get and Len, and that of Path.
func TestIndexVisitsCountsWork(t *testing.T) {
	x := newIndex(t, `{"a":1,"b":[1,2,3],"c":3}`)
	step := func(name string, want int64, walk func()) {
		t.Helper()
		before := x.Visits()
		walk()
		if got := x.Visits() - before; got != want {
			t.Errorf("%s visits %d values, want %d", name, got, want)
		}
	}
	b := x.Get(0, "b")
	step("Members", 3, func() {
		for range x.Members(0) {
			continue
		}
	})
	step("Elements", 3, func() {
		for range x.Elements(b) {
			continue
		}
	})
	step("All", 10, func() {
		for range x.All(0) {
			continue
		}
	})
	step("Get", 3, func() { x.Get(0, "a") })
	step("Len", 3, func() { x.Len(b) })
	step("Path", 8, func() { x.Path(b + 3) })
	if err := x.Reset([]byte(`1`), IndexOptions{}); err != nil || x.Visits() != 0 {
		t.Errorf("Reset = %v and leaves %d visits", err, x.Visits())
	}
}

// TestIndexDropsLargeStorage checks that an Index kept for reuse does not
// pin the storage of a large text.
func TestIndexDropsLargeStorage(t *testing.T) {
	x := newIndex(t, "["+strings.Repeat("1,", maxScratch)+"1]")
	if err := x.Reset([]byte(`1`), IndexOptions{}); err != nil {
		t.Fatal(err)
	}
	if cap(x.nodes) > maxScratch/IndexEntryBytes {
		t.Errorf("Reset keeps %d entries", cap(x.nodes))
	}
}

// TestIndexClear checks that nothing of a text or of its large storage stays
// with an Index that is cleared or has refused the text, and that it is empty
// and ready for another one.
func TestIndexClear(t *testing.T) {
	large := "[" + strings.Repeat("1,", maxScratch) + "1]"
	x := newIndex(t, large)
	x.Clear()
	empty := func(after string) {
		t.Helper()
		if x.data != nil || x.scan.data != nil {
			t.Errorf("after %s the Index refers to its text", after)
		}
		if cap(x.nodes) > maxScratch/IndexEntryBytes || x.Cost() != 0 {
			t.Errorf("after %s the Index has %d entries and a cost of %d", after, cap(x.nodes), x.Cost())
		}
		if k := x.Kind(0); k != new(Index).Kind(0) {
			t.Errorf("after %s the Index has a value of kind %v", after, k)
		}
	}
	empty("Clear")
	if err := x.Reset([]byte(large[:len(large)-1]), IndexOptions{}); err == nil {
		t.Fatal("Reset takes a text that breaks off")
	}
	empty("a text that breaks off")
	if err := x.Reset([]byte(`{"a":1}`), IndexOptions{}); err != nil || x.Get(0, "a") == NoPos {
		t.Errorf("Reset after Clear = %v, and the text has its member: %t", err, x.Get(0, "a") != NoPos)
	}
}

// TestInteger checks that an integer is read whatever its spelling, that a
// fraction is none and that one out of range saturates.
func TestInteger(t *testing.T) {
	for _, c := range []struct {
		lit  string
		want int64
		ok   bool
	}{
		{"0", 0, true},
		{"-0", 0, true},
		{"0.0", 0, true},
		{"0e999999999999999999999", 0, true},
		{"1000", 1000, true},
		{"1000.0", 1000, true},
		{"1e3", 1000, true},
		{"10.0E+2", 1000, true},
		{"100000e-2", 1000, true},
		{"0.001e6", 1000, true},
		{"-12e1", -120, true},
		{"9223372036854775807", math.MaxInt64, true},
		{"9223372036854775808", math.MaxInt64, true},
		{"-9223372036854775809", math.MinInt64, true},
		{"1e400", math.MaxInt64, true},
		{"-1e400", math.MinInt64, true},
		{"1e99999999999999999999", math.MaxInt64, true},
		{"1.5", 0, false},
		{"1e-1", 0, false},
		{"1e-99999999999999999999", 0, false},
		{"1.0000000000000000000000001", 0, false},
		{"", 0, false},
		{"01", 0, false},
		{"1e", 0, false},
		{" 1", 0, false},
		{"-9223372036854775807", -math.MaxInt64, true},
		{"-9223372036854775808", math.MinInt64, true},
		{"922337203685477580.7e1", math.MaxInt64, true},
		{"-922337203685477580700e-2", -math.MaxInt64, true},
		{"1" + strings.Repeat("0", 5000) + "e-4999", 10, true},
		{"0." + strings.Repeat("0", 5000) + "12e5002", 12, true},
		{"0." + strings.Repeat("0", 5000) + "12e5001", 0, false},
		{strings.Repeat("9", 5000), math.MaxInt64, true},
		{"1e2147483648", math.MaxInt64, true},
	} {
		if v, ok := Integer(c.lit); v != c.want || ok != c.ok {
			t.Errorf("Integer(%.40q) = %d, %v, want %d, %v", c.lit, v, ok, c.want, c.ok)
		}
	}
}

// TestIndexKept: an Index says what storage it has for its next text, which
// that of a small text keeps when the Index is cleared.
func TestIndexKept(t *testing.T) {
	x := newIndex(t, "["+strings.Repeat("1,", maxScratch)+"1]")
	if got, entries := x.Kept(), int64(x.Entries()); got < entries*IndexEntryBytes {
		t.Errorf("Kept = %d with %d entries", got, entries)
	}
	x.Clear()
	if got := x.Kept(); got > 200<<10 {
		t.Errorf("after Clear Kept = %d", got)
	}
	if err := x.Reset([]byte(`{"a":[1,2]}`), IndexOptions{}); err != nil {
		t.Fatal(err)
	}
	small := x.Kept()
	x.Clear()
	if got := x.Kept(); got != small || got == 0 {
		t.Errorf("Clear leaves storage of %d bytes after a small text, want the %d that it has", got, small)
	}
}

// TestDouble checks that a literal reads as the double that strconv makes of
// it, that one of any length takes no memory, and that what is no RFC 8259
// number is none, also where strconv would read it.
func TestDouble(t *testing.T) {
	long := []byte("-0." + strings.Repeat("0", 5000) + strings.Repeat("7", 5000) + "e5001")
	for _, lit := range []string{
		"0", "-0", "7", "-1.5", "1E3", "10.0e+2", "0.1", "5e-324", "1.7976931348623157e308", "1e309", "-1e309", "1e-400",
		"9007199254740993", "0.30000000000000004", string(long),
	} {
		want, err := strconv.ParseFloat(lit, 64)
		if got, ok := Double(lit); ok != (err == nil) || ok && (got != want || math.Signbit(got) != math.Signbit(want)) {
			t.Errorf("Double(%.40q) = %v, %v, want %v", lit, got, ok, want)
		}
		if got, ok := Double([]byte(lit)); ok != (err == nil) || ok && got != want {
			t.Errorf("Double of the bytes %.40q = %v, %v, want %v", lit, got, ok, want)
		}
	}
	for _, lit := range []string{"", "-", "01", "1.", "1e", "+1", ".5", " 1", "1 ", "1,", "NaN", "Inf", "0x1p4", "1_000", `"1"`, "null"} {
		if got, ok := Double(lit); ok {
			t.Errorf("Double(%q) = %v, want none", lit, got)
		}
	}
	if got := testing.AllocsPerRun(10, func() { _, _ = Double(long) }); got != 0 {
		t.Errorf("a literal of %d bytes takes %v allocations", len(long), got)
	}
}

// TestIndexFirstAndNext checks that First and Next walk through what Elements
// yields, whatever the elements hold, and that nothing follows the last one or
// a value that is none of the array.
func TestIndexFirstAndNext(t *testing.T) {
	x := newIndex(t, `[[], [1], [1, {"a": [2, 3], "b": {}}, [[4], 5], "six"], {"a": [7]}, "s", null]`)
	arrays := 0
	for p := range x.All(0) {
		if x.Kind(p) != KindArrayStart {
			if got := x.First(p); got != NoPos {
				t.Errorf("the first element of %s is %s", x.Raw(p), x.Raw(got))
			}
			if got := x.Next(p, p+1); got != NoPos {
				t.Errorf("behind an element of %s stands %s", x.Raw(p), x.Raw(got))
			}
			continue
		}
		arrays++
		checkWalk(t, x, p)
	}
	if arrays != 8 {
		t.Errorf("the text has %d arrays, want 8", arrays)
	}
	third := x.First(0)
	for range 2 {
		third = x.Next(0, third)
	}
	before := x.Visits()
	first := x.First(third)
	x.Next(third, first)
	if got := x.Visits() - before; got != 2 {
		t.Errorf("First and Next visit %d values, want 2", got)
	}
	for name, got := range map[string]Pos{
		"the first element of nothing": x.First(NoPos),
		"the first one past the end":   x.First(1000),
		"what follows nothing":         x.Next(0, NoPos),
		"what follows the array":       x.Next(third, third),
		"what follows a value before":  x.Next(third, 1),
		"what follows one behind":      x.Next(third, x.Next(0, third)),
		"an element of nothing":        x.Next(NoPos, 1),
	} {
		if got != NoPos {
			t.Errorf("%s is %s", name, x.Raw(got))
		}
	}
}

// checkWalk checks that First and Next yield the elements of the array at p.
func checkWalk(t *testing.T, x *Index, p Pos) {
	t.Helper()
	at := x.First(p)
	for i, e := range x.Elements(p) {
		if at != e {
			t.Fatalf("element %d of %.40s is at %d, want %d", i, x.Raw(p), at, e)
		}
		at = x.Next(p, at)
	}
	if at != NoPos {
		t.Fatalf("behind the last element of %.40s stands %.40s", x.Raw(p), x.Raw(at))
	}
}

// TestIndexFloat checks that a number reads as the double that strconv makes
// of it, that one with thousands of digits does so as well, and that one that
// overflows is none.
func TestIndexFloat(t *testing.T) {
	for _, lit := range []string{
		"0", "-0", "0.0e5", "1", "-1.5", "0.7", "1e-7", "12345678901234567890", "1.00000000000000000000000000000001",
		"2.2250738585072014e-308", "1e400", "-1e400", "1e-400", "0.1e1", "100e-2", strings.Repeat("9", 300), strings.Repeat("9", 400),
		"0." + strings.Repeat("0", 5000) + "15e5000", "1" + strings.Repeat("0", 5000) + "e-5000", "1e99999999999999999999", "1e-99999999999999999999",
	} {
		want, err := strconv.ParseFloat(lit, 64)
		x := newIndex(t, "["+lit+`,"1"]`)
		if got, ok := x.Float(1); ok != (err == nil) || ok && got != want {
			t.Errorf("Float(%.40s) = %v, %v, want %v", lit, got, ok, want)
		}
		if _, ok := x.Float(2); ok {
			t.Error("a string reads as a number")
		}
	}
}

// FuzzIndex checks that an Index accepts what a Scanner accepts, with the
// same tokens in the same order, and that each value has one path.
func FuzzIndex(f *testing.F) {
	addSeeds(f)
	f.Fuzz(func(t *testing.T, data []byte) {
		x, err := NewIndex(data, IndexOptions{})
		want := Validate(data, ScanOptions{})
		if (err == nil) != (want == nil) {
			t.Fatalf("NewIndex = %v, Validate = %v", err, want)
		}
		var c ObjectChecker
		quoted, invalid := AppendStringBytes(nil, data)
		if invalid == nil {
			c.Grow(MemberNames(quoted[1 : len(quoted)-1]))
		}
		room := cap(c.scan.names.keys)
		object := bytes.HasPrefix(bytes.TrimLeft(data, " \t\r\n"), []byte("{"))
		if err := c.Check(data); (err == nil) != (want == nil && object) {
			t.Fatalf("Check = %v, Validate = %v", err, want)
		} else if invalid == nil && cap(c.scan.names.keys) != room {
			t.Fatalf("a text has more than %d names", room)
		}
		if err != nil {
			checkRejection(t, data, err)
			return
		}
		s := NewScanner(data, ScanOptions{})
		paths := map[string]Kind{}
		for p := range x.All(0) {
			// A name and its value share a path. No other value has it, unless
			// the path leaves out a name that is not plain.
			if p < 64 {
				path := x.Path(p)
				if k, seen := paths[path]; seen && k != KindName && !strings.Contains(path, "*") {
					t.Fatalf("Path(%d) = %q is that of another value", p, path)
				}
				paths[path] = x.Kind(p)
			}
			tok, err := s.Next()
			for err == nil && (tok.Kind == KindObjectEnd || tok.Kind == KindArrayEnd) {
				tok, err = s.Next()
			}
			if err != nil {
				t.Fatalf("the Index has more values than the text: %v", err)
			}
			got := x.Token(p)
			if got.Kind != tok.Kind || got.Offset != tok.Offset || got.Escaped != tok.Escaped {
				t.Fatalf("Token(%d) = %+v, want %+v", p, got, tok)
			}
			if tok.Kind != KindObjectStart && tok.Kind != KindArrayStart && x.Text(p) != s.Text(tok) {
				t.Fatalf("Text(%d) = %q, want %q", p, x.Text(p), s.Text(tok))
			}
			if err := Validate(x.Raw(p), ScanOptions{}); err != nil {
				t.Fatalf("Raw(%d) is no JSON text: %v", p, err)
			}
			if p < 64 && tok.Kind == KindArrayStart {
				checkWalk(t, x, p)
			}
		}
	})
}
