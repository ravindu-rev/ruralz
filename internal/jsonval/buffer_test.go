// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonval

import (
	"bytes"
	"errors"
	"math/rand/v2"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// writes returns the ways to put p into a Buffer, for text without an escape.
func writes(p []byte) map[string]func(t *Buffer) {
	return map[string]func(t *Buffer){
		"Append":        func(t *Buffer) { t.Append(p) },
		"AppendText":    func(t *Buffer) { t.AppendText(string(p)) },
		"AppendEscaped": func(t *Buffer) { t.AppendEscaped(p) },
		"AppendByte": func(t *Buffer) {
			for _, c := range p {
				t.AppendByte(c)
			}
		},
		"Grow": func(t *Buffer) {
			t.Grow(len(p))
			t.Append(p)
		},
		"Extend": func(t *Buffer) {
			t.Extend(len(p), func(dst []byte) ([]byte, error) { return append(dst, p...), nil })
		},
		"Spare": func(t *Buffer) {
			if text, ok := t.Spare(len(p)); ok {
				t.Set(append(text, p...))
			}
		},
		"Fill": func(t *Buffer) {
			t.Fill(func(dst []byte, _ int) (int, error) {
				copy(dst, p)
				return len(p), nil
			})
		},
	}
}

// TestBufferReservesBeforeItGrows writes texts in pieces of any size, and checks
// that the heap in use never passes what is reserved, that a growing text takes no
// more than its array and one a quarter larger beside it, and that all that is
// reserved at the end is what the text holds.
func TestBufferReservesBeforeItGrows(t *testing.T) {
	measureHeap(t)
	r := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // The seed is fixed, so that each run has the same pieces.
	source := bytes.Repeat([]byte("0123456789abcdef"), 1<<16)
	text := string(source)
	for name := range writes(nil) {
		if name == "AppendByte" {
			continue
		}
		for _, size := range []int{1, 600, 5000, 40_000, 70_000, 300_000, 1 << 20} {
			var b Buffer
			l := ledger(0)
			l.Heap = allocs.Watch()
			b.Reset(l, 0)
			var want []byte
			for at := 0; at < size; {
				n := min(1+r.IntN(1+size/3), size-at)
				if name == "AppendText" {
					b.AppendText(text[at : at+n])
				} else {
					writes(source[at : at+n])[name](&b)
				}
				at += n
			}
			want = source[:size]
			if err := b.Err(); err != nil || !bytes.Equal(b.Bytes(), want) {
				t.Fatalf("%s: %d of %d bytes written, %v", name, len(b.Bytes()), size, err)
			}
			if room := int64(cap(b.text)); l.Reserved != min(room, int64(b.room)) || room > 2*int64(size)+4<<10 {
				t.Errorf("%s: %d bytes are reserved for an array of %d and a text of %d", name, l.Reserved, room, size)
			}
			if most := int64(size)*5/2 + 24<<10; l.Peak > most {
				t.Errorf("%s: at most %d bytes were reserved for a text of %d, want no more than %d", name, l.Peak, size, most)
			}
			text, held, err := b.Take()
			if err != nil || !bytes.Equal(text, want) || held != l.Reserved || held < int64(cap(text)) || held > int64(size)*4/3+16<<10 {
				t.Errorf("%s: Take = %d of %d bytes, %d held of %d reserved, %v", name, len(text), size, held, l.Reserved, err)
			}
			l.Heap.Measure(l.Reserved)
			if l.Heap.Over > 1<<10 {
				t.Errorf("%s: the heap was %d bytes above what was reserved for %d", name, l.Heap.Over, size)
			}
			runtime.KeepAlive(text)
		}
	}
	runtime.KeepAlive(source)
	runtime.KeepAlive(text)
}

// TestBufferLimit checks that a text may have just as many bytes as Reset allows,
// that what goes past them is ErrOutputTooLarge by whatever way it is written, and
// that nothing is written after that until the Buffer is used again.
func TestBufferLimit(t *testing.T) {
	for _, most := range []int{1, 100, 5000, 100_000} {
		whole := bytes.Repeat([]byte("x"), most)
		for name, write := range writes(whole) {
			var b Buffer
			l := ledger(0)
			b.Reset(l, most)
			if write(&b); b.Err() != nil || !bytes.Equal(b.Bytes(), whole) || b.Left() != 0 {
				t.Errorf("%s: %d of %d bytes, %d left: %v", name, len(b.Bytes()), most, b.Left(), b.Err())
			}
			b.AppendByte('y')
			b.Fail(errNoRoom)
			b.Append(nil)
			b.Grow(1)
			if err := b.Err(); !errors.Is(err, ErrOutputTooLarge) || !bytes.Equal(b.Bytes(), whole) {
				t.Errorf("%s: a byte past %d: %v with %d bytes written", name, most, err, len(b.Bytes()))
			}
			if _, _, err := b.Take(); !errors.Is(err, ErrOutputTooLarge) {
				t.Errorf("Take of a text that is not whole = %v", err)
			}
			b.Drop()
			if l.Reserved != 0 || b.Err() != nil || len(b.Bytes()) != 0 {
				t.Errorf("%s: after Drop %d bytes are reserved: %v", name, l.Reserved, b.Err())
			}
		}
		for name, write := range writes(append(whole, 'y')) {
			var b Buffer
			b.Reset(nil, most)
			if write(&b); !errors.Is(b.Err(), ErrOutputTooLarge) || len(b.Bytes()) > most+1 {
				t.Errorf("%s: %d bytes where %d may be written: %v", name, most+1, most, b.Err())
			}
		}
	}
}

// TestBufferBudgetRefuses writes a text with a budget that has a little less than
// it takes: Err is the error of the budget itself, no more is ever reserved than
// there is, and nothing stays reserved.
func TestBufferBudgetRefuses(t *testing.T) {
	text := bytes.Repeat([]byte("x"), 100_000)
	for name, write := range writes(text) {
		var b Buffer
		l := ledger(0)
		b.Reset(l, 0)
		write(&b)
		need := l.Peak
		for _, room := range []int64{1, 511, 4096, 60_000, need / 2} {
			l := ledger(room)
			b.Reset(l, 0)
			if write(&b); b.Err() != errNoRoom || l.Peak > room { //nolint:errorlint // the error of the budget itself, not one that wraps it
				t.Errorf("%s with %d bytes: %v, at most %d reserved", name, room, b.Err(), l.Peak)
			}
			if b.Reset(nil, 0); l.Reserved != 0 {
				t.Errorf("%s with %d bytes: %d stay reserved", name, room, l.Reserved)
			}
		}
		// Where the budget has just what the text needs, that is what is asked for.
		exact := AllocSize(int64(len(text)), false)
		if name == "Grow" || name == "Extend" || name == "Append" || name == "AppendText" {
			l := ledger(exact)
			b.Reset(l, 0)
			if write(&b); b.Err() != nil || l.Peak != exact {
				t.Errorf("%s with the %d bytes that it takes: %v, %d reserved", name, exact, b.Err(), l.Peak)
			}
			b.Reset(nil, 0)
		}
	}
	// A step ahead that the budget has no room for is not asked for again.
	var b Buffer
	l := ledger(70_000 + 80_000)
	b.Reset(l, 0)
	b.Append(text[:65_600])
	if b.Append(text[:200]); b.Err() != nil {
		t.Errorf("a text that grows by less than a quarter: %v", b.Err())
	}
}

// TestBufferAgain checks that the array of a small text serves the next one, which
// allocates nothing and reserves only what it fills, and that a large one goes.
func TestBufferAgain(t *testing.T) {
	var b Buffer
	text := bytes.Repeat([]byte("x"), maxScratch)
	for name, write := range writes(text) {
		l := ledger(0)
		b.Reset(l, 0)
		write(&b)
		if l.Reserved != maxScratch {
			t.Errorf("%s: %d bytes are reserved for %d", name, l.Reserved, len(text))
		}
		l = ledger(0)
		if b.Reset(l, 0); l.Reserved != 0 {
			t.Errorf("%s: %d bytes are reserved for an empty text", name, l.Reserved)
		}
		if n := testing.AllocsPerRun(10, func() {
			b.Reset(l, 0)
			b.Append(text[:10])
		}); n != 0 || l.Reserved != firstStep {
			t.Errorf("after %s: a short text allocates %v times and reserves %d bytes, want 0 and %d", name, n, l.Reserved, firstStep)
		}
		b.Reset(nil, 0)
	}
	if b.Append(append(text, 'x')); cap(b.text) <= maxScratch {
		t.Fatal("no large array")
	}
	if b.Drop(); cap(b.text) != 0 {
		t.Errorf("an array of %d bytes stays", cap(b.text))
	}
}

// TestBufferSpare checks that what a function appends behind Spare stands in the array
// that is reserved, that a text can be cut back to fewer bytes and written on, and that a
// text which does not fit has no room and leaves what is there as it is.
func TestBufferSpare(t *testing.T) {
	var b Buffer
	l := ledger(0)
	b.Reset(l, 100)
	for i := range 10 {
		text, ok := b.Spare(10)
		if !ok || cap(text)-len(text) < 10 {
			t.Fatalf("Spare %d has room for %d bytes, %t, want 10", i+1, cap(text)-len(text), ok)
		}
		b.Set(append(text, "0123456789"...))
	}
	if want := strings.Repeat("0123456789", 10); string(b.Bytes()) != want || b.Left() != 0 || l.Reserved != int64(cap(b.Bytes())) {
		t.Errorf("the text is %q with %d bytes left, %d reserved for %d", b.Bytes(), b.Left(), l.Reserved, cap(b.Bytes()))
	}
	b.Set(b.Bytes()[:97])
	b.AppendText("abc")
	if text, ok := b.Spare(1); ok || len(text) != 100 || !errors.Is(b.Err(), ErrOutputTooLarge) {
		t.Errorf("Spare past the limit = %d bytes, %t, %v", len(text), ok, b.Err())
	}
	if !strings.HasSuffix(string(b.Bytes()), "3456abc") {
		t.Errorf("the text ends with %q, want 3456abc", b.Bytes()[93:])
	}
	if b.Drop(); l.Reserved != 0 {
		t.Errorf("%d bytes stay reserved", l.Reserved)
	}
}

// TestBufferSpareString checks that there is room for the JSON form of a string and for
// what comes after it, wherever in its array the text ends, and that a string that fits
// takes no other array.
func TestBufferSpareString(t *testing.T) {
	for _, s := range []string{"", "a", "name", "é", "\"\\\n", "\x01\x02\x03", strings.Repeat("n", 40), strings.Repeat("\x1f", 40)} {
		want, err := AppendString(nil, s)
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, ':')
		for before := range 65 {
			var b Buffer
			l := ledger(0)
			b.Reset(l, before+len(want))
			b.Append(bytes.Repeat([]byte("x"), before))
			was := cap(b.Bytes())
			text, ok := b.SpareString(s, len(":"))
			if !ok || cap(text)-len(text) < len(want) || l.Reserved != int64(cap(text)) {
				t.Fatalf("SpareString(%q) behind %d bytes has room for %d bytes, %t, with %d reserved for %d, want %d", s, before, cap(text)-len(text), ok, l.Reserved, cap(text), len(want))
			}
			if before+len(want) <= was && cap(text) != was {
				t.Errorf("SpareString(%q) behind %d of %d bytes takes an array of %d", s, before, was, cap(text))
			}
			text, _ = AppendString(text, s)
			b.Set(append(text, ':'))
			if !bytes.Equal(b.Bytes()[before:], want) || b.Err() != nil {
				t.Errorf("%q behind %d bytes is %q, %v, want %q", s, before, b.Bytes()[before:], b.Err(), want)
			}
			b.Set(b.Bytes()[:before])
			if _, ok := b.SpareString(s, len(":")+1); ok || !errors.Is(b.Err(), ErrOutputTooLarge) {
				t.Errorf("SpareString(%q) past the limit = %t, %v", s, ok, b.Err())
			}
		}
	}
}

