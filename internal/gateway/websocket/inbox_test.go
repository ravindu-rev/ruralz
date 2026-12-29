// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"encoding/base64"
	"errors"
	"runtime"
	"strings"
	"testing"
	"weak"

	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// shelf is the holder of an inbox, which looks at what still refers to a message
// whenever its bytes go back.
type shelf struct {
	t *testing.T
	// held is what the messages take, and full refuses every other one.
	held int
	full bool
	// data are the payloads in the inbox by the bytes that each takes, which differ.
	data map[int]weak.Pointer[byte]
}

// Reserve implements holder.
func (s *shelf) Reserve(n int) bool {
	if s.full {
		return false
	}
	s.held += n
	return true
}

// Release implements holder.
func (s *shelf) Release(n int) {
	runtime.GC()
	if p, ok := s.data[n]; ok && p.Value() != nil {
		s.t.Errorf("%d bytes go back while something refers to the message they were for", n)
	}
	delete(s.data, n)
	s.held -= n
}

// Beside implements holder.
func (*shelf) Beside(_ int, move func()) { move() }

// newShelf returns an empty inbox for messages of most bytes and its holder.
func newShelf(t *testing.T, most int) (*inbox, *shelf) {
	s := &shelf{t: t, data: map[int]weak.Pointer[byte]{}}
	return newInbox(most, s, newGate()), s
}

// textOf returns the data of a text message as it comes, and bytesOf that of a binary
// one.
func textOf(s string) payload { return payload{raw: []byte(s), enc: base64.StdEncoding.Strict()} }

func bytesOf(s string) payload {
	return payload{raw: []byte(s), binary: true, enc: base64.StdEncoding.Strict()}
}

// add puts a message of n bytes in the inbox, which has to take it.
func (s *shelf) add(b *inbox, n int) {
	s.t.Helper()
	if now, err := b.put(textOf(strings.Repeat("a", n)), 0); now.Status != 0 || err != nil {
		s.t.Fatalf("a message of %d bytes = %+v, %v", n, now, err)
	}
	s.data[takes(n)] = weak.Make(&b.last.data[0])
}

// TestInboxBounds checks what a client that takes nothing costs: the message on its way
// out, which counts for nothing, and behind it those that limits.maxChunkBytes has room
// for with what each takes beside its payload, one at least however long it is. The one
// that is too many ends the session at once.
func TestInboxBounds(t *testing.T) {
	const most = 1000
	limit, budget := Both(CodeTryAgain, stream.CodeTooLarge), Both(CodeTryAgain, codeSlow)
	large := Both(CodeTooLarge, stream.CodeTooLarge)
	for _, tt := range []struct {
		name string
		// before are the lengths of the messages in the inbox, the first of which is
		// on its way out when busy says so.
		before []int
		busy   bool
		next   int
		lost   loss
		full   bool
		// now ends the session at once, and end behind the messages before it.
		now, end End
	}{
		{name: "one at the cap", next: most},
		{name: "one over it", next: most + 1, end: large},
		{name: "one over it behind others", before: []int{10}, next: most + 1, end: large},
		{name: "one over the read limit", lost: lossLimit, end: large},
		{name: "two that fit", before: []int{most/2 - messageCost}, next: most/2 - messageCost},
		{name: "two that do not", before: []int{most/2 - messageCost}, next: most/2 - messageCost + 1, now: limit, end: limit},
		{name: "a short one behind one at the cap", before: []int{most}, next: 1, now: limit, end: limit},
		{name: "one at the cap behind another on its way out", before: []int{most}, busy: true, next: most},
		{name: "two that fit behind one on its way out", before: []int{most, most/2 - messageCost}, busy: true, next: most/2 - messageCost},
		{name: "two that do not", before: []int{most, most/2 - messageCost}, busy: true, next: most/2 - messageCost + 1, now: limit, end: limit},
		{name: "a short one behind one at the cap that waits itself", before: []int{10, most}, busy: true, next: 1, now: limit, end: limit},
		{name: "one that the budget has no bytes for", before: []int{10}, next: 10, full: true, now: budget, end: budget},
		{name: "one whose envelope the budget had no bytes for", before: []int{10}, lost: lossBudget, now: budget, end: budget},
	} {
		b, s := newShelf(t, most)
		held := 0
		for i, n := range tt.before {
			s.add(b, n)
			held += takes(n)
			if i == 0 && tt.busy {
				b.front()
			}
		}
		s.full = tt.full
		now, err := b.put(textOf(strings.Repeat("b", tt.next)), tt.lost)
		if now != tt.now || b.end != tt.end || err != nil {
			t.Errorf("%s ends the session with %+v at once, and with %+v behind the others, %v, want %+v and %+v", tt.name, now, b.end, err, tt.now, tt.end)
		}
		taken := len(tt.before)
		if tt.end.Status == 0 {
			taken, held = taken+1, held+takes(tt.next)
		}
		if s.held != held || b.gate.inHand != taken {
			t.Errorf("%s: %d bytes are held for %d messages in hand, want %d for %d", tt.name, s.held, b.gate.inHand, held, taken)
		}
	}
}

