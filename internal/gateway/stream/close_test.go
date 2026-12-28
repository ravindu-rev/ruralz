// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
)

// Tests for the end of a stream whose directions run on goroutines of their
// own: whichever of them ends or closes it, nothing passes its subscribers by
// afterwards (docs/architecture/03-data-plane.md "Streaming").

// directions names the two directions of a stream.
func directions() map[string]stream.Direction {
	return map[string]stream.Direction{"to the client": stream.ToClient, "to the Upstream": stream.ToUpstream}
}

// redact replaces every chunk.
func redact(_ context.Context, c *stream.Chunk) error { return c.Replace([]byte("[removed]")) }

// TestRunAfterClose: a direction that still holds a chunk when the stream
// closes forwards nothing of it, whether the stream had subscribers or none,
// and the subscribers do not run any more.
func TestRunAfterClose(t *testing.T) {
	for name, d := range directions() {
		for _, subscribed := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, subscribed %t", name, subscribed), func(t *testing.T) {
				b, calls := body.NewBudget(1<<20, nil), 0
				var run func(context.Context, *stream.Chunk) error
				if subscribed {
					run = func(ctx context.Context, c *stream.Chunk) error {
						calls++
						return redact(ctx, c)
					}
				}
				s := open(t, b, run)
				h := s.Half(d)
				held, err := h.Read(t.Context(), strings.NewReader("secret"), 6)
				if err != nil {
					t.Fatal(err)
				}
				s.Close()
				for range 2 {
					if out, err := h.Run(t.Context(), stream.Piece{Data: held}); out != nil || !errors.Is(err, stream.ErrClosed) || code(err) != "" {
						t.Errorf("Run after Close = %q, %v", out, err)
					}
					s.Close()
				}
				h.Done()
				if calls != 0 || h.Count() != 0 || b.Used() != 0 {
					t.Errorf("%d calls, %d chunks counted, %d bytes held", calls, h.Count(), b.Used())
				}
			})
		}
	}
}

// TestCloseKeepsTheFirstEnd: what ended a stream before it was closed stays
// its end, for both directions.
func TestCloseKeepsTheFirstEnd(t *testing.T) {
	s := open(t, body.NewBudget(1<<20, nil), func(_ context.Context, c *stream.Chunk) error {
		c.End("RZ-AI-010")
		return nil
	})
	if _, err := s.Half(stream.ToClient).Run(t.Context(), stream.Piece{Data: []byte("a")}); code(err) != "RZ-AI-010" {
		t.Fatalf("the Filter's end is %v", err)
	}
	s.Close()
	for name, d := range directions() {
		if out, err := s.Half(d).Run(t.Context(), stream.Piece{Data: []byte("b")}); out != nil || code(err) != "RZ-AI-010" {
			t.Errorf("%s, Run after Close = %q, %v", name, out, err)
		}
	}
}

// TestRunWhileTheOtherDirectionCloses: a stream closed by one direction while
// the other carries chunks forwards each of them as its subscribers left it,
// or not at all.
func TestRunWhileTheOtherDirectionCloses(t *testing.T) {
	for name, d := range directions() {
		t.Run(name, func(t *testing.T) {
			b := body.NewBudget(1<<20, nil)
			for range 300 {
				s, started := open(t, b, redact), make(chan struct{})
				var wg sync.WaitGroup
				wg.Go(func() {
					h, once := s.Half(d), sync.OnceFunc(func() { close(started) })
					for {
						msg, err := h.Read(t.Context(), strings.NewReader("secret"), 6)
						if err != nil {
							if !errors.Is(err, stream.ErrClosed) {
								t.Errorf("Read = %v", err)
							}
							return
						}
						out, err := h.Run(t.Context(), stream.Piece{Data: msg})
						if err != nil {
							if out != nil || !errors.Is(err, stream.ErrClosed) {
								t.Errorf("Run = %q, %v", out, err)
							}
							return
						}
						if string(out) != "[removed]" {
							t.Errorf("forwards %q", out)
						}
						once()
						h.Done()
					}
				})
				<-started
				s.Close()
				wg.Wait()
			}
			if b.Used() != 0 {
				t.Errorf("%d bytes held", b.Used())
			}
		})
	}
}

