// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
)

// writerOver returns the writer of a hop whose peer gets what is written to
// dst.
func writerOver(dst io.Writer, masks bool, window int) *writer {
	c := NewEngine(clocktest.New(epoch())).newConn(pipeSettings())
	c.out.dst, c.out.masks, c.out.window = dst, masks, window
	return &c.out
}

// put writes parts as the pieces of one message.
func put(w *writer, isText bool, parts ...string) error {
	if err := w.begin(context.Background(), isText); err != nil {
		return err
	}
	defer w.finish()
	for i, p := range parts {
		if err := w.piece(append(make([]byte, headerSize), p...), i == len(parts)-1); err != nil {
			return err
		}
	}
	return nil
}

// isOver reports whether ch is closed.
func isOver(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// TestWriterMessages checks the frames of a message on both hops: one or its
// fragments, masked for an Upstream with a key of their own and for a client not
// at all.
func TestWriterMessages(t *testing.T) {
	for _, masks := range []bool{false, true} {
		var out bytes.Buffer
		w := writerOver(&out, masks, 0)
		for _, m := range []struct {
			isText bool
			parts  []string
		}{
			{true, []string{"hello"}},
			{false, []string{"\x00\xff"}},
			{true, []string{""}},
			{true, []string{"he", "", "llo"}},
			{false, []string{"a", ""}},
		} {
			if err := put(w, m.isText, m.parts...); err != nil {
				t.Fatal(err)
			}
		}
		if n := w.bytes.Load(); n != int64(out.Len()) {
			t.Errorf("%d bytes counted, want %d", n, out.Len())
		}
		got := frames(t, out.Bytes())
		wantFrames(t, got,
			sent(fin|text, "hello"), sent(fin|binry, "\x00\xff"), sent(fin|text, ""),
			sent(text, "he"), sent(cont, ""), sent(fin|cont, "llo"),
			sent(binry, "a"), sent(fin|cont, ""))
		var keys [][4]byte
		for _, f := range got {
			if f.Masked != masks {
				t.Errorf("the frame %v is masked: %t, want %t", f, f.Masked, masks)
			}
			if masks && slices.Contains(keys, f.Key) {
				t.Errorf("two frames have the masking key %x", f.Key)
			}
			keys = append(keys, f.Key)
		}
	}
}

// TestWriterOneWritePerFrame checks that a frame leaves in one write, so that no
// packet carries a header alone.
func TestWriterOneWritePerFrame(t *testing.T) {
	var sizes []int
	w := writerOver(writeFunc(func(p []byte) (int, error) { sizes = append(sizes, len(p)); return len(p), nil }), true, 0)
	if err := put(w, false, "abc", strings.Repeat("d", 300)); err != nil {
		t.Fatal(err)
	}
	w.answer([]byte("p"))
	if want := []int{2 + 4 + 3, 4 + 4 + 300, 2 + 4 + 1}; !slices.Equal(sizes, want) {
		t.Errorf("writes of %v bytes, want %v", sizes, want)
	}
}

// writeFunc is an io.Writer as a function.
type writeFunc func(p []byte) (int, error)

// Write implements io.Writer.
func (f writeFunc) Write(p []byte) (int, error) { return f(p) }

// TestWriterCompresses checks which messages go out compressed on a hop that
// agreed on it: those worth it, marked on their first frame only.
func TestWriterCompresses(t *testing.T) {
	long := strings.Repeat("abcdefgh", 200)
	for _, tt := range []struct {
		name  string
		parts []string
		zip   bool
	}{
		{"a short message", []string{strings.Repeat("a", minDeflate-1)}, false},
		{"a message worth it", []string{strings.Repeat("a", minDeflate)}, true},
		{"a message in pieces", []string{long, long, "end"}, true},
		{"a message that begins small", []string{"a", long}, true},
		{"an empty message", []string{""}, false},
		{"a message whose last piece is empty", []string{long, ""}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			w := writerOver(&out, false, 15)
			if err := put(w, true, tt.parts...); err != nil {
				t.Fatal(err)
			}
			got := frames(t, out.Bytes())
			var payload []byte
			for i, f := range got {
				first := byte(cont)
				if i == 0 {
					first = text
					if tt.zip {
						first |= rsv1
					}
				}
				if i == len(got)-1 {
					first |= fin
				}
				if f.First != first {
					t.Errorf("frame %d of %d begins with %#x, want %#x", i, len(got), f.First, first)
				}
				payload = append(payload, f.Payload...)
			}
			want := strings.Join(tt.parts, "")
			if tt.zip {
				if len(payload) >= len(want) {
					t.Errorf("%d bytes went out for %d", len(payload), len(want))
				}
				payload = inflated(t, payload)
			}
			if string(payload) != want || len(got) != len(tt.parts) {
				t.Errorf("%d frames with %q, want %d with %q", len(got), payload, len(tt.parts), want)
			}
		})
	}
}

