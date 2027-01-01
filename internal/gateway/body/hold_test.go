// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package body

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
)

// prepared has q gate the body b.
func prepared(t *testing.T, q *Request, bud *Budget, b string) {
	t.Helper()
	if err := q.Prepare(context.Background(), strings.NewReader(b), -1, true, 1<<20, bud, 0); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
}

// held returns the bytes of q and what releases them.
func held(t *testing.T, q *Request) (b []byte, release func()) {
	t.Helper()
	b, release, err := q.Hold()
	if err != nil {
		t.Fatalf("Hold: %v", err)
	}
	return b, release
}

// TestHoldOutlivesTheRequest checks a gated body that two still read when its request
// is over: no copy is made of it, later requests that use the same Request and the
// pool of the budget write nothing into it, and its place stays reserved until the
// second one lets go.
func TestHoldOutlivesTheRequest(t *testing.T) {
	bud := NewBudget(1<<20, nil)
	var q Request
	text := strings.Repeat("order ", 1000)
	prepared(t, &q, bud, text)
	at := q.Buffered()
	first, releaseFirst := held(t, &q)
	second, releaseSecond := held(t, &q)
	if &first[0] != &at[0] || &second[0] != &at[0] {
		t.Fatal("Hold copied the body")
	}
	q.Reset()
	for range 4 {
		var other Request
		prepared(t, &other, bud, strings.Repeat("X", len(text)))
		prepared(t, &q, bud, strings.Repeat("Y", len(text)))
		other.Reset()
		q.Reset()
	}
	if string(first) != text {
		t.Error("a held body changed after its request")
	}
	if got := bud.Used(); got != Increment {
		t.Fatalf("the budget has %d bytes with two readers left, want %d", got, Increment)
	}
	releaseFirst()
	releaseFirst()
	if got := bud.Used(); got != Increment || string(second) != text {
		t.Fatalf("the budget has %d bytes with one reader left, want %d and the same bytes", got, Increment)
	}
	releaseSecond()
	if got := bud.Used(); got != 0 {
		t.Errorf("the budget has %d bytes after the last release, want 0", got)
	}
}

// TestHoldReleasedFirst checks a body whose readers are done before its request: the
// Request still has it then, and gives it back itself, also after it was held again.
func TestHoldReleasedFirst(t *testing.T) {
	bud := NewBudget(1<<20, nil)
	var q Request
	prepared(t, &q, bud, "order")
	for range 2 {
		b, release := held(t, &q)
		release()
		if string(b) != "order" || string(q.Buffered()) != "order" || bud.Used() != Increment {
			t.Fatalf("after a release the request has %q and the budget %d bytes", q.Buffered(), bud.Used())
		}
	}
	q.Reset()
	if got := bud.Used(); got != 0 {
		t.Errorf("the budget has %d bytes after Reset, want 0", got)
	}
}

// TestHoldOfReplacedBody checks that Hold keeps the body that the request had when it
// was called, the gate as well as one that a Policy put in its place, each with its
// own reservation, and that the body of the request goes on without it.
func TestHoldOfReplacedBody(t *testing.T) {
	bud := NewBudget(1<<20, nil)
	var q Request
	prepared(t, &q, bud, "as it came")
	gate, releaseGate := held(t, &q)
	if err := q.Replace([]byte("rewritten")); err != nil {
		t.Fatal(err)
	}
	next, releaseNext := held(t, &q)
	if string(gate) != "as it came" || string(next) != "rewritten" || bud.Used() != 2*Increment {
		t.Fatalf("held %q and %q with %d bytes of the budget", gate, next, bud.Used())
	}
	releaseGate()
	if got := bud.Used(); got != Increment {
		t.Errorf("the budget has %d bytes without the gate, want %d", got, Increment)
	}
	q.Reset()
	if got := bud.Used(); got != Increment || string(next) != "rewritten" {
		t.Errorf("the budget has %d bytes after Reset, want those of the held body", got)
	}
	releaseNext()
	if got := bud.Used(); got != 0 {
		t.Errorf("the budget has %d bytes in the end, want 0", got)
	}
}

// TestHoldWithoutMemory checks the bodies that nothing is kept for: none at all, a gate
// that proved empty, and a streamed one, which cannot be held.
func TestHoldWithoutMemory(t *testing.T) {
	bud := NewBudget(1<<20, nil)
	var q Request
	if b, release := held(t, &q); b != nil {
		t.Errorf("Hold of no body = %q", b)
	} else {
		release()
	}
	prepared(t, &q, bud, "")
	b, release := held(t, &q)
	q.Reset()
	release()
	if len(b) != 0 || bud.Used() != 0 {
		t.Errorf("Hold of an empty gate = %q with %d bytes of the budget", b, bud.Used())
	}
	q.SetStream(strings.NewReader("stream"), -1, 1<<20)
	if b, release, err := q.Hold(); b != nil || release != nil || !errors.Is(err, errStreamed) {
		t.Errorf("Hold of a stream = %q, %v, want errStreamed", b, err)
	}
}

// TestHoldConcurrently checks, for the race detector and the count of the budget, that
// readers let go of a body on goroutines of their own while the request ends.
func TestHoldConcurrently(t *testing.T) {
	bud := NewBudget(1<<20, nil)
	var q Request
	want := bytes.Repeat([]byte("v"), 100)
	for range 200 {
		prepared(t, &q, bud, string(want))
		var wg sync.WaitGroup
		for range 3 {
			b, release := held(t, &q)
			wg.Go(func() {
				if !bytes.Equal(b, want) {
					t.Errorf("a held body reads %q", b)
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

// TestAccountDetach checks that bytes taken out of an account stay charged when the
// account gives back everything, that their release counts once, and that a budget
// without room for the increment they take more leaves them where they are.
func TestAccountDetach(t *testing.T) {
	bud := NewBudget(4*Increment, nil)
	var a Account
	a.Bind(bud, Gate, 0)
	if err := a.Reserve(Increment + 10); err != nil {
		t.Fatal(err)
	}
	release, err := a.Detach(Increment)
	if err != nil {
		t.Fatal(err)
	}
	if a.Charged() != 10 || bud.Used() != 2*Increment {
		t.Fatalf("the account has %d bytes and the budget %d after Detach", a.Charged(), bud.Used())
	}
	a.ReleaseAll()
	if got := bud.Used(); got != Increment {
		t.Errorf("the budget has %d bytes, want those taken out", got)
	}
	release()
	release()
	if got := bud.Used(); got != 0 {
		t.Errorf("the budget has %d bytes after the release, want 0", got)
	}

	full := NewBudget(4*Increment, nil) // A quarter of it is the share of the streams.
	a.Bind(full, Gate, 0)
	if err := a.Reserve(3 * Increment); err != nil {
		t.Fatal(err)
	}
	if release, err := a.Detach(Increment + 1); release != nil || !errors.Is(err, ErrBudget) || a.Charged() != 3*Increment {
		t.Errorf("Detach without room = %v with %d bytes left in the account, want ErrBudget and all of them", err, a.Charged())
	}
	a.ReleaseAll()
}