// TestBufferClear checks that the next text of a Buffer that was cleared stands in
// the same array, for which no more is reserved, and is held to the same limit, and
// that an error stays.
func TestBufferClear(t *testing.T) {
	for _, size := range []int{1000, 3 * maxScratch} {
		var b Buffer
		l := ledger(0)
		b.Reset(l, size)
		b.Append(bytes.Repeat([]byte("x"), size))
		array, was, calls := &b.Bytes()[0], l.Reserved, l.Calls
		if b.Clear(); len(b.Bytes()) != 0 || b.Left() != size {
			t.Errorf("%d bytes are left of a text of %d, and %d may follow", len(b.Bytes()), size, b.Left())
		}
		b.Append(bytes.Repeat([]byte("y"), size))
		if b.Err() != nil || &b.Bytes()[0] != array || l.Reserved != was || l.Calls != calls {
			t.Errorf("the next text of %d bytes: %v, %d bytes reserved after %d", size, b.Err(), l.Reserved, was)
		}
		b.AppendByte('z')
		if b.Clear(); !errors.Is(b.Err(), ErrOutputTooLarge) {
			t.Errorf("Clear after a text past the limit: %v", b.Err())
		}
		if b.Drop(); l.Reserved != 0 {
			t.Errorf("%d bytes stay reserved", l.Reserved)
		}
	}
}

