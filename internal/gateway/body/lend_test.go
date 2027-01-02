// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package body

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// lent has q read the body b of somebody else.
func lent(t *testing.T, q *Request, bud *Budget, b []byte) {
	t.Helper()
	if err := q.Lend(b, 1<<20, bud, 0); err != nil {
		t.Fatalf("Lend: %v", err)
	}
}

// TestLend checks that a lent body is gated like one that was read, and that it is the
// lender's: nothing is copied and nothing reserved, and nobody can append to what lies
// behind it.
func TestLend(t *testing.T) {
	bud := NewBudget(1<<20, nil)
	record := []byte("order 4711;the next record")
	value := record[:10]
	var q Request
	lent(t, &q, bud, value)
	gated, ok := q.Gated()
	buffered := q.Buffered()
	if !ok || &gated[0] != &value[0] || &buffered[0] != &value[0] {
		t.Fatal("Lend copied the body")
	}
	if cap(gated) != len(value) || cap(buffered) != len(value) {
		t.Errorf("the capacity of the body is %d and %d, want its length %d", cap(gated), cap(buffered), len(value))
	}
	if q.ContentLength() != 10 || q.BytesRead() != 10 || !q.Replayable() || q.Streamed() {
		t.Errorf("a lent body has %d bytes, %d of them read, replayable %v, streamed %v", q.ContentLength(), q.BytesRead(), q.Replayable(), q.Streamed())
	}
	first, err := q.Open()
	if err != nil {
		t.Fatal(err)
	}
	begin := make([]byte, 5)
	if n, err := first.Read(begin); string(begin[:n]) != "order" || err != nil {
		t.Errorf("the first reader begins with %q, %v", begin[:n], err)
	}
	second, err := q.Open()
	if err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(second); string(b) != "order 4711" || err != nil {
		t.Errorf("the second reader gives %q, %v", b, err)
	}
	if got := bud.Used(); got != 0 {
		t.Errorf("the budget has %d bytes for a body that the lender has reserved", got)
	}
	q.Reset()
	if _, err := first.Read(make([]byte, 1)); !errors.Is(err, errStale) {
		t.Errorf("a reader after the request gives %v, want errStale", err)
	}
	if string(record) != "order 4711;the next record" {
		t.Errorf("the record is %q after the request", record)
	}
}

// TestLendNothing checks the bodies that are none, and one over the limit, after which
// the Request has no body and the next one can use it.
func TestLendNothing(t *testing.T) {
	bud := NewBudget(1<<20, nil)
	var q Request
	for name, b := range map[string][]byte{"no value": nil, "an empty value": {}} {
		lent(t, &q, bud, []byte("the one before"))
		lent(t, &q, bud, b)
		rc, err := q.Open()
		if _, gated := q.Gated(); gated || rc != http.NoBody || err != nil || q.Buffered() != nil || q.ContentLength() != 0 || q.BytesRead() != 0 {
			t.Errorf("%s is a body of %d bytes", name, q.ContentLength())
		}
	}
	if err := q.Lend([]byte("12345"), 5, bud, 0); err != nil || q.ContentLength() != 5 {
		t.Errorf("Lend at the limit = %v with %d bytes", err, q.ContentLength())
	}
	err := q.Lend([]byte("123456"), 5, bud, 0)
	if _, gated := q.Gated(); !errors.Is(err, ErrTooLarge) || gated || q.ContentLength() != 0 {
		t.Errorf("Lend over the limit = %v with %d bytes, want ErrTooLarge and none", err, q.ContentLength())
	}
	if got := bud.Used(); got != 0 {
		t.Errorf("the budget has %d bytes", got)
	}
}