// TestWriterControlBetweenFrames checks control frames that are asked for while
// a frame goes out: they follow it, inside the message, the answer to the latest
// ping only and then the close frame, behind which nothing goes out.
func TestWriterControlBetweenFrames(t *testing.T) {
	var out bytes.Buffer
	var w *writer
	during := func() {}
	w = writerOver(writeFunc(func(p []byte) (int, error) {
		f := during
		during = func() {}
		f()
		return out.Write(p)
	}), false, 0)
	if err := w.begin(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	piece := func(s string, last bool) error { return w.piece(append(make([]byte, headerSize), s...), last) }
	during = func() { w.answer([]byte("1")); w.answer([]byte("2")) }
	if err := piece("a", false); err != nil {
		t.Fatal(err)
	}
	wantFrames(t, frames(t, out.Bytes()), sent(text, "a"), sent(fin|pong, "2"))
	out.Reset()
	during = func() { w.answer([]byte("3")); w.close(Close{Code: CodeGoingAway}); w.answer([]byte("4")) }
	if err := piece("b", false); err != nil {
		t.Fatal(err)
	}
	if err := piece("c", true); !errors.Is(err, errClosing) {
		t.Errorf("a piece behind the close frame = %v, want errClosing", err)
	}
	w.finish()
	w.answer([]byte("5"))
	if err := put(w, true, "late"); !errors.Is(err, errClosing) {
		t.Errorf("a message behind the close frame = %v, want errClosing", err)
	}
	wantFrames(t, frames(t, out.Bytes()), sent(cont, "b"), sent(fin|pong, "3"), sent(fin|closes, string(wspeer.ClosePayload(1001, ""))))
}

// TestWriterClose checks the close frame: the first one asked for goes out,
// once, and whoever asked learns when it did.
func TestWriterClose(t *testing.T) {
	var out bytes.Buffer
	w := writerOver(&out, true, 0)
	if isOver(w.sent) {
		t.Fatal("a close frame went out before one was asked for")
	}
	if !isOver(w.close(Close{Code: 4000, Reason: "done"})) || !isOver(w.close(Close{Code: CodeNormal})) {
		t.Error("the close frame did not go out")
	}
	wantFrames(t, frames(t, out.Bytes()), sent(fin|closes, string(wspeer.ClosePayload(4000, "done"))))
	out.Reset()
	w = writerOver(&out, true, 0)
	w.close(Close{Code: CodeNoStatus})
	wantFrames(t, frames(t, out.Bytes()), sent(fin|closes, ""))
}

// TestWriterFails checks a connection that takes a part of a frame and then no
// more: every write fails with the reason from then on, nothing follows on the
// connection, and nobody waits for a close frame that cannot go out.
func TestWriterFails(t *testing.T) {
	broken := errors.New("the connection broke")
	writes := 0
	w := writerOver(writeFunc(func([]byte) (int, error) { writes++; return 3, broken }), true, 0)
	err := put(w, true, "hello")
	var p *peerError
	if !errors.As(err, &p) || p.cause != peerRefuses || !errors.Is(p.err, broken) {
		t.Errorf("the write = %v, want a peer that refuses it", err)
	}
	if n := w.bytes.Load(); n != 3 {
		t.Errorf("%d bytes counted, want the 3 that went out", n)
	}
	if again := put(w, true, "again"); again == nil || again.Error() != err.Error() {
		t.Errorf("the next write = %v, want %v", again, err)
	}
	w.answer([]byte("p"))
	if !isOver(w.close(Close{Code: CodeNormal})) {
		t.Error("whoever closes the hop waits for a close frame that cannot go out")
	}
	if writes != 1 {
		t.Errorf("%d writes on a broken connection, want 1", writes)
	}
}

// TestWriterTurns checks that the frames of two messages never mix, that a
// message waits for its turn no longer than its writer wants to, and that control
// frames do not wait for it.
func TestWriterTurns(t *testing.T) {
	var out bytes.Buffer
	w := writerOver(&out, false, 0)
	if err := w.begin(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	why := errors.New("enough")
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(why)
	if err := w.begin(ctx, true); !errors.Is(err, why) {
		t.Errorf("a turn nobody waits for = %v, want the cause of the context", err)
	}
	w.answer([]byte("p"))
	wantFrames(t, frames(t, out.Bytes()), sent(fin|pong, "p"))
	w.finish()
	if err := w.begin(ctx, true); err != nil {
		t.Errorf("a turn that is free = %v", err)
	}
	w.finish()

	out.Reset()
	var writers sync.WaitGroup
	for i := range 8 {
		writers.Go(func() {
			name := string(rune('a' + i)) //nolint:gosec // G115: a few letters.
			for range 50 {
				if err := put(w, true, name, name, name); err != nil {
					t.Error(err)
				}
				w.answer([]byte(name))
			}
		})
	}
	writers.Wait()
	var data []frame
	pongs := 0
	for _, f := range frames(t, out.Bytes()) {
		if f.First == fin|pong {
			pongs++
			continue
		}
		data = append(data, f)
	}
	whole := joined(t, data)
	for _, m := range whole {
		if m.First != fin|text || len(m.Payload) != 3 || m.Payload[0] != m.Payload[1] || m.Payload[1] != m.Payload[2] {
			t.Errorf("the message %v is one of two mixed", m)
		}
	}
	if len(whole) != 8*50 || pongs == 0 || pongs > 8*50 {
		t.Errorf("%d messages and %d pongs, want %d and some", len(whole), pongs, 8*50)
	}
}

// TestWriterBound checks that a write that stays blocked is told of once it did
// for the whole window, and that it still may end well.
func TestWriterBound(t *testing.T) {
	clk := clocktest.New(epoch())
	c := NewEngine(clk).newConn(Settings{WriteTimeout: 10 * time.Second})
	told := 0
	c.out.bound.stalled = func() { told++ }
	blocked := time.Duration(0)
	c.out.dst = writeFunc(func(p []byte) (int, error) { clk.Advance(blocked); return len(p), nil })
	for _, tt := range []struct {
		blocked time.Duration
		told    int
	}{{0, 0}, {10*time.Second - 1, 0}, {time.Second, 0}, {10 * time.Second, 1}, {time.Minute, 1}} {
		blocked = tt.blocked
		if err := put(&c.out, true, "a"); err != nil {
			t.Fatal(err)
		}
		if told != tt.told {
			t.Errorf("after a write blocked for %v the bound told %d times, want %d", tt.blocked, told, tt.told)
		}
	}
}

// TestWriterAllocatesNothing checks that a frame costs no memory, masked or not.
func TestWriterAllocatesNothing(t *testing.T) {
	b := make([]byte, headerSize+100)
	for _, masks := range []bool{false, true} {
		w := writerOver(io.Discard, masks, 0)
		allocs := testing.AllocsPerRun(200, func() {
			if err := w.begin(t.Context(), true); err != nil {
				t.Fatal(err)
			}
			if err := w.piece(b, true); err != nil {
				t.Fatal(err)
			}
			w.finish()
			w.answer(b[:4])
		})
		if allocs != 0 {
			t.Errorf("a message and a pong, masked %t, cost %v allocations", masks, allocs)
		}
	}
}