// TestBufferTake checks which texts Take copies: those out of an array that the
// Buffer keeps, and those that fill little of a large one, unless the budget has
// no room for the copy.
func TestBufferTake(t *testing.T) {
	large := 4 * maxScratch
	for _, tc := range []struct {
		name string
		room int // what Grow makes
		size int
		// spare is what the budget has beside the array.
		spare  int64
		copied bool
		err    error
	}{
		{"small", 0, 1000, 1024, true, nil},
		{"small without room", 0, 1000, 1023, false, errNoRoom},
		{"large", large, large, 0, false, nil},
		{"nearly full", large, large / 4 * 3, 1 << 20, false, nil},
		{"mostly empty", large, large/4*3 - 1, 1 << 20, true, nil},
		{"mostly empty without room", large, 10, 15, false, nil},
		{"empty", large, 0, 0, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var b Buffer
			l := ledger(0)
			b.Reset(l, 0)
			b.Grow(tc.room)
			b.Append(bytes.Repeat([]byte("x"), tc.size))
			array, was := b.text[:cap(b.text)], l.Reserved
			l.Limit = was + tc.spare
			text, held, err := b.Take()
			if err != tc.err { //nolint:errorlint // the error of the budget itself, not one that wraps it
				t.Fatalf("Take = %v, want %v", err, tc.err)
			}
			if err != nil {
				if b.Drop(); l.Reserved != 0 || held != 0 {
					t.Errorf("%d bytes stay reserved, %d of them held", l.Reserved, held)
				}
				return
			}
			if text == nil || len(text) != tc.size || held < int64(cap(text)) || held != l.Reserved {
				t.Errorf("%d bytes in an array of %d, %d held of %d reserved", len(text), cap(text), held, l.Reserved)
			}
			if copied := cap(text) == 0 || &text[:1][0] != &array[0]; copied != tc.copied {
				t.Errorf("copied = %v, want %v", copied, tc.copied)
			}
			if b.Append([]byte("y")); tc.size > 0 && text[0] != 'x' {
				t.Error("the next text overwrites the one that was taken")
			}
		})
	}
}