// TestPlainPieceAfterTheEnd: once a stream ended or closed, bytes that carry
// no message stop too, in both directions.
func TestPlainPieceAfterTheEnd(t *testing.T) {
	guard := errcode.Wrap("RZ-PLG-001", errors.New("failed closed"))
	for _, tt := range []struct {
		name string
		run  func(context.Context, *stream.Chunk) error
		end  error
		code string
	}{
		{"a Filter ended it", func(_ context.Context, c *stream.Chunk) error { c.End(""); return nil }, stream.ErrEnd, ""},
		{"a Filter ended it with a code", func(_ context.Context, c *stream.Chunk) error { c.End("RZ-AI-008"); return nil }, nil, "RZ-AI-008"},
		{"a Filter failed closed", func(context.Context, *stream.Chunk) error { return guard }, guard, "RZ-PLG-001"},
		{"it was closed", nil, stream.ErrClosed, ""},
	} {
		for name, d := range directions() {
			t.Run(tt.name+" "+name, func(t *testing.T) {
				s := open(t, body.NewBudget(1<<20, nil), tt.run)
				defer s.Close()
				h, other := s.Half(d), s.Half(stream.ToUpstream-d)
				if out, err := other.Run(t.Context(), stream.Piece{Data: []byte(": ping\n"), Plain: true}); string(out) != ": ping\n" || err != nil {
					t.Fatalf("a plain piece of an open stream = %q, %v", out, err)
				}
				if tt.run == nil {
					s.Close()
				} else if _, err := h.Run(t.Context(), stream.Piece{Data: []byte("a")}); err == nil {
					t.Fatal("the stream goes on")
				}
				for _, half := range []*stream.Half{h, other} {
					out, err := half.Run(t.Context(), stream.Piece{Data: []byte(": ping\n"), Plain: true})
					if out != nil || err == nil || code(err) != tt.code || (tt.end != nil && !errors.Is(err, tt.end)) {
						t.Errorf("a plain piece after the end = %q, %v", out, err)
					}
				}
			})
		}
	}
}

// TestClosedStreamReservesNothing: whatever way a direction reads, a read on
// a closed stream, one that Close interrupts and one that races with it leave
// the budget as it was before the stream.
func TestClosedStreamReservesNothing(t *testing.T) {
	msg := message(100 * kib)
	for _, r := range readings() {
		t.Run(r.name, func(t *testing.T) {
			b := body.NewBudget(1<<20, nil)
			s := open(t, b, nil)
			s.Close()
			for _, m := range [][]byte{msg[:10], msg} {
				if _, err := r.read(t.Context(), s.Half(stream.ToUpstream), m); !errors.Is(err, stream.ErrClosed) {
					t.Errorf("a read of %d bytes after Close = %v", len(m), err)
				}
			}
			wantUsed(t, b, "after the reads,", 0)

			// The race: the read takes its bytes before Close, during it or
			// not at all.
			for range 300 {
				s := open(t, b, nil)
				var wg sync.WaitGroup
				for _, d := range directions() {
					wg.Go(func() {
						h := s.Half(d)
						for {
							if _, err := r.read(t.Context(), h, msg); err != nil {
								if !errors.Is(err, stream.ErrClosed) {
									t.Errorf("a read that races with Close = %v", err)
								}
								return
							}
							if r.name == "a stream cut into pieces" {
								// Its Half reads one stream only.
								return
							}
							h.Done()
						}
					})
				}
				s.Close()
				wg.Wait()
				if b.Used() != 0 || b.Waiting() != 0 {
					t.Fatalf("%d bytes held and %d streams waiting after Close", b.Used(), b.Waiting())
				}
			}

			synctest.Test(t, func(t *testing.T) {
				b := body.NewBudget(128*kib, nil)
				if err := b.ReserveStream(64*kib, 0); err != nil {
					t.Fatal(err)
				}
				s := open(t, b, nil)
				o := start(t.Context(), r, s.Half(stream.ToClient), msg)
				if o.done || b.Waiting() != 1 {
					t.Fatalf("done %t with %d waiting, %v", o.done, b.Waiting(), o.err)
				}
				s.Close()
				synctest.Wait()
				if !o.done || !errors.Is(o.err, stream.ErrClosed) || b.Waiting() != 0 {
					t.Errorf("done %t with %d waiting, %v", o.done, b.Waiting(), o.err)
				}
				wantUsed(t, b, "after Close,", 64*kib)
			})
		})
	}
}
