// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonval

import (
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// errNoRoom is what the budgets of the tests refuse with.
var errNoRoom = errors.New("no room")

// ledger returns a budget of limit bytes, or without a limit for 0.
func ledger(limit int64) *allocs.Ledger { return &allocs.Ledger{Limit: limit, Refusal: errNoRoom} }

// decoderBytes is what a decode holds that no budget knows of, whatever it
// reads: the Decoder and the lists of the containers that are open.
const decoderBytes = 2 << 10

// forms returns the forms that a Decoder builds objects in.
func forms() []struct {
	name string
	o    Options
} {
	return []struct {
		name string
		o    Options
	}{{"object", Options{}}, {"map", Options{MapObjects: true}}}
}

// TestMeter checks that a Meter asks its budget in steps, that it asks for no
// more than it needs where the budget has no more, that at the end only what is
// used stays reserved, and that nothing does once it is dropped.
func TestMeter(t *testing.T) {
	var m Meter
	l := ledger(0)
	m.Begin(l)
	if err := m.Reserve(1); err != nil || l.Reserved != firstStep {
		t.Errorf("the first byte: %v, reserved %d, want %d", err, l.Reserved, firstStep)
	}
	for l.Reserved < 4*lastStep {
		had := l.Reserved
		if err := m.Reserve(1); err != nil {
			t.Fatal(err)
		}
		if step := l.Reserved - had; step != 0 && step != min(had, lastStep) {
			t.Fatalf("%d more bytes past %d, want as many again up to %d", step, had, lastStep)
		}
	}
	if err := m.Reserve(1 << 20); err != nil {
		t.Fatal(err)
	}
	m.Release(1 << 20)
	used := m.used
	if got := m.End(); got != used || l.Reserved != used {
		t.Errorf("end = %d with %d reserved, want %d", got, l.Reserved, used)
	}

	l = ledger(10)
	m.Begin(l)
	if err := m.Reserve(4); err != nil || l.Reserved != 4 {
		t.Errorf("4 bytes of 10: %v, reserved %d", err, l.Reserved)
	}
	if err := m.Reserve(7); err != errNoRoom || l.Reserved != 4 || m.used != 4 { //nolint:errorlint // the error of the budget itself, not one that wraps it
		t.Errorf("7 more: %v, reserved %d, used %d", err, l.Reserved, m.used)
	}
	if err := m.Reserve(6); err != nil || l.Reserved != 10 {
		t.Errorf("6 more: %v, reserved %d", err, l.Reserved)
	}
	if m.Drop(); l.Reserved != 0 {
		t.Errorf("%d bytes stay reserved after a drop", l.Reserved)
	}
	m.Begin(nil)
	if err := m.Reserve(1 << 60); err != nil {
		t.Errorf("without a budget: %v", err)
	}
	if got := m.End(); got != 1<<60 {
		t.Errorf("end without a budget = %d", got)
	}
}

// TestAdd lets a list grow element by element: the heap in use never passes what is
// reserved, what stays counted is the array of the list, and an element that the
// budget has no room for leaves the list as it was.
func TestAdd(t *testing.T) {
	measureHeap(t)
	type item struct {
		name string
		at   int
	}
	for _, n := range []int{1, 2, 100, 257, 5000, 100_000} {
		var m Meter
		l := ledger(0)
		l.Heap = allocs.Watch()
		m.Begin(l)
		var list []item
		for i := range n {
			longer, err := Add(&m, list, item{name: "x", at: i})
			if err != nil {
				t.Fatal(err)
			}
			list = longer
		}
		if held := ListSize[item](cap(list)); m.used != held || cap(list) > 2*n {
			t.Errorf("a list of %d is counted with %d bytes, and its array of %d takes %d", n, m.used, cap(list), held)
		}
		if m.End(); l.Reserved < ListSize[item](n) {
			t.Errorf("%d bytes stay reserved for a list of %d", l.Reserved, n)
		}
		l.Heap.Compare(l.Reserved)
		if l.Heap.Over > 1<<10 {
			t.Errorf("a list of %d: the heap was %d bytes above what was reserved", n, l.Heap.Over)
		}
		for i := range list {
			if list[i].at != i {
				t.Fatalf("a list of %d has %d at %d", n, list[i].at, i)
			}
		}
		runtime.KeepAlive(list)
	}

	l := ledger(ListSize[item](4) + ListSize[item](8) - 1)
	var list []item
	var err error
	for len(list) < 4 {
		if list, err = Add(l, list, item{at: len(list)}); err != nil {
			t.Fatal(err)
		}
	}
	had := l.Reserved
	longer, err := Add(l, list, item{at: 4})
	if err != errNoRoom || len(longer) != 4 || &longer[0] != &list[0] || l.Reserved != had { //nolint:errorlint // the error of the budget itself, not one that wraps it
		t.Errorf("a fifth element without room: %v, %d elements, %d bytes reserved after %d", err, len(longer), l.Reserved, had)
	}
}

// TestPile checks that a pile returns the last items in the order in which they
// came, over any number of blocks, that it does not allocate where items come and
// go around the edge of a block, and that it gives back what it took.
func TestPile(t *testing.T) {
	const size = slotBytes
	block := blockOf(size)
	for _, n := range []int{0, 1, firstItems, firstItems + 1, block - 1, block, block + 1, 3*block + 5} {
		var m Meter
		l := ledger(0)
		m.Begin(l)
		var p pile[any]
		for i := range n {
			if err := p.push(&m, size, i); err != nil {
				t.Fatal(err)
			}
		}
		if want := int64(n) * size; m.used < want || m.used > 2*want+3*blockSize/2 {
			t.Errorf("%d items: %d bytes used", n, m.used)
		}
		for left := n; left > 0; {
			items := p.pop(&m, min(left, 1000))
			for i, item := range items {
				if want := left - len(items) + i; item != want {
					t.Fatalf("%d items: got %v, want %d", n, item, want)
				}
			}
			left -= len(items)
		}
		p.drop(&m)
		if m.used != 0 {
			t.Errorf("%d items: %d bytes used after drop", n, m.used)
		}
		if used := reflect.ValueOf(p.first[:cap(p.first)]); cap(p.first) > block || used.Len() > 0 && !reflect.DeepEqual(p.first[:cap(p.first)], make([]any, cap(p.first))) {
			t.Errorf("%d items: the block that the pile keeps still refers to them", n)
		}
	}
	var m Meter
	m.Begin(nil)
	var p pile[any]
	for range block {
		_ = p.push(&m, size, nil)
	}
	_ = p.push(&m, size, nil)
	p.pop(&m, 1)
	if n := testing.AllocsPerRun(100, func() {
		_ = p.push(&m, size, nil)
		p.pop(&m, 1)
		p.pop(&m, 1)
		_ = p.push(&m, size, nil)
	}); n != 0 {
		t.Errorf("a push and a pop at the edge of a block allocate %v times", n)
	}
}

// held decodes text with a Decoder of its own and returns what the values hold,
// what DecodeWithin says that they do, and the budget with what it recorded.
func decodeHeld(t *testing.T, text []byte, o Options) (live, held int64, l *allocs.Ledger) {
	t.Helper()
	l = ledger(0)
	l.Heap = allocs.Watch()
	live = allocs.Held(func() any {
		v, _, n, err := NewDecoder(o).DecodeWithin(text, l)
		if err != nil {
			t.Fatal(err)
		}
		held = n
		return v
	})
	runtime.KeepAlive(text)
	return live, held, l
}

// checkHeld checks one decode: what stays reserved is what the values hold, up to
// a share of most more, and while it decoded the heap was never above what was
// reserved.
func checkHeld(t *testing.T, text []byte, o Options, most float64) {
	t.Helper()
	live, held, l := decodeHeld(t, text, o)
	if l.Reserved != held {
		t.Errorf("%d bytes stay reserved, DecodeWithin says %d", l.Reserved, held)
	}
	if held < live-heapNoise || float64(held) > (1+most)*float64(live)+heapNoise {
		t.Errorf("reserved %d for values that hold %d (%.3f), want at most %.2f times as much", held, live, float64(held)/float64(live), 1+most)
	}
	if l.Heap.Over > decoderBytes {
		t.Errorf("the heap was %d bytes above what was reserved", l.Heap.Over)
	}
}

// TestDecodeWithinMostPerByte checks how much of the memory a byte of a text and
// a byte of its cost take at most, which the shapes with the least text for their
// containers reach.
func TestDecodeWithinMostPerByte(t *testing.T) {
	most := map[string]float64{}
	for _, form := range forms() {
		for _, s := range shapes(t) {
			text := []byte(s.text(100 << 10))
			_, cost, held, err := NewDecoder(form.o).DecodeWithin(text, ledger(0))
			if err != nil {
				t.Fatal(err)
			}
			most[form.name] = max(most[form.name], float64(held)/float64(len(text)))
			most[form.name+" by cost"] = max(most[form.name+" by cost"], float64(held)/float64(cost))
		}
	}
	for name, want := range map[string]float64{"map": 67.2, "map by cost": 4.2, "object": 20, "object by cost": 1.2} {
		if got := most[name]; got > want || got < 0.9*want {
			t.Errorf("%s: the values take up to %.2f bytes for each, want %.2f at most and about as many", name, got, want)
		}
	}
}

// TestMemoryOfBodies checks the bodies that docs/architecture/02-configuration-model.md
// "Body buffering and limits" lists. For each byte of one, as maps, there is what its
// values cost and the memory that they take at the peak of the decode, and for each byte
// of the raw limit the memory of the longest one that passes, whose values may cost
// four times that limit.
func TestMemoryOfBodies(t *testing.T) {
	texts := map[string]string{"orders without a space": "[" + strings.Repeat(order+",", 1<<20/len(order)) + order + "]"}
	for _, s := range shapes(t) {
		texts[s.name] = s.text(1 << 20)
	}
	for _, tt := range []struct {
		name                  string
		cost, memory, longest float64
	}{
		{"long strings", 1, 1.1, 1.1},
		{"API documents", 2.7, 4.6, 4.6},
		{"orders without a space", 3.7, 6.4, 6.4},
		{"object of short names", 6.1, 14, 9},
		{"objects of ten members", 9.1, 14, 6},
		{"one-member objects", 14, 48, 14},
		{"one-digit numbers", 17, 24, 6},
		{"empty objects", 21, 27, 5},
		{"nested objects", 16, 67, 17},
	} {
		text, l := []byte(texts[tt.name]), ledger(0)
		_, cost, _, err := NewDecoder(Options{MapObjects: true}).DecodeWithin(text, l)
		if err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		n := float64(len(text))
		per, memory := float64(cost)/n, float64(l.Peak)/n
		for what, v := range map[string][2]float64{
			"cost": {per, tt.cost}, "memory": {memory, tt.memory}, "memory of the longest": {memory * min(1, 4/per), tt.longest},
		} {
			if got, want := v[0], v[1]; math.Abs(got-want) > want/20 {
				t.Errorf("%s: a %s of %.2f, want about %v", tt.name, what, got, want)
			}
		}
	}
}

// TestDecodeWithinReservesWhatValuesHold checks each shape of body in each form,
// small and large.
func TestDecodeWithinReservesWhatValuesHold(t *testing.T) {
	measureHeap(t)
	for _, form := range forms() {
		for _, s := range shapes(t) {
			// Short strings share their blocks better than they have to, and
			// a map or an index of many tables may need fewer than it can.
			most := 0.08
			if s.name == "escaped names" || s.name == "object of short names" {
				most = 0.4
			}
			for _, size := range []int{1 << 10, 300 << 10} {
				t.Run(fmt.Sprintf("%s/%s/%d", form.name, s.name, size), func(t *testing.T) {
					checkHeld(t, []byte(s.text(size)), form.o, most)
				})
			}
		}
	}
}

// writer writes a random JSON text of a number of values.
type writer struct {
	*rand.Rand
	b           strings.Builder
	left, depth int
}

// size returns a number of elements or members, small most of the time.
func (w *writer) size() int {
	if w.IntN(10) == 0 {
		return w.IntN(2000)
	}
	return w.IntN(12)
}

// text writes what stands between the quotes of a string.
func (w *writer) text() {
	for range w.IntN(1 + w.IntN(12)) {
		w.b.WriteString([]string{"a", "text", `\n`, `\u00e9`, "é", `\ud83d\ude00`, "0123456789"}[w.IntN(7)])
	}
}

// value writes a value, an array or object where kind is 0 or 1, and a scalar
// where no more values are left or the text is as deep as it may be.
func (w *writer) value(kind int) {
	w.left--
	w.depth++
	defer func() { w.depth-- }()
	if w.left <= 0 || w.depth > DefaultMaxDepth {
		kind = 4
	}
	switch kind {
	case 0:
		w.b.WriteByte('[')
		for i := range w.size() {
			if w.left <= 0 {
				break
			}
			if i > 0 {
				w.b.WriteByte(',')
			}
			w.value(w.IntN(8))
		}
		w.b.WriteByte(']')
	case 1:
		w.b.WriteByte('{')
		for i := range w.size() {
			if w.left <= 0 {
				break
			}
			if i > 0 {
				w.b.WriteByte(',')
			}
			w.b.WriteByte('"')
			w.text()
			w.b.WriteString(strconv.Itoa(i) + `":`)
			w.value(w.IntN(8))
		}
		w.b.WriteByte('}')
	case 2, 3:
		w.b.WriteByte('"')
		w.text()
		w.b.WriteByte('"')
	case 4:
		w.b.WriteString([]string{"null", "true", "false"}[w.IntN(3)])
	case 5, 6:
		w.b.WriteString(strconv.Itoa(w.IntN(100)))
	default:
		w.b.WriteString(strconv.FormatFloat(w.NormFloat64(), 'g', -1, 64))
	}
}

// TestDecodeWithinRandomDocuments checks the same of random documents, and that a
// budget changes nothing in what is decoded.
func TestDecodeWithinRandomDocuments(t *testing.T) {
	measureHeap(t)
	rng := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // G404: a fixed seed makes the test the same each time; nothing here is secret.
	for i := range 200 {
		w := writer{Rand: rng, left: rng.IntN(5000)}
		w.value(i % 2)
		text := []byte(w.b.String())
		for _, form := range forms() {
			checkHeld(t, text, form.o, 0.35)
			want, cost, err := Decode(text, form.o)
			if err != nil {
				t.Fatalf("document %d: %v", i, err)
			}
			got, gotCost, _, err := NewDecoder(form.o).DecodeWithin(text, ledger(0))
			if err != nil || gotCost != cost || !reflect.DeepEqual(got, want) {
				t.Errorf("document %d: with a budget %v, cost %d, want cost %d and the same value", i, err, gotCost, cost)
			}
		}
		if t.Failed() {
			t.Fatalf("document %d: %.2000s", i, text)
		}
	}
}

// TestDecodeWithinRefusal checks that a decode never takes more than its budget
// has: with every limit up to what it needs, it ends with the budget's own error
// and leaves nothing reserved, and the Decoder then decodes the next text.
func TestDecodeWithinRefusal(t *testing.T) {
	for _, form := range forms() {
		for _, s := range shapes(t) {
			t.Run(form.name+"/"+s.name, func(t *testing.T) {
				text := []byte(s.text(40 << 10))
				d := NewDecoder(form.o)
				open := ledger(0)
				want, _, held, err := d.DecodeWithin(text, open)
				if err != nil {
					t.Fatal(err)
				}
				refused := 0
				for limit := int64(1); limit <= open.Peak; limit += max(1, open.Peak/50) {
					l := ledger(limit)
					v, _, n, err := d.DecodeWithin(text, l)
					if l.Peak > limit {
						t.Fatalf("limit %d: %d bytes reserved", limit, l.Peak)
					}
					if err == nil {
						if n != held || l.Reserved != held || !reflect.DeepEqual(v, want) {
							t.Fatalf("limit %d: held %d with %d reserved, want %d", limit, n, l.Reserved, held)
						}
						continue
					}
					refused++
					if err != errNoRoom || v != nil || n != 0 || l.Reserved != 0 { //nolint:errorlint // the error of the budget itself, not one that wraps it
						t.Fatalf("limit %d: %v, value %v, held %d, reserved %d; want the budget's error and nothing else", limit, err, v, n, l.Reserved)
					}
				}
				if refused == 0 {
					t.Error("no limit was too small")
				}
				l := ledger(open.Peak)
				if v, _, n, err := d.DecodeWithin(text, l); err != nil || n != held || !reflect.DeepEqual(v, want) {
					t.Errorf("with a limit of %d: %v, held %d, want %d", open.Peak, err, n, held)
				}
			})
		}
	}
}

// TestDecodeWithinFailure checks that a text that fails, in its last byte too,
// leaves nothing reserved, and fails as it does without a budget.
func TestDecodeWithinFailure(t *testing.T) {
	const size = 40 << 10
	cut := func(s string) string { return s[:len(s)-1] }
	for _, form := range forms() {
		for _, s := range shapes(t) {
			text := s.text(size)
			for _, tc := range []struct {
				name, text string
				o          Options
				kind       error
			}{
				{"cut", cut(text), form.o, ErrSyntax},
				{"wrong last byte", cut(text) + "x", form.o, ErrSyntax},
				{"more text", text + "1", form.o, ErrSyntax},
				{"too large", text, Options{MapObjects: form.o.MapObjects, MaxCost: 10000}, ErrTooLarge},
				{"too deep", "[" + text + "]", Options{MapObjects: form.o.MapObjects, MaxDepth: 1}, ErrDepth},
				{"repeated name", `[` + text + `,{"a":1,"b":[1,{"c":2}],"\u0061":2}]`, form.o, ErrDuplicateName},
			} {
				t.Run(form.name+"/"+s.name+"/"+tc.name, func(t *testing.T) {
					l := ledger(0)
					d := NewDecoder(tc.o)
					v, cost, held, err := d.DecodeWithin([]byte(tc.text), l)
					if !errors.Is(err, tc.kind) {
						if errors.Is(tc.kind, ErrTooLarge) && err == nil && cost <= tc.o.MaxCost {
							return // The shape has one small text.
						}
						t.Fatalf("%v, want %v", err, tc.kind)
					}
					if v != nil || held != 0 || l.Reserved != 0 {
						t.Errorf("value %v, held %d, reserved %d; want nothing", v, held, l.Reserved)
					}
					_, wantCost, wantErr := NewDecoder(tc.o).Decode([]byte(tc.text))
					if !reflect.DeepEqual(err, wantErr) || cost != wantCost {
						t.Errorf("%v at cost %d, without a budget %v at cost %d", err, cost, wantErr, wantCost)
					}
				})
			}
		}
	}
}

// TestDecodeWithinSteps checks that a small body takes little from its budget
// beyond what it needs, and that a large one asks once for many values.
func TestDecodeWithinSteps(t *testing.T) {
	small := []byte(strings.TrimSpace(string(readOrders(t))))
	for _, form := range forms() {
		l := ledger(0)
		if _, _, held, err := NewDecoder(form.o).DecodeWithin(small, l); err != nil || l.Calls > 3 || l.Peak > 2*held+firstStep {
			t.Errorf("%s: %d bytes: %v, %d calls, %d reserved for values of %d", form.name, len(small), err, l.Calls, l.Peak, held)
		}
		l = ledger(0)
		if _, _, held, err := NewDecoder(form.o).DecodeWithin([]byte("7"), l); err != nil || l.Peak != firstStep || held != boxBytes {
			t.Errorf("%s: a number: %v, %d reserved, held %d", form.name, err, l.Peak, held)
		}
		large := []byte("[" + strings.Repeat(string(small)+",", 800) + "0]")
		l = ledger(0)
		if _, _, _, err := NewDecoder(form.o).DecodeWithin(large, l); err != nil || int64(l.Calls) > l.Peak/lastStep+10 {
			t.Errorf("%s: %d bytes: %v, %d calls for %d bytes", form.name, len(large), err, l.Calls, l.Peak)
		}
	}
}

// TestDecodeWithinLenient checks that a member which a later one of its name
// replaces is reserved with the others, so that no less than what the object
// holds is.
func TestDecodeWithinLenient(t *testing.T) {
	measureHeap(t)
	var b strings.Builder
	b.WriteString(`{"first":"` + strings.Repeat("x", 100) + `"`)
	for i := range 5000 {
		fmt.Fprintf(&b, `,"name %d":"value %d"`, i%1200, i)
	}
	b.WriteString("}")
	for _, form := range forms() {
		o := form.o
		o.AllowDuplicateNames = true
		live, held, l := decodeHeld(t, []byte(b.String()), o)
		if held < live || l.Reserved != held || l.Heap.Over > decoderBytes {
			t.Errorf("%s: reserved %d (%d), the object holds %d; the heap was %d above", form.name, held, l.Reserved, live, l.Heap.Over)
		}
	}
}

// TestScannerBudget checks that the search for repeated names takes its memory
// from the budget before it uses it, ends the scan with the error of a budget
// that has no more, and gives all of it back at the next Reset.
func TestScannerBudget(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"a":{"b":0}`)
	for i := range 60000 {
		fmt.Fprintf(&b, `,"%d":0`, i)
	}
	b.WriteString("}")
	text := []byte(b.String())
	scan := func(s *Scanner) error {
		for {
			if _, err := s.Next(); err != nil {
				return err
			}
		}
	}
	var s Scanner
	open := ledger(0)
	s.Reset(text, ScanOptions{Budget: open})
	if err := scan(&s); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	const names = 60001
	if open.Reserved < names*NameBytes || open.Reserved > names*NameBytes+pageBytes {
		t.Errorf("%d bytes reserved for %d names", open.Reserved, names)
	}
	s.Reset(nil, ScanOptions{})
	if open.Reserved != 0 {
		t.Errorf("%d bytes still reserved after Reset", open.Reserved)
	}
	for limit := int64(1); limit < open.Peak; limit += open.Peak / 20 {
		l := ledger(limit)
		s.Reset(text, ScanOptions{Budget: l})
		if err := scan(&s); err != errNoRoom || l.Peak > limit { //nolint:errorlint // the error of the budget itself, not one that wraps it
			t.Fatalf("limit %d: %v with up to %d reserved, want the budget's error", limit, err, l.Peak)
		}
		if _, err := s.Next(); err != errNoRoom { //nolint:errorlint // the same
			t.Errorf("limit %d: the next call returns %v", limit, err)
		}
		s.Reset(nil, ScanOptions{})
		if l.Reserved != 0 {
			t.Errorf("limit %d: %d bytes still reserved after Reset", limit, l.Reserved)
		}
	}
	l := ledger(open.Peak)
	if err := Validate(text, ScanOptions{Budget: l}); err != nil || l.Reserved != 0 {
		t.Errorf("Validate = %v, %d bytes reserved after it", err, l.Reserved)
	}
	if err := Validate(text, ScanOptions{Budget: ledger(100)}); err != errNoRoom { //nolint:errorlint // the same
		t.Errorf("Validate without room = %v", err)
	}
	// What an earlier text left in the Scanner counts again for the next one.
	s.Reset(text[:100], ScanOptions{Budget: ledger(0)})
	_ = scan(&s)
	l = ledger(0)
	s.Reset(text[:4000], ScanOptions{Budget: l})
	_ = scan(&s)
	if l.Reserved == 0 {
		t.Error("the room that the Scanner had already is not reserved")
	}
	s.Reset(nil, ScanOptions{})
}