// TestBufferFinish checks that the last text of a Buffer goes with its array, small
// ones too, unless it leaves that mostly empty, by more than a few hundred bytes, or the
// array was made for an earlier text and is not reserved whole.
func TestBufferFinish(t *testing.T) {
	for _, tc := range []struct {
		name string
		// first is the length of an earlier text in the Buffer.
		first, size int
		spare       int64
		copied      bool
	}{
		{"small", 0, 1000, 0, false},
		{"small and a few hundred bytes empty", 0, 700, 704, false},
		{"mostly empty", 0, 1100, 1152, true},
		{"mostly empty without room", 0, 1100, 1151, false},
		{"large", 0, 2 * maxScratch, 0, false},
		{"empty", 0, 0, 0, true},
		{"after a longer text", 30_000, 10_000, 10_240, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var b Buffer
			l := ledger(0)
			b.Reset(l, 0)
			if tc.first > 0 {
				b.Append(bytes.Repeat([]byte("y"), tc.first))
				b.Drop()
			}
			b.Append(bytes.Repeat([]byte("x"), tc.size))
			array := b.text[:cap(b.text)]
			l.Limit = l.Reserved + tc.spare
			text, held, err := b.Finish()
			if err != nil || text == nil || len(text) != tc.size || held < int64(cap(text)) || held != l.Reserved {
				t.Fatalf("%d bytes in an array of %d, %d held of %d reserved, %v", len(text), cap(text), held, l.Reserved, err)
			}
			if copied := cap(text) == 0 || &text[:1][0] != &array[0]; copied != tc.copied {
				t.Errorf("copied = %v, want %v", copied, tc.copied)
			}
		})
	}
	var b Buffer
	b.Reset(nil, 1)
	b.AppendText("ab")
	if text, held, err := b.Finish(); text != nil || held != 0 || !errors.Is(err, ErrOutputTooLarge) {
		t.Errorf("Finish of a text that is not whole = %q, %d, %v", text, held, err)
	}
	for _, room := range []int{0, 1, 1000, 2 * maxScratch} {
		l := ledger(0)
		b.Reset(l, 0)
		b.Grow(room)
		if text, held, err := b.Finish(); text == nil || cap(text) != 0 || held != 0 || l.Reserved != 0 || err != nil {
			t.Errorf("Finish of no text with room for %d bytes = %v with room for %d, %d held of %d reserved, %v", room, text, cap(text), held, l.Reserved, err)
		}
	}
}

