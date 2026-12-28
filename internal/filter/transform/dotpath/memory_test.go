// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dotpath

import (
	"bytes"
	"errors"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// memoryCase is one operation on a document that is large enough for each of its
// buffers to be an allocation of its own.
type memoryCase struct {
	name string
	// run returns how many values the operation acted on.
	run func(e *Editor, dst, capture *jsonval.Buffer) (int, error)
	// most is how much may be reserved at the same time.
	most int64
}

// memoryCases returns the operations on a document of 1.2 MB with 10,000 items, a
// string of 300,000 bytes, and one of 100,000 line feeds, and that document.
func memoryCases(tb testing.TB) (doc []byte, cases []memoryCase) {
	tb.Helper()
	const items, long, feeds = 10_000, 300_000, 100_000
	var b strings.Builder
	b.WriteString(`{"items":[`)
	for i := range items {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"sku":"` + strconv.Itoa(1_000_000+i) + `","secret":"` + strings.Repeat("x", 40) + `"}`)
	}
	b.WriteString(`],"long":"` + strings.Repeat("v", long) + `","feeds":"` + strings.Repeat(`\n`, feeds) + `","claims":{"a":"` + strings.Repeat("c", feeds) + `"}}`)
	doc = []byte(b.String())
	text := func(n int) int64 { return jsonval.AllocSize(int64(n), false) }
	// grown is what a text of n bytes takes while it is moved for the last time,
	// from an array that is too short by one byte to one that is a quarter longer.
	grown := func(n int) int64 { return text(n) + text(n+n/4) }
	payload := bytes.Repeat([]byte("7"), 500_000)
	size, small := len(doc), payload[:100]
	path := func(s string) Path { return mustPath(tb, s) }
	secrets, skus, x, ab := path("items.*.secret"), path("items.*.sku"), path("items.*.x"), path("a.b")
	list, longs, lines, claims := path("items"), path("long"), path("feeds"), path("claims")
	return doc, []memoryCase{
		{"Normalize", func(e *Editor, dst, _ *jsonval.Buffer) (int, error) { return 1, e.Normalize(dst, doc) }, text(size) + 4<<10},
		{"Valid", func(e *Editor, dst, _ *jsonval.Buffer) (int, error) { return 1, e.Valid(doc, dst) }, 4 << 10},
		{"Remove", func(e *Editor, dst, _ *jsonval.Buffer) (int, error) { return e.Remove(dst, doc, secrets) }, text(size)},
		{"Extract one value", func(e *Editor, dst, capture *jsonval.Buffer) (int, error) {
			return e.Extract(dst, doc, longs, capture)
		}, text(size) + text(long+2)},
		{"Extract many values", func(e *Editor, dst, capture *jsonval.Buffer) (int, error) {
			return e.Extract(dst, doc, skus, capture)
		}, text(size) + grown(items*10)},
		{"Collect", func(e *Editor, _, capture *jsonval.Buffer) (int, error) { return e.Collect(doc, secrets, capture) }, grown(items * 43)},
		{"Set one value", func(e *Editor, dst, _ *jsonval.Buffer) (int, error) { return e.Set(dst, doc, ab, payload) }, text(size + len(payload) + 100)},
		{"Set many values", func(e *Editor, dst, _ *jsonval.Buffer) (int, error) { return e.Set(dst, doc, x, small) }, grown(size + items*105)},
		{"Append", func(e *Editor, dst, _ *jsonval.Buffer) (int, error) { return 1, e.Append(dst, doc, list, payload) }, text(size + len(payload) + 100)},
		{"Replace", func(e *Editor, dst, _ *jsonval.Buffer) (int, error) {
			return e.Replace(dst, doc, lines, lit("\n", "--"))
		}, text(size) + text(feeds)},
		{"RewriteObjects", func(e *Editor, dst, _ *jsonval.Buffer) (int, error) {
			return e.RewriteObjects(dst, doc, claims, rewriterFunc(func(dst *jsonval.Buffer, obj []byte) error {
				dst.Append(obj)
				return nil
			}))
		}, text(size)},
	}
}

// TestEditorReservesFirst runs every operation with a budget that compares what it
// gave out with the heap: the memory of both outputs and of a string that is
// unescaped for a Replacer is reserved before it is taken, no more than the
// operation needs is, and none is left when the buffers are empty.
func TestEditorReservesFirst(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	doc, cases := memoryCases(t)
	var e Editor
	for _, c := range cases {
		var dst, capture jsonval.Buffer
		l := &allocs.Ledger{}
		l.Heap = allocs.Watch()
		dst.Reset(l, 0)
		capture.Reset(l, 0)
		if n, err := c.run(&e, &dst, &capture); n == 0 || err != nil {
			t.Errorf("%s: %d values, %v", c.name, n, err)
		}
		l.Heap.Compare(l.Reserved)
		if l.Heap.Over > 1<<10 {
			t.Errorf("%s: the heap was %d bytes above what was reserved", c.name, l.Heap.Over)
		}
		if l.Peak > c.most {
			t.Errorf("%s: at most %d bytes were reserved, want no more than %d for a document of %d", c.name, l.Peak, c.most, len(doc))
		}
		dst.Reset(nil, 0)
		capture.Reset(nil, 0)
		if l.Reserved != 0 {
			t.Errorf("%s: %d bytes stay reserved", c.name, l.Reserved)
		}
	}
	runtime.KeepAlive(cases)
}

// TestEditorBudgetRefuses refuses each reservation of every operation in turn: the
// operation returns the error of the budget itself, so its caller tells it from a
// fault of the document, and nothing stays reserved.
func TestEditorBudgetRefuses(t *testing.T) {
	refused := errors.New("refused")
	_, cases := memoryCases(t)
	var e Editor
	for _, c := range cases {
		for after := 0; ; after++ {
			var dst, capture jsonval.Buffer
			l := &allocs.Ledger{After: after, Refusal: refused}
			if after == 0 {
				l.Limit = 1
			}
			dst.Reset(l, 0)
			capture.Reset(l, 0)
			_, err := c.run(&e, &dst, &capture)
			calls := l.Calls
			dst.Reset(nil, 0)
			capture.Reset(nil, 0)
			if l.Reserved != 0 {
				t.Errorf("%s with %d reservations: %d bytes stay reserved", c.name, after, l.Reserved)
			}
			if err == nil && after > 0 && calls <= after {
				break
			}
			if err != refused { //nolint:errorlint // the error of the budget itself, not one that wraps it
				t.Fatalf("%s with %d reservations: %v, want the budget's error", c.name, after, err)
			}
		}
	}
}

// TestEditorHoldsNoBody checks that an Editor and buffers that were given back refer
// to nothing of the documents that they worked on, so that they may wait in a pool.
func TestEditorHoldsNoBody(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	h := allocs.Watch()
	e, dst, capture := new(Editor), new(jsonval.Buffer), new(jsonval.Buffer)
	func() {
		_, cases := memoryCases(t)
		for _, c := range cases {
			if n, err := c.run(e, dst, capture); n == 0 || err != nil {
				t.Errorf("%s: %d values, %v", c.name, n, err)
			}
			dst.Drop()
			capture.Drop()
		}
	}()
	// The arrays of short texts and the stacks of the scanners stay.
	if h.Compare(0); h.Over > 256<<10 {
		t.Errorf("%d bytes stay in use", h.Over)
	}
	runtime.KeepAlive(e)
	runtime.KeepAlive(dst)
	runtime.KeepAlive(capture)
}