// TestInboxReservesWhatMessagesTake checks that what an inbox reserves for a message is
// the memory it takes there, however long it is.
func TestInboxReservesWhatMessagesTake(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	b, s := newShelf(t, 1<<20)
	for _, n := range []int{0, 1, 100, 2305, 9000, 33 * kib, 100_000} {
		text := textOf(strings.Repeat("a", n))
		was := s.held
		took := allocs.Held(func() any {
			if now, err := b.put(text, 0); now.Status != 0 || err != nil {
				t.Errorf("a message of %d bytes = %+v, %v", n, now, err)
			}
			return nil
		})
		// A byte shares its block with others.
		if held := int64(s.held - was); held < took || held > took+16 {
			t.Errorf("a message of %d bytes takes %d, and %d are held", n, took, held)
		}
		runtime.KeepAlive(text)
	}
	b.clear()
	if s.held != 0 {
		t.Errorf("%d bytes are held for no message", s.held)
	}
}

// TestInboxTakesNothingMore checks a session that ends or goes away: no message gets
// in any more, and the first end counts. One whose data is no base64 is an error all
// the same, whatever becomes of it.
func TestInboxTakesNothingMore(t *testing.T) {
	const most = 100
	first := Close{Code: 4001}
	for name, end := range map[string]func(b *inbox){
		"one that ends": func(b *inbox) {
			b.finish(End{Client: first, Status: 4001})
			b.finish(Both(CodeInternal, codeUpstream))
		},
		"one that goes away": func(b *inbox) { b.gate.close() },
		"one that is over":   (*inbox).clear,
	} {
		b, s := newShelf(t, most)
		end(b)
		if now, err := b.put(textOf("late"), 0); now.Status != 0 || err != nil || b.first != nil || s.held != 0 {
			t.Errorf("%s gets a message: %+v, %v, %d bytes", name, now, err, s.held)
		}
		if now, err := b.put(textOf(strings.Repeat("a", most+1)), 0); now.Status != 0 || err != nil {
			t.Errorf("%s ends once more with a message over the cap: %+v, %v", name, now, err)
		}
		if _, err := b.put(bytesOf("AP/"), 0); !errors.Is(err, errBase64) {
			t.Errorf("%s: data that is no base64 = %v", name, err)
		}
		if name == "one that ends" && b.end.Status != 4001 {
			t.Errorf("the session ends with %+v, want the first end", b.end)
		}
	}
	for name, tt := range map[string]struct {
		change func(b *inbox, s *shelf)
		data   string
	}{
		"in an empty queue":        {func(*inbox, *shelf) {}, "AP/!"},
		"over the cap":             {func(*inbox, *shelf) {}, strings.Repeat("A", 2*most) + "!!!!"},
		"behind too much":          {func(b *inbox, s *shelf) { s.add(b, most) }, "AP/!"},
		"with no bytes to hold it": {func(_ *inbox, s *shelf) { s.full = true }, "AP/!"},
	} {
		b, s := newShelf(t, most)
		tt.change(b, s)
		held := s.held
		now, err := b.put(bytesOf(tt.data), 0)
		if !errors.Is(err, errBase64) || now.Status != 0 || b.end.Status != 0 || s.held != held {
			t.Errorf("data that is no base64 %s = %+v, %v, with %d bytes held", name, now, err, s.held)
		}
	}
}

// TestInboxLetsGo checks that nothing refers to a message any more by the time that its
// bytes go back: one that went out, those that never do since the session is over, and
// one that is on its way out at that moment, whose bytes stay until it is there.
func TestInboxLetsGo(t *testing.T) {
	b, s := newShelf(t, 2000)
	// Shorter ones could share a block of memory.
	for _, n := range []int{100, 200, 300, 400} {
		s.add(b, n)
	}
	m, _ := b.next(t.Context())
	if len(m.data) != 100 {
		t.Fatalf("the first message has %d bytes, want 100", len(m.data))
	}
	b.done()
	if m.data != nil || s.held != takes(200)+takes(300)+takes(400) || b.size != 900+3*messageCost {
		t.Errorf("%d bytes are held for three messages, and the first one has %d", s.held, len(m.data))
	}
	m, _ = b.next(t.Context())
	b.clear()
	if len(m.data) != 200 || s.held != takes(200) || b.gate.inHand != 1 {
		t.Errorf("%d bytes are held for %d messages while one with %d is on its way out", s.held, b.gate.inHand, len(m.data))
	}
	b.done()
	if s.held != 0 || b.gate.inHand != 0 || b.first != nil || b.last != nil || b.size != 0 || len(s.data) != 0 {
		t.Errorf("%d bytes are held for %d messages once all are gone", s.held, b.gate.inHand)
	}
}