// TestBufferFill checks that a writer whose text fits into the first room is asked
// once, that one with more is asked again with room for just that, and that its
// error stays.
func TestBufferFill(t *testing.T) {
	for _, size := range []int{0, 1, firstStep, firstStep + 1, maxScratch + 1, 300_000} {
		var b Buffer
		l := ledger(0)
		b.Reset(l, 1<<20)
		b.Append([]byte("before "))
		var rooms []int
		b.Fill(func(dst []byte, most int) (int, error) {
			if most != 1<<20-len("before ") {
				t.Errorf("%d bytes may be written", most)
			}
			rooms = append(rooms, len(dst))
			copy(dst, strings.Repeat("x", size))
			return size, nil
		})
		if err := b.Err(); err != nil || string(b.Bytes()) != "before "+strings.Repeat("x", size) {
			t.Errorf("%d bytes: %d written, %v", size, len(b.Bytes()), err)
		}
		if want := 1 + min(1, size/firstStep); len(rooms) != want || rooms[want-1] < size {
			t.Errorf("%d bytes: asked with room for %v", size, rooms)
		}
	}
	var b Buffer
	b.Fill(func([]byte, int) (int, error) { return 5, errNoRoom })
	if !errors.Is(b.Err(), errNoRoom) || len(b.Bytes()) != 0 {
		t.Errorf("a writer that fails: %v with %d bytes", b.Err(), len(b.Bytes()))
	}
	b.Fill(func([]byte, int) (int, error) {
		t.Error("a writer is asked after a failure")
		return 0, nil
	})
}

// TestBufferEscapes checks that AppendEscaped writes what AppendString writes
// between the quotes, and refuses text that is not UTF-8.
func TestBufferEscapes(t *testing.T) {
	var b Buffer
	for _, piece := range []string{"", "plain", "\"\\\n\x01", strings.Repeat("\x02é", 5000), "</a>"} {
		b.AppendEscaped([]byte(piece))
	}
	want, _ := AppendString(nil, "plain\"\\\n\x01"+strings.Repeat("\x02é", 5000)+"</a>")
	if !bytes.Equal(b.Bytes(), want[1:len(want)-1]) || b.Err() != nil {
		t.Errorf("%d bytes, want %d: %v", len(b.Bytes()), len(want)-2, b.Err())
	}
	if b.AppendEscaped([]byte("a\xff")); !errors.Is(b.Err(), ErrInvalidUTF8) {
		t.Errorf("invalid UTF-8 = %v", b.Err())
	}
	b.Drop()
	b.Extend(4, func(dst []byte) ([]byte, error) { return append(dst, "ab"...), ErrInvalidNumber })
	if !errors.Is(b.Err(), ErrInvalidNumber) {
		t.Errorf("the error of what Extend calls = %v", b.Err())
	}
}

// TestBufferIsABudget checks that what a writer holds beside its text comes from
// the budget of the Buffer.
func TestBufferIsABudget(t *testing.T) {
	var b Buffer
	if err := b.Reserve(1 << 40); err != nil {
		t.Errorf("without a budget: %v", err)
	}
	b.Release(1 << 40)
	l := ledger(1000)
	b.Reset(l, 0)
	if err := b.Reserve(600); err != nil || l.Reserved != 600 {
		t.Errorf("Reserve = %v, %d reserved", err, l.Reserved)
	}
	if err := b.Reserve(600); !errors.Is(err, errNoRoom) || b.Err() != nil {
		t.Errorf("Reserve past the budget = %v, and the text has %v", err, b.Err())
	}
	b.Release(600)
	if l.Reserved != 0 {
		t.Errorf("%d bytes stay reserved", l.Reserved)
	}
}

// TestCompactorEscapes checks that the text of a string with escapes in any order
// is written as AppendString writes what it reads as.
func TestCompactorEscapes(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4)) //nolint:gosec // The seed is fixed, so that each run has the same texts.
	pieces := []string{"a", "é", "/", `\/`, `\"`, `\\`, `\n`, `\t`, `\b`, `\f`, `\r`, jsonEsc("~u0000"), jsonEsc("~u000A"), jsonEsc("~u0041"), jsonEsc("~u00E9"), jsonEsc("~uD83D~uDE00"), jsonEsc("~u005c"), jsonEsc("~u0022")}
	var c Compactor
	for range 2000 {
		var raw strings.Builder
		for range r.IntN(12) {
			raw.WriteString(pieces[r.IntN(len(pieces))])
		}
		in := []byte(`"` + raw.String() + `"`)
		want, err := AppendString(nil, Unescaped(in[1:len(in)-1]))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := c.Append(nil, in); err != nil || !slices.Equal(got, want) || len(got) > len(in) {
			t.Fatalf("Append(%s) = %s, %v; want %s", in, got, err, want)
		}
		if n := MinimalLen(in[1 : len(in)-1]); n != len(want)-2 {
			t.Fatalf("MinimalLen(%s) = %d, want %d", in[1:len(in)-1], n, len(want)-2)
		}
	}
}