// TestReplaceLentBody checks what a Policy puts in the place of a lent body: it is
// reserved, whatever it is made of, and the lender's bytes stay as they are. One that
// the budget has no room for leaves the lent body.
func TestReplaceLentBody(t *testing.T) {
	for name, put := range map[string]func(cur []byte) []byte{
		"of its own":        func([]byte) []byte { return []byte("rewritten") },
		"the same bytes":    func(cur []byte) []byte { return cur },
		"a part of them":    func(cur []byte) []byte { return cur[6:] },
		"with more at them": func(cur []byte) []byte { return append(cur, " and more"...) },
	} {
		t.Run(name, func(t *testing.T) {
			bud := NewBudget(1<<20, nil)
			record := []byte("order 4711;the next record")
			var q Request
			lent(t, &q, bud, record[:10])
			cur, _ := q.Gated()
			b := put(cur)
			want := string(b)
			if err := q.Replace(b); err != nil {
				t.Fatal(err)
			}
			got, _ := q.Gated()
			if string(got) != want || overlaps(got, record) {
				t.Errorf("the body is %q (in the record of the lender: %v), want %q", got, overlaps(got, record), want)
			}
			if bud.Used() != Increment || q.BytesRead() != 10 {
				t.Errorf("the budget has %d bytes and the request read %d, want %d and 10", bud.Used(), q.BytesRead(), Increment)
			}
			// What took the place of a lent body is held like any other.
			text, release := held(t, &q)
			q.Reset()
			if string(text) != want || bud.Used() != Increment {
				t.Errorf("held %q with %d bytes of the budget, want %q with %d", text, bud.Used(), want, Increment)
			}
			release()
			if bud.Used() != 0 || string(record) != "order 4711;the next record" {
				t.Errorf("the budget has %d bytes in the end, and the record is %q", bud.Used(), record)
			}
		})
	}
	t.Run("without room", func(t *testing.T) {
		bud := NewBudget(4*Increment, nil) // A quarter of it is the share of the streams.
		var q Request
		lent(t, &q, bud, []byte("order"))
		if err := q.Replace(make([]byte, 3*Increment+1)); !errors.Is(err, ErrBudget) {
			t.Errorf("Replace = %v, want ErrBudget", err)
		}
		if b, _ := q.Gated(); string(b) != "order" || bud.Used() != 0 {
			t.Errorf("the body is %q with %d bytes of the budget, want the lent one and none", b, bud.Used())
		}
	})
}

// TestHoldOfLentBody checks that whoever reads a lent body for longer than its request
// lasts has a reservation that does not end with the lender's: one for all who read it
// at the same time, which the last of them gives back.
func TestHoldOfLentBody(t *testing.T) {
	bud := NewBudget(1<<20, nil)
	value := []byte(strings.Repeat("v", Increment+1))
	var q Request
	lent(t, &q, bud, value)
	for range 2 { // Held, let go of, and held again by the same request.
		_, release := held(t, &q)
		if got := bud.Used(); got != 2*Increment {
			t.Errorf("the budget has %d bytes for a held body, want %d", got, 2*Increment)
		}
		release()
		if got := bud.Used(); got != 0 {
			t.Errorf("the budget has %d bytes once nobody holds the body, want 0", got)
		}
	}
	first, releaseFirst := held(t, &q)
	second, releaseSecond := held(t, &q)
	if &first[0] != &value[0] || &second[0] != &value[0] || cap(first) != len(value) {
		t.Fatal("Hold copied the body")
	}
	q.Reset()
	lent(t, &q, bud, []byte("the next message"))
	if got := bud.Used(); got != 2*Increment {
		t.Errorf("the budget has %d bytes with two readers left, want %d", got, 2*Increment)
	}
	releaseFirst()
	releaseFirst()
	if got := bud.Used(); got != 2*Increment {
		t.Errorf("the budget has %d bytes with one reader left, want %d", got, 2*Increment)
	}
	releaseSecond()
	if got := bud.Used(); got != 0 {
		t.Errorf("the budget has %d bytes after the last release, want 0", got)
	}
}

// TestHoldOfLentBodyWithoutRoom checks that a budget without room for the reservation
// refuses to hold the body, which the request goes on with.
func TestHoldOfLentBodyWithoutRoom(t *testing.T) {
	bud := NewBudget(4*Increment, nil) // A quarter of it is the share of the streams.
	var q Request
	lent(t, &q, bud, make([]byte, 3*Increment+1))
	for range 2 {
		if b, release, err := q.Hold(); b != nil || release != nil || !errors.Is(err, ErrBudget) {
			t.Errorf("Hold without room = %d bytes, %v, want ErrBudget", len(b), err)
		}
	}
	if b, ok := q.Gated(); !ok || len(b) != 3*Increment+1 || bud.Used() != 0 {
		t.Errorf("the body has %d bytes with %d of the budget after Hold failed", len(b), bud.Used())
	}
	lent(t, &q, bud, make([]byte, 3*Increment))
	if _, _, err := q.Hold(); err != nil {
		t.Errorf("Hold of a body that fits = %v", err)
	}
}

// TestHoldOfLentBodyConcurrently checks, for the race detector and the count of the
// budget, that readers come and go on goroutines of their own while the request ends.
func TestHoldOfLentBodyConcurrently(t *testing.T) {
	bud := NewBudget(1<<20, nil)
	want := bytes.Repeat([]byte("v"), 100)
	var q Request
	for range 200 {
		lent(t, &q, bud, want)
		var wg sync.WaitGroup
		for range 3 {
			b, release := held(t, &q)
			wg.Go(func() {
				if !bytes.Equal(b, want) {
					t.Errorf("a held body reads %q", b)
				}
				if used := bud.Used(); used != Increment {
					t.Errorf("the budget has %d bytes while the body is read, want %d", used, Increment)
				}
				release()
			})
		}
		q.Reset()
		wg.Wait()
		if got := bud.Used(); got != 0 {
			t.Fatalf("the budget has %d bytes once everyone let go, want 0", got)
		}
	}
}
