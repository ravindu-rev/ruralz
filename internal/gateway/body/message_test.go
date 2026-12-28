// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package body

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

// messageOf returns the message that the body rc hands over; nil for
// http.NoBody, the message without a byte.
func messageOf(t *testing.T, rc io.ReadCloser) []byte {
	t.Helper()
	if rc == http.NoBody {
		return nil
	}
	m, ok := rc.(interface{ Message() []byte })
	if !ok {
		t.Fatalf("a %T hands over no message", rc)
	}
	return m.Message()
}

// openMessage returns the message of a reader of q, and what reading it gives.
func openMessage(t *testing.T, q *Request) (msg, read []byte) {
	t.Helper()
	rc, err := q.Open()
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	msg = messageOf(t, rc)
	if read, err = io.ReadAll(rc); err != nil {
		t.Fatalf("read the message: %v", err)
	}
	return msg, read
}

func TestPrepareMessage(t *testing.T) {
	const limit = 100 << 10
	tests := []struct {
		name     string
		msg      []byte
		declared int64
		budget   int64
		err      error
	}{
		{name: "declared", msg: pattern(1000), declared: 1000, budget: 4 << 20},
		{name: "undeclared", msg: pattern(1000), declared: -1, budget: 4 << 20},
		{name: "empty", declared: 0, budget: 4 << 20},
		{name: "empty and undeclared", declared: -1, budget: 4 << 20},
		{name: "at the limit", msg: pattern(limit), declared: -1, budget: 4 << 20},
		{name: "over the limit", msg: pattern(limit + 1), declared: -1, budget: 4 << 20, err: ErrTooLarge},
		{name: "declared over the limit", msg: pattern(10), declared: limit + 1, budget: 4 << 20, err: ErrTooLarge},
		{name: "no budget", msg: pattern(1000), declared: 1000, budget: Increment, err: ErrBudget},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bud := NewBudget(tt.budget, nil)
			var q Request
			if tt.err != nil && errors.Is(tt.err, ErrBudget) {
				// Another request holds what there is.
				var other Account
				other.Bind(bud, Gate, 0)
				if err := other.Reserve(1); err != nil {
					t.Fatal(err)
				}
				defer other.ReleaseAll()
			}
			err := q.PrepareMessage(t.Context(), bytes.NewReader(tt.msg), tt.declared, limit, bud, 0)
			if !errors.Is(err, tt.err) {
				t.Fatalf("PrepareMessage = %v, want %v", err, tt.err)
			}
			if tt.err != nil {
				if b, ok := q.Gated(); ok {
					t.Errorf("a refused message left a body of %d bytes", len(b))
				}
				return
			}
			if b, ok := q.Gated(); !ok || !bytes.Equal(b, tt.msg) {
				t.Errorf("Gated = %d bytes, %v, want the message of %d bytes", len(b), ok, len(tt.msg))
			}
			if !q.Replayable() || q.Buffered() == nil || q.ContentLength() != int64(len(tt.msg)) {
				t.Errorf("Replayable, Buffered, ContentLength = %v, %v, %d, want a gated body of %d bytes",
					q.Replayable(), q.Buffered() != nil, q.ContentLength(), len(tt.msg))
			}
			for range 2 {
				msg, read := openMessage(t, &q)
				if !bytes.Equal(msg, tt.msg) || !bytes.Equal(read, tt.msg) {
					t.Errorf("a reader hands over %d bytes and reads %d, want the message of %d", len(msg), len(read), len(tt.msg))
				}
			}
			q.Reset()
			if n := bud.Used(); n != 0 {
				t.Errorf("%d bytes are still reserved after Reset", n)
			}
		})
	}
}

// TestMessageMemoryStays gates other bodies in the place of a message that a
// transport still holds.
func TestMessageMemoryStays(t *testing.T) {
	bud := NewBudget(4<<20, nil)
	want := pattern(1000)
	var q Request
	if err := q.PrepareMessage(t.Context(), bytes.NewReader(want), -1, 1<<20, bud, 0); err != nil {
		t.Fatal(err)
	}
	msg, _ := openMessage(t, &q)
	q.Reset()
	for i := range 8 {
		other := strings.NewReader(strings.Repeat(string(rune('A'+i)), 1000))
		if err := q.Prepare(t.Context(), other, 1000, true, 1<<20, bud, 0); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(msg, want) {
			t.Fatalf("the memory of the message holds another body after %d requests", i+1)
		}
		q.Reset()
	}
}

func TestReplaceMessage(t *testing.T) {
	bud := NewBudget(4<<20, nil)
	var q Request
	if err := q.PrepareMessage(t.Context(), strings.NewReader("before"), -1, 1<<20, bud, 0); err != nil {
		t.Fatal(err)
	}
	old, _ := openMessage(t, &q)
	if err := q.Replace([]byte("after")); err != nil {
		t.Fatal(err)
	}
	if msg, read := openMessage(t, &q); string(msg) != "after" || string(read) != "after" {
		t.Errorf("after Replace a reader hands over %q and reads %q, want \"after\"", msg, read)
	}
	if string(old) != "before" {
		t.Errorf("the message of an earlier reader became %q", old)
	}
	q.Reset()
	if err := q.Prepare(t.Context(), strings.NewReader("plain"), 5, true, 1<<20, bud, 0); err != nil {
		t.Fatal(err)
	}
	rc, err := q.Open()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rc.(interface{ Message() []byte }); ok {
		t.Error("a body that is no message is handed over as one after a message was")
	}
}

func TestNewMessage(t *testing.T) {
	for _, want := range []string{"", "a message"} {
		t.Run(want, func(t *testing.T) {
			rc := NewMessage([]byte(want))
			if got := messageOf(t, rc); string(got) != want {
				t.Errorf("Message = %q, want %q", got, want)
			}
			if got, err := io.ReadAll(rc); err != nil || string(got) != want {
				t.Errorf("read %q, %v, want %q", got, err, want)
			}
			if err := rc.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		})
	}
}

func TestFramed(t *testing.T) {
	tests := []struct{ msg, want string }{
		{"", "\x00\x00\x00\x00\x00"},
		{"abc", "\x00\x00\x00\x00\x03abc"},
		{strings.Repeat("x", 300), "\x00\x00\x00\x01\x2c" + strings.Repeat("x", 300)},
	}
	for _, tt := range tests {
		got, err := io.ReadAll(Framed([]byte(tt.msg)))
		if err != nil || string(got) != tt.want {
			t.Errorf("Framed(%d bytes) = %q, %v, want %q", len(tt.msg), got, err, tt.want)
		}
	}
}
