// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
)

// Tests for docs/architecture/03-data-plane.md "Streaming": what a stream
// reserves, how a larger chunk grows it, the cap, and what subscribers do to
// a chunk.

const kib = 1 << 10

// chain is the subscribers of a stream as one function.
type chain struct {
	run    func(ctx context.Context, c *stream.Chunk) error
	closed int
}

func (c *chain) Run(ctx context.Context, ch *stream.Chunk) error { return c.run(ctx, ch) }
func (c *chain) Close()                                          { c.closed++ }

// open returns a stream over b with a cap of 1 MiB.
func open(t *testing.T, b *body.Budget, run func(context.Context, *stream.Chunk) error) *stream.Stream {
	t.Helper()
	cfg := stream.Config{Budget: b, MaxChunk: 1 << 20}
	if run != nil {
		cfg.Chain = &chain{run: run}
	}
	s, err := stream.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// code returns the RZ code of err.
func code(err error) string {
	c, _ := errcode.CodeOf(err)
	return c
}

// message returns n bytes.
func message(n int) []byte { return bytes.Repeat([]byte("0123456789abcdef"), n/16+1)[:n] }

// wantUsed fails when the streams of b do not hold want bytes.
func wantUsed(t *testing.T, b *body.Budget, when string, want int64) {
	t.Helper()
	if got := b.StreamUsed(); got != want {
		t.Fatalf("%s the streams hold %d KiB, want %d", when, got/kib, want/kib)
	}
}

// TestOpenReserves: a stream reserves 32 KiB from open to close, and one the
// budget cannot cover is refused with RZ-RT-004, its subscribers' run closed.
func TestOpenReserves(t *testing.T) {
	b := body.NewBudget(128*kib, nil)
	c := &chain{}
	s, err := stream.Open(stream.Config{Budget: b, MaxChunk: kib, Chain: c})
	if err != nil {
		t.Fatal(err)
	}
	wantUsed(t, b, "open,", 32*kib)
	s.Close()
	s.Close()
	wantUsed(t, b, "closed,", 0)
	if c.closed != 1 {
		t.Errorf("the run was closed %d times", c.closed)
	}
	if err := b.ReserveStream(128*kib, 0); err != nil {
		t.Fatal(err)
	}
	for name, budget := range map[string]stream.Budget{"a spent budget": b, "no budget": nil} {
		c = &chain{}
		if _, err := stream.Open(stream.Config{Budget: budget, MaxChunk: kib, Chain: c}); code(err) != "RZ-RT-004" || !errors.Is(err, filter.ErrBudget) {
			t.Errorf("Open with %s = %v", name, err)
		}
		if c.closed != 1 {
			t.Errorf("with %s the run of the refused stream was closed %d times", name, c.closed)
		}
	}
}

// reading is one way to read a message of a size.
type reading struct {
	name string
	read func(ctx context.Context, h *stream.Half, msg []byte) ([]byte, error)
}

// readings returns every way a direction reads a message, all of which
// reserve, wait and cap alike.
func readings() []reading {
	return []reading{
		{"a declared length", func(ctx context.Context, h *stream.Half, msg []byte) ([]byte, error) {
			return h.Read(ctx, bytes.NewReader(msg), int64(len(msg)))
		}},
		{"no declared length", func(ctx context.Context, h *stream.Half, msg []byte) ([]byte, error) {
			return h.Read(ctx, bytes.NewReader(msg), -1)
		}},
		{"a stream cut into pieces", func(ctx context.Context, h *stream.Half, msg []byte) ([]byte, error) {
			p, err := h.Scan(ctx, io.MultiReader(bytes.NewReader(msg), new(quiet)), whole(len(msg)))
			return p.Data, err
		}},
		{"a library's memory", func(ctx context.Context, h *stream.Half, msg []byte) ([]byte, error) {
			return msg, h.Hold(ctx, len(msg))
		}},
		{"a declared length and nothing beside it", func(ctx context.Context, h *stream.Half, msg []byte) ([]byte, error) {
			return h.ReadLent(ctx, bytes.NewReader(msg), int64(len(msg)), 0)
		}},
	}
}

// quiet is a connection on which nothing more arrives: a read is a test
// failure.
type quiet struct{}

func (*quiet) Read([]byte) (int, error) { return 0, errors.New("read past the message") }

// whole is a Splitter of one piece of a length nobody declared.
type whole int

func (n whole) Split(data []byte, _ bool) (stream.Cut, error) {
	if len(data) < int(n) {
		return stream.Cut{}, nil
	}
	return stream.Cut{N: int(n)}, nil
}

// TestChunkGrowsTheReservation: a chunk that fits in the 32 KiB takes nothing
// more, a larger one takes the increments it needs, from the stream share and
// from general budget, until it was forwarded.
func TestChunkGrowsTheReservation(t *testing.T) {
	for _, r := range readings() {
		for _, tt := range []struct{ size, held int64 }{
			{0, 32 * kib},
			{1, 32 * kib},
			{32 * kib, 32 * kib},
			{32*kib + 1, 64 * kib},
			{300 * kib, 320 * kib},
			{1024 * kib, 1024 * kib},
		} {
			if tt.size == 0 && r.name == "a stream cut into pieces" {
				continue
			}
			t.Run(fmt.Sprintf("%s of %d", r.name, tt.size), func(t *testing.T) {
				// The budget has no more than the message needs, so nothing
				// is taken that it does not.
				b := body.NewBudget(tt.held, nil)
				s := open(t, b, nil)
				defer s.Close()
				h, msg := s.Half(stream.ToClient), message(int(tt.size))
				got, err := r.read(t.Context(), h, msg)
				if err != nil || got == nil || !bytes.Equal(got, msg) {
					t.Fatalf("read %d bytes, %v", len(got), err)
				}
				wantUsed(t, b, "with the chunk read,", tt.held)
				if out, err := h.Run(t.Context(), stream.Piece{Data: got}); err != nil || !bytes.Equal(out, msg) {
					t.Fatalf("forwards %d bytes, %v", len(out), err)
				}
				h.Done()
				wantUsed(t, b, "with the chunk forwarded,", 32*kib)
			})
		}
	}
}

// TestReadLent: a message whose protocol copies it takes the bytes of the copy
// beside its own until it was forwarded, whether it declares its length or not,
// and the cap counts only the message.
func TestReadLent(t *testing.T) {
	for _, tt := range []struct {
		name             string
		size, lent, held int64
	}{
		{"both in the reservation", 10 * kib, 10 * kib, 32 * kib},
		{"the copy past it", 20 * kib, 20 * kib, 64 * kib},
		{"both past it", 100 * kib, 100 * kib, 224 * kib},
		{"a message of the cap", 1024 * kib, 1024 * kib, 2048 * kib},
		{"an empty message", 0, 40 * kib, 64 * kib},
	} {
		for _, declared := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, declared %t", tt.name, declared), func(t *testing.T) {
				b := body.NewBudget(tt.held, nil)
				s := open(t, b, nil)
				defer s.Close()
				h, msg, size := s.Half(stream.ToClient), message(int(tt.size)), tt.size
				if !declared {
					size = -1
				}
				got, err := h.ReadLent(t.Context(), bytes.NewReader(msg), size, tt.lent)
				if err != nil || !bytes.Equal(got, msg) {
					t.Fatalf("read %d bytes, %v", len(got), err)
				}
				wantUsed(t, b, "with the chunk read,", tt.held)
				if out, err := h.Run(t.Context(), stream.Piece{Data: got}); err != nil || !bytes.Equal(out, msg) {
					t.Fatalf("forwards %d bytes, %v", len(out), err)
				}
				h.Done()
				wantUsed(t, b, "with the chunk forwarded,", 32*kib)
				// The next message takes nothing for the copy of the last one.
				if _, err := h.Read(t.Context(), strings.NewReader("x"), 1); err != nil {
					t.Fatal(err)
				}
				wantUsed(t, b, "with the next chunk,", 32*kib)
			})
		}
	}
}

// TestReadLentWaitsForBoth: a message and its copy are reserved together, so a
// stream that waits for them keeps nothing that another one waits for.
func TestReadLentWaitsForBoth(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := body.NewBudget(256*kib, nil)
		if err := b.ReserveStream(160*kib, 0); err != nil {
			t.Fatal(err)
		}
		s := open(t, b, nil)
		defer s.Close()
		o := start(t.Context(), reading{read: func(ctx context.Context, h *stream.Half, msg []byte) ([]byte, error) {
			return h.ReadLent(ctx, bytes.NewReader(msg), int64(len(msg)), int64(len(msg)))
		}}, s.Half(stream.ToClient), message(64*kib))
		// The message alone would fit in the 64 KiB that are free.
		if o.done || b.Waiting() != 1 {
			t.Fatalf("done %t with %d waiting, %v", o.done, b.Waiting(), o.err)
		}
		wantUsed(t, b, "while it waits,", (160+32)*kib)
		b.ReleaseStream(32*kib, 0)
		synctest.Wait()
		if !o.done || o.err != nil || len(o.msg) != 64*kib {
			t.Fatalf("done %t with %d bytes, %v", o.done, len(o.msg), o.err)
		}
		wantUsed(t, b, "with the chunk read,", (128+128)*kib)
	})
}

// TestLend: another form of the message in hand is charged beside it until
// Done, a later one in the place of an earlier one, whatever the cap of the
// message is; it waits for its bytes, and a closed stream lends nothing.
func TestLend(t *testing.T) {
	t.Run("beside the message", func(t *testing.T) {
		b := body.NewBudget(8<<20, nil)
		s := open(t, b, nil)
		defer s.Close()
		h := s.Half(stream.ToUpstream)
		if _, err := h.Read(t.Context(), bytes.NewReader(message(1<<20)), 1<<20); err != nil {
			t.Fatal(err)
		}
		if err := h.Lend(t.Context(), 1<<20+1); err != nil {
			t.Fatalf("a form over the cap of the message: %v", err)
		}
		wantUsed(t, b, "with a form of the message,", 2048*kib+32*kib)
		if err := h.Lend(t.Context(), 2<<20); err != nil {
			t.Fatal(err)
		}
		wantUsed(t, b, "with a larger one in its place,", 3072*kib)
		h.Done()
		wantUsed(t, b, "with the chunk forwarded,", 32*kib)
	})
	t.Run("waits", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			b := body.NewBudget(128*kib, nil)
			if err := b.ReserveStream(64*kib, 0); err != nil {
				t.Fatal(err)
			}
			s := open(t, b, nil)
			defer s.Close()
			lend := reading{read: func(ctx context.Context, h *stream.Half, msg []byte) ([]byte, error) {
				return msg, h.Lend(ctx, int64(len(msg)))
			}}
			ctx, cancel := context.WithCancelCause(t.Context())
			o := start(ctx, lend, s.Half(stream.ToClient), message(100*kib))
			if o.done || b.Waiting() != 1 {
				t.Fatalf("done %t with %d waiting, %v", o.done, b.Waiting(), o.err)
			}
			cancel(context.DeadlineExceeded)
			synctest.Wait()
			if !o.done || !errors.Is(o.err, context.DeadlineExceeded) {
				t.Fatalf("done %t with %v", o.done, o.err)
			}
			o = start(t.Context(), lend, s.Half(stream.ToClient), message(100*kib))
			b.ReleaseStream(64*kib, 0)
			synctest.Wait()
			if !o.done || o.err != nil {
				t.Fatalf("done %t with %v", o.done, o.err)
			}
		})
	})
	t.Run("closed", func(t *testing.T) {
		b := body.NewBudget(128*kib, nil)
		s := open(t, b, nil)
		s.Close()
		if err := s.Half(stream.ToClient).Lend(t.Context(), 1); !errors.Is(err, stream.ErrClosed) {
			t.Errorf("Lend = %v", err)
		}
		wantUsed(t, b, "closed,", 0)
	})
}

// outcome is a read that runs on a goroutine of its own.
type outcome struct {
	done bool
	msg  []byte
	err  error
}

// start runs a read of msg and returns its outcome so far.
func start(ctx context.Context, r reading, h *stream.Half, msg []byte) *outcome {
	o := new(outcome)
	go func() {
		o.msg, o.err = r.read(ctx, h, msg)
		o.done = true
	}()
	synctest.Wait()
	return o
}

// TestChunkWaitsForBytes: when neither the stream share nor free general
// budget covers a chunk, its stream stops reading until bytes free up and
// then goes on.
func TestChunkWaitsForBytes(t *testing.T) {
	for _, r := range readings() {
		t.Run(r.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := body.NewBudget(256*kib, nil)
				if err := b.ReserveStream(160*kib, 0); err != nil {
					t.Fatal(err)
				}
				s := open(t, b, nil)
				defer s.Close()
				msg := message(100 * kib)
				o := start(t.Context(), r, s.Half(stream.ToClient), msg)
				if o.done || b.Waiting() != 1 {
					t.Fatalf("done %t with %d waiting, %v", o.done, b.Waiting(), o.err)
				}
				b.ReleaseStream(64*kib, 0)
				synctest.Wait()
				if !o.done || o.err != nil || !bytes.Equal(o.msg, msg) {
					t.Fatalf("done %t with %d bytes, %v", o.done, len(o.msg), o.err)
				}
				wantUsed(t, b, "with the chunk read,", (96+128)*kib)
			})
		})
	}
}

// TestChunkWaitsUntilItsDeadline: a wait ends with the request's context,
// whose cause the read returns, and keeps nothing of what it waited for.
func TestChunkWaitsUntilItsDeadline(t *testing.T) {
	for _, r := range readings() {
		t.Run(r.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := body.NewBudget(128*kib, nil)
				if err := b.ReserveStream(64*kib, 0); err != nil {
					t.Fatal(err)
				}
				s := open(t, b, nil)
				defer s.Close()
				ctx, cancel := context.WithCancelCause(t.Context())
				o := start(ctx, r, s.Half(stream.ToClient), message(100*kib))
				if o.done || b.Waiting() != 1 {
					t.Fatalf("done %t with %d waiting, %v", o.done, b.Waiting(), o.err)
				}
				held := b.StreamUsed()
				cancel(context.DeadlineExceeded)
				synctest.Wait()
				if !o.done || !errors.Is(o.err, context.DeadlineExceeded) || code(o.err) != "" {
					t.Fatalf("done %t with %v", o.done, o.err)
				}
				wantUsed(t, b, "after the wait,", held)
			})
		})
	}
}

// TestChunkOverTheCap: a chunk of limits.maxChunkBytes passes, and one byte
// more ends the stream with RZ-RT-013, for both directions.
func TestChunkOverTheCap(t *testing.T) {
	for _, r := range readings() {
		t.Run(r.name, func(t *testing.T) {
			b := body.NewBudget(8<<20, nil)
			s := open(t, b, nil)
			defer s.Close()
			h := s.Half(stream.ToClient)
			if _, err := r.read(t.Context(), h, message(1<<20)); err != nil {
				t.Fatal(err)
			}
			h.Done()
			_, err := r.read(t.Context(), s.Half(stream.ToUpstream), message(1<<20+1))
			if code(err) != "RZ-RT-013" || !errors.Is(err, filter.ErrTooLarge) {
				t.Errorf("a chunk over the cap = %v", err)
			}
		})
	}
	t.Run("before it is read", func(t *testing.T) {
		s := open(t, body.NewBudget(8<<20, nil), nil)
		defer s.Close()
		if _, err := s.Half(stream.ToClient).Read(t.Context(), new(quiet), 1<<20+1); code(err) != "RZ-RT-013" {
			t.Errorf("a declared length over the cap = %v", err)
		}
		if _, err := s.Half(stream.ToUpstream).Scan(t.Context(), strings.NewReader("x"), declares(1<<20+1)); code(err) != "RZ-RT-013" {
			t.Errorf("a piece that declares a length over the cap = %v", err)
		}
	})
	t.Run("in a run", func(t *testing.T) {
		s := open(t, body.NewBudget(8<<20, nil), nil)
		defer s.Close()
		out, err := s.Half(stream.ToClient).Run(t.Context(), stream.Piece{Data: message(1<<20 + 1)})
		if out != nil || code(err) != "RZ-RT-013" {
			t.Errorf("Run = %d bytes, %v", len(out), err)
		}
		if _, err := s.Half(stream.ToUpstream).Run(t.Context(), stream.Piece{Data: []byte("x")}); code(err) != "RZ-RT-013" {
			t.Errorf("the other direction goes on with %v", err)
		}
	})
}

// declares is a Splitter of pieces whose first byte declares the length.
type declares int

func (n declares) Split([]byte, bool) (stream.Cut, error) { return stream.Cut{Least: int(n)}, nil }

// TestDirectionsShareTheReservation: the chunks of both directions together
// take the 32 KiB, and a direction that waits for bytes gets those the other
// lets go of, however little the budget has.
func TestDirectionsShareTheReservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := body.NewBudget(64*kib, nil)
		s := open(t, b, nil)
		defer s.Close()
		up, down := s.Half(stream.ToUpstream), s.Half(stream.ToClient)
		if _, err := up.Read(t.Context(), bytes.NewReader(message(20*kib)), 20*kib); err != nil {
			t.Fatal(err)
		}
		wantUsed(t, b, "with one chunk,", 32*kib)
		if err := b.ReserveStream(32*kib, 0); err != nil {
			t.Fatal(err)
		}
		o := start(t.Context(), readings()[0], down, message(20*kib))
		if o.done || b.Waiting() != 1 {
			t.Fatalf("two chunks of 20 KiB fit in 32 KiB: %t, %v", o.done, o.err)
		}
		up.Done()
		synctest.Wait()
		if !o.done || o.err != nil {
			t.Fatalf("done %t, %v", o.done, o.err)
		}
		wantUsed(t, b, "with the other chunk,", 64*kib)
		// The next chunk waits in turn, for the budget too.
		o = start(t.Context(), readings()[0], up, message(20*kib))
		if o.done {
			t.Fatalf("two chunks of 20 KiB fit in 32 KiB, %v", o.err)
		}
		b.ReleaseStream(32*kib, 0)
		synctest.Wait()
		if !o.done || o.err != nil {
			t.Fatalf("done %t, %v", o.done, o.err)
		}
		down.Done()
		up.Done()
		wantUsed(t, b, "with every chunk forwarded,", 32*kib)
	})
}

// TestScanPieces: pieces come one by one whatever the reads bring, and bytes
// between chunks pass no subscriber.
func TestScanPieces(t *testing.T) {
	seen := 0
	s := open(t, body.NewBudget(1<<20, nil), func(_ context.Context, c *stream.Chunk) error {
		seen++
		return c.Replace(append([]byte("<"), c.Data()...))
	})
	defer s.Close()
	h := s.Half(stream.ToClient)
	var got strings.Builder
	in := strings.NewReader("ab.#.cde.#.f")
	for {
		p, err := h.Scan(t.Context(), in, dots{})
		if err != nil {
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Errorf("a stream cut inside a chunk ends with %v", err)
			}
			break
		}
		out, err := h.Run(t.Context(), p)
		if err != nil {
			t.Fatal(err)
		}
		got.Write(out)
		h.Done()
	}
	if got.String() != "<ab.#.<cde.#." || seen != 2 || h.Count() != 2 {
		t.Errorf("forwarded %q, %d chunks seen, %d counted", got.String(), seen, h.Count())
	}
	if _, err := h.Scan(t.Context(), in, dots{}); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("a further Scan = %v", err)
	}
}

// dots is a protocol whose pieces end with a dot; #. is none of its messages.
type dots struct{}

func (dots) Split(data []byte, _ bool) (stream.Cut, error) {
	n := bytes.IndexByte(data, '.') + 1
	return stream.Cut{N: n, Plain: data[0] == '#'}, nil
}

// TestReadFails: a message that ends early is an error, and an empty one is
// a message.
func TestReadFails(t *testing.T) {
	s := open(t, body.NewBudget(1<<20, nil), nil)
	defer s.Close()
	h := s.Half(stream.ToUpstream)
	if _, err := h.Read(t.Context(), strings.NewReader("abc"), 4); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("3 of 4 bytes = %v", err)
	}
	if _, err := h.Read(t.Context(), strings.NewReader(""), 4); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("0 of 4 bytes = %v", err)
	}
	reset := errors.New("reset")
	if _, err := h.Read(t.Context(), io.MultiReader(strings.NewReader("abc"), failing{reset}), -1); !errors.Is(err, reset) {
		t.Errorf("a failed read = %v", err)
	}
	for _, size := range []int64{0, -1} {
		got, err := h.Read(t.Context(), strings.NewReader(""), size)
		if got == nil || len(got) != 0 || err != nil {
			t.Errorf("an empty message = %v, %v", got, err)
		}
	}
}

// failing is a reader that fails.
type failing struct{ err error }

func (f failing) Read([]byte) (int, error) { return 0, f.err }

// TestRunForwards: what subscribers leave of a chunk is forwarded: its own
// bytes, a replacement, nothing, and, when one of them ends the stream, the
// chunk and why nothing follows it.
func TestRunForwards(t *testing.T) {
	broken := errcode.Wrap("RZ-PLG-001", errors.New("trap"))
	tests := []struct {
		name string
		run  func(c *stream.Chunk) error
		want string
		end  func(error) bool
	}{
		{"nothing done", func(*stream.Chunk) error { return nil }, "abc", nil},
		{"a replacement", func(c *stream.Chunk) error { return c.Replace([]byte("x")) }, "x", nil},
		{"a second replacement", func(c *stream.Chunk) error {
			return errors.Join(c.Replace([]byte("x")), c.Replace(append(c.Data(), 'y')))
		}, "xy", nil},
		{"a replacement from the replaced bytes", func(c *stream.Chunk) error {
			_ = c.Replace([]byte("vwxyz"))
			c.Mark()
			return errors.Join(c.Replace(c.Data()[1:]), c.Replace(c.Data()[1:]))
		}, "xyz", nil},
		{"taken out", func(c *stream.Chunk) error { return c.Replace(nil) }, "", nil},
		{"undone", func(c *stream.Chunk) error {
			_ = c.Replace([]byte("x"))
			c.Mark()
			_ = c.Replace([]byte("a longer replacement"))
			c.End("RZ-AI-010")
			c.Restore()
			return nil
		}, "x", nil},
		{"ended", func(c *stream.Chunk) error { c.End(""); return nil }, "abc", func(err error) bool {
			return errors.Is(err, stream.ErrEnd) && code(err) == ""
		}},
		{"ended with a code", func(c *stream.Chunk) error {
			c.End("")
			c.End("RZ-AI-008")
			c.End("RZ-AI-010")
			c.End("")
			return c.Replace([]byte("last"))
		}, "last", func(err error) bool { return code(err) == "RZ-AI-008" && !errors.Is(err, stream.ErrEnd) }},
		{"failed", func(c *stream.Chunk) error { return errors.Join(c.Replace([]byte("x")), broken) }, "none", func(err error) bool {
			return code(err) == "RZ-PLG-001"
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := open(t, body.NewBudget(1<<20, nil), func(_ context.Context, c *stream.Chunk) error { return tt.run(c) })
			defer s.Close()
			h := s.Half(stream.ToClient)
			out, err := h.Run(t.Context(), stream.Piece{Data: []byte("abc")})
			if tt.want == "none" {
				if out != nil {
					t.Errorf("forwards %q", out)
				}
			} else if out == nil || string(out) != tt.want {
				t.Errorf("forwards %q, want %q", out, tt.want)
			}
			if tt.end == nil {
				if err != nil {
					t.Errorf("the stream ends with %v", err)
				}
				return
			}
			if !tt.end(err) {
				t.Fatalf("the stream ends with %v", err)
			}
			for _, d := range []stream.Direction{stream.ToClient, stream.ToUpstream} {
				if out, again := s.Half(d).Run(t.Context(), stream.Piece{Data: []byte("d")}); out != nil || !errors.Is(again, err) {
					t.Errorf("a chunk after the end = %q, %v", out, again)
				}
			}
		})
	}
}

// codec decodes a chunk to its length and ends chunks with a dot.
type codec struct{ decoded int }

func (c *codec) Value(_ stream.Direction, b []byte) any { c.decoded++; return len(b) }
func (c *codec) Tail(_ stream.Direction, b []byte) string {
	if bytes.HasSuffix(b, []byte(".")) {
		return ""
	}
	return "."
}

// TestChunkValue: a chunk is decoded when a Filter asks, once until one
// replaces it, and what the protocol decoded already is not decoded again; a
// replacement is completed for the protocol's reader.
func TestChunkValue(t *testing.T) {
	cd := &codec{}
	var values []any
	see := func(_ context.Context, c *stream.Chunk) error {
		values = append(values, c.Value(), c.Value())
		if err := c.Replace([]byte("xy")); err != nil {
			return err
		}
		values = append(values, c.Value(), string(c.Data()))
		return nil
	}
	s, err := stream.Open(stream.Config{Budget: body.NewBudget(1<<20, nil), MaxChunk: kib, Codec: cd, Chain: &chain{run: see}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, p := range []stream.Piece{{Data: []byte("a.")}, {Data: []byte("a."), Value: "known"}} {
		if out, err := s.Half(stream.ToClient).Run(t.Context(), p); string(out) != "xy." || err != nil {
			t.Fatalf("Run = %q, %v", out, err)
		}
	}
	if got := fmt.Sprint(values); got != "[2 2 3 xy. known known 3 xy.]" || cd.decoded != 3 {
		t.Errorf("values %s, decoded %d times", got, cd.decoded)
	}
}

// TestReplaceCompletes: what takes the place of a chunk is completed for the
// protocol's reader when the chunk was whole itself, an empty message too. In
// the place of a chunk the stream was over inside of, which the reader drops,
// nothing is made whole, however often and by however many Filters.
func TestReplaceCompletes(t *testing.T) {
	twice := func(c *stream.Chunk) error {
		_ = c.Replace([]byte("first"))
		c.Mark()
		_ = c.Replace([]byte("undone"))
		c.Restore()
		return c.Replace([]byte("xy"))
	}
	once := func(c *stream.Chunk) error { return c.Replace([]byte("xy")) }
	for _, tt := range []struct {
		name, chunk string
		run         func(c *stream.Chunk) error
		want        string
	}{
		{"a whole chunk", "a.", once, "xy."},
		{"a whole chunk, more than once", "a.", twice, "xy."},
		{"an empty message", "", once, "xy."},
		{"a cut chunk", "a", once, "xy"},
		{"a cut chunk, more than once", "a", twice, "xy"},
		{"a cut chunk by a whole one", "a", func(c *stream.Chunk) error { return c.Replace([]byte("xy.")) }, "xy."},
		{"a cut chunk taken out", "a", func(c *stream.Chunk) error { return c.Replace(nil) }, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, err := stream.Open(stream.Config{
				Budget: body.NewBudget(1<<20, nil), MaxChunk: kib, Codec: &codec{},
				Chain: &chain{run: func(_ context.Context, c *stream.Chunk) error { return tt.run(c) }},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			for _, d := range []stream.Direction{stream.ToClient, stream.ToUpstream} {
				if out, err := s.Half(d).Run(t.Context(), stream.Piece{Data: []byte(tt.chunk)}); string(out) != tt.want || err != nil {
					t.Errorf("Run = %q, %v, want %q", out, err, tt.want)
				}
			}
		})
	}
}

// TestReplaceLimits: a replacement over the cap or the budget is refused and
// leaves the chunk as it was; one that fits is reserved until the chunk was
// forwarded.
func TestReplaceLimits(t *testing.T) {
	b := body.NewBudget(96*kib, nil)
	var errs []error
	s, err := stream.Open(stream.Config{Budget: b, MaxChunk: 64 * kib, Chain: &chain{run: func(_ context.Context, c *stream.Chunk) error {
		for _, n := range []int{64*kib + 1, 64 * kib} {
			errs = append(errs, c.Replace(message(n)))
			c.Mark()
		}
		errs = append(errs, c.Replace(message(60*kib)))
		return nil
	}}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	h := s.Half(stream.ToClient)
	data, err := h.Read(t.Context(), strings.NewReader("abc"), 3)
	if err != nil {
		t.Fatal(err)
	}
	out, err := h.Run(t.Context(), stream.Piece{Data: data})
	if err != nil || !bytes.Equal(out, message(64*kib)) {
		t.Fatalf("Run = %d bytes, %v", len(out), err)
	}
	if len(errs) != 3 || !errors.Is(errs[0], filter.ErrTooLarge) || errs[1] != nil || !errors.Is(errs[2], filter.ErrBudget) {
		t.Errorf("replacements over the cap, within it and past the budget = %v", errs)
	}
	wantUsed(t, b, "with a replacement,", 96*kib)
	h.Done()
	wantUsed(t, b, "with the replacement forwarded,", 32*kib)
}

// TestFilterCallsNeverOverlap: the subscribers of one stream run for one
// chunk at a time, in both directions together: they share the request's
// exchange, which these calls stand for with a plain variable.
func TestFilterCallsNeverOverlap(t *testing.T) {
	const chunks = 200
	calls, running := 0, false
	s := open(t, body.NewBudget(1<<20, nil), func(context.Context, *stream.Chunk) error {
		if running {
			t.Error("two Filter calls at once")
		}
		running = true
		calls++
		runtime.Gosched()
		running = false
		return nil
	})
	defer s.Close()
	var wg sync.WaitGroup
	for _, d := range []stream.Direction{stream.ToClient, stream.ToUpstream} {
		wg.Go(func() {
			for range chunks {
				if _, err := s.Half(d).Run(t.Context(), stream.Piece{Data: []byte("a")}); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if calls != 2*chunks {
		t.Errorf("%d calls, want %d", calls, 2*chunks)
	}
}

// TestWaitingDirectionHoldsNobodyUp: while a direction waits for bytes, the
// chunks of the other pass their subscribers.
func TestWaitingDirectionHoldsNobodyUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := body.NewBudget(64*kib, nil)
		if err := b.ReserveStream(32*kib, 0); err != nil {
			t.Fatal(err)
		}
		s := open(t, b, func(context.Context, *stream.Chunk) error { return nil })
		ctx, cancel := context.WithCancel(t.Context())
		waits := start(ctx, readings()[0], s.Half(stream.ToUpstream), message(40*kib))
		if waits.done {
			t.Fatalf("a chunk of 40 KiB fits, %v", waits.err)
		}
		if out, err := s.Half(stream.ToClient).Run(t.Context(), stream.Piece{Data: []byte("a")}); string(out) != "a" || err != nil {
			t.Errorf("Run = %q, %v", out, err)
		}
		cancel()
		synctest.Wait()
		s.Close()
		if !waits.done {
			t.Error("the wait goes on")
		}
	})
}

// TestStreamsUnderLoad: streams that carry chunks of every size both ways at
// once keep to the budget, all get on, and give everything back.
func TestStreamsUnderLoad(t *testing.T) {
	b := body.NewBudget(1<<20, nil)
	sizes := []int{0, 100, 5 * kib, 31 * kib, 40 * kib, 100 * kib, 300 * kib}
	streams := make([]*stream.Stream, 8)
	for i := range streams {
		streams[i] = open(t, b, func(_ context.Context, c *stream.Chunk) error {
			if len(c.Data()) != 5*kib {
				return nil
			}
			// The others may hold every byte: a Replace does not wait.
			if err := c.Replace(message(6 * kib)); !errors.Is(err, filter.ErrBudget) {
				return err
			}
			return nil
		})
	}
	var wg sync.WaitGroup
	for i, s := range streams {
		wg.Go(func() {
			defer s.Close()
			var both sync.WaitGroup
			for _, d := range []stream.Direction{stream.ToClient, stream.ToUpstream} {
				both.Go(func() {
					h := s.Half(d)
					for k := range 60 {
						msg := message(sizes[(i+k+int(d))%len(sizes)])
						got, err := h.Read(t.Context(), bytes.NewReader(msg), int64(len(msg)))
						if err != nil || !bytes.Equal(got, msg) {
							t.Errorf("read %d bytes, %v", len(got), err)
							return
						}
						if _, err := h.Run(t.Context(), stream.Piece{Data: got}); err != nil {
							t.Error(err)
							return
						}
						h.Done()
					}
				})
			}
			both.Wait()
		})
	}
	wg.Wait()
	if b.Used() != 0 || b.Waiting() != 0 {
		t.Errorf("%d bytes held and %d streams waiting after the last stream", b.Used(), b.Waiting())
	}
}

// TestWorkAndKeep: what a Source takes to read a chunk is the stream's until Done,
// and what it keeps from one chunk to the next, which takes the place of the work,
// until it keeps less, both beside the bytes of the chunk and with no cap but the
// budget.
func TestWorkAndKeep(t *testing.T) {
	b := body.NewBudget(4096*kib, nil)
	s := open(t, b, nil)
	defer s.Close()
	h := s.Half(stream.ToClient)
	wants := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.Scan(t.Context(), bytes.NewReader(message(4*kib)), whole(4*kib)); err != nil {
		t.Fatal(err)
	}
	wants(h.Work(t.Context(), 28*kib))
	wantUsed(t, b, "with 28 KiB of work beside a buffer of 4,", 32*kib)
	wants(h.Work(t.Context(), 92*kib))
	wantUsed(t, b, "with 92 KiB of work,", 96*kib)
	wants(h.Keep(t.Context(), 32*kib))
	wantUsed(t, b, "with 32 KiB to keep of that work and the buffer,", 64*kib)
	if !h.Grab(32 * kib) {
		t.Fatal("Grab fails with a budget that is free")
	}
	wantUsed(t, b, "with 32 KiB more of work,", 96*kib)
	wants(h.Work(t.Context(), 10*kib))
	wantUsed(t, b, "with 10 KiB of work,", 64*kib)
	wants(h.Work(t.Context(), 2048*kib))
	wantUsed(t, b, "with more work than a chunk may have bytes,", 2112*kib)
	h.Done()
	wantUsed(t, b, "after Done, with 32 KiB to keep and 4 of a buffer,", 64*kib)
	wants(h.Keep(t.Context(), 28*kib))
	wantUsed(t, b, "with 28 KiB to keep,", 32*kib)

	// The next chunk grows beside what is kept.
	if _, err := h.Scan(t.Context(), bytes.NewReader(message(36*kib)), whole(36*kib)); err != nil {
		t.Fatal(err)
	}
	wantUsed(t, b, "with a chunk of 36 KiB in a buffer of 64 beside what is kept,", 96*kib)
	h.Done()
	wants(h.Keep(t.Context(), 0))
	h.Done()
	wantUsed(t, b, "with nothing to keep,", 32*kib)
	s.Close()
	wantUsed(t, b, "closed,", 0)
	if err := h.Work(t.Context(), 1); !errors.Is(err, stream.ErrClosed) {
		t.Errorf("Work on a closed stream = %v, want %v", err, stream.ErrClosed)
	}
	if err := h.Keep(t.Context(), 100*kib); !errors.Is(err, stream.ErrClosed) || h.Grab(100*kib) {
		t.Errorf("Keep on a closed stream = %v, want %v", err, stream.ErrClosed)
	}
}

// TestFreeAndSpend: a reader gives back a part of what it took for its work, and leaves
// another to the message that it reads next, which then does not wait for bytes that
// nobody has any more.
func TestFreeAndSpend(t *testing.T) {
	b := body.NewBudget(4096*kib, nil)
	s := open(t, b, nil)
	defer s.Close()
	h := s.Half(stream.ToClient)
	if err := h.Work(t.Context(), 320*kib); err != nil {
		t.Fatal(err)
	}
	wantUsed(t, b, "with 320 KiB of work,", 320*kib)
	h.Free(64 * kib)
	wantUsed(t, b, "with 64 KiB of them given back,", 256*kib)
	free := b.Effective() - b.StreamUsed()
	if err := b.ReserveStream(free, 0); err != nil {
		t.Fatal(err)
	}
	h.Spend(128 * kib)
	// Without the bytes that were left to it, the message would wait for ever.
	msg, err := h.Read(t.Context(), bytes.NewReader(message(128*kib)), 128*kib)
	if err != nil || len(msg) != 128*kib {
		t.Fatalf("Read = %d bytes, %v", len(msg), err)
	}
	b.ReleaseStream(free, 0)
	wantUsed(t, b, "with a message of 128 KiB beside as much work,", 256*kib)
	h.Free(128 * kib)
	wantUsed(t, b, "with the message alone,", 128*kib)
	h.Done()
	s.Close()
	wantUsed(t, b, "closed,", 0)
}

// TestScratch: a stream for what it takes to pass messages on, which nobody holds whole,
// reserves that alone: nothing from its opening on, what each direction asks for beside
// the other, and nothing again after Done. It waits for bytes as any stream does, with
// none in hand, and has none left once it is closed.
func TestScratch(t *testing.T) {
	if _, err := stream.Open(stream.Config{Scratch: true}); code(err) != stream.CodeBudget {
		t.Errorf("Open without a budget = %v, want %s", err, stream.CodeBudget)
	}
	synctest.Test(t, func(t *testing.T) {
		b := body.NewBudget(512*kib, nil)
		s, err := stream.Open(stream.Config{Budget: b, MaxChunk: kib, Scratch: true})
		if err != nil {
			t.Fatal(err)
		}
		if s.Subscribed() {
			t.Error("a stream without a Chain has subscribers")
		}
		wantUsed(t, b, "open,", 0)
		in, out := s.Half(stream.ToUpstream), s.Half(stream.ToClient)
		for _, h := range []*stream.Half{in, out} {
			if err := h.Work(t.Context(), 48*kib); err != nil {
				t.Fatal(err)
			}
		}
		wantUsed(t, b, "with 48 KiB for each direction,", 96*kib)
		in.Done()
		wantUsed(t, b, "with those of one,", 64*kib)
		out.Free(48 * kib)
		wantUsed(t, b, "with none,", 0)
		out.Done()

		all := b.Effective()
		if err := b.ReserveStream(all, 0); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		work := func(ctx context.Context) {
			go func() { done <- in.Work(ctx, 48*kib) }()
			synctest.Wait()
			if b.Waiting() != 1 {
				t.Fatalf("%d streams wait for bytes that nobody has, want 1", b.Waiting())
			}
			wantUsed(t, b, "while it waits,", all)
		}
		gone := errors.New("the client is gone")
		ctx, cancel := context.WithCancelCause(t.Context())
		work(ctx)
		cancel(gone)
		if err := <-done; !errors.Is(err, gone) {
			t.Errorf("Work of a request that ends = %v, want %v", err, gone)
		}
		work(t.Context())
		b.ReleaseStream(all, 0)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		wantUsed(t, b, "after the wait,", 64*kib)
		s.Close()
		wantUsed(t, b, "closed,", 0)
	})
}

// TestFree: what Grab has reserved goes back piece by piece while the chunk is still
// in hand, and no more than that: neither what the chunk takes nor what its stream
// has anyway.
func TestFree(t *testing.T) {
	b := body.NewBudget(4096*kib, nil)
	s := open(t, b, nil)
	defer s.Close()
	h := s.Half(stream.ToClient)
	if _, err := h.Read(t.Context(), bytes.NewReader(message(64*kib)), 64*kib); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if !h.Grab(32 * kib) {
			t.Fatal("Grab fails with a budget that is free")
		}
	}
	wantUsed(t, b, "with 96 KiB beside a chunk of 64,", 160*kib)
	h.Free(32 * kib)
	wantUsed(t, b, "after a third of them went back,", 128*kib)
	h.Free(1024 * kib)
	wantUsed(t, b, "after more than all of them went back,", 64*kib)
	h.Free(1)
	wantUsed(t, b, "with the chunk alone,", 64*kib)
	h.Done()
	wantUsed(t, b, "after Done,", 32*kib)
	h.Free(1)
	wantUsed(t, b, "with nothing to give back,", 32*kib)
}

// TestWorkWaits: the work on a chunk waits for bytes to free up as the chunk does,
// and Grab does not wait.
func TestWorkWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := body.NewBudget(512*kib, nil)
		s := open(t, b, nil)
		defer s.Close()
		h := s.Half(stream.ToClient)
		free := b.Effective() - b.StreamUsed()
		if err := b.ReserveStream(free, 0); err != nil {
			t.Fatal(err)
		}
		if h.Grab(64 * kib) {
			t.Fatal("Grab has bytes that nobody has")
		}
		done := make(chan error, 1)
		go func() { done <- h.Work(t.Context(), 64*kib) }()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("Work does not wait: %v", err)
		default:
		}
		b.ReleaseStream(free, 0)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		wantUsed(t, b, "after the wait,", 64*kib)

		ctx, cancel := context.WithCancelCause(t.Context())
		if err := b.ReserveStream(b.Effective()-b.StreamUsed(), 0); err != nil {
			t.Fatal(err)
		}
		gone := errors.New("the client is gone")
		go func() { done <- h.Keep(ctx, 96*kib) }()
		synctest.Wait()
		cancel(gone)
		if err := <-done; !errors.Is(err, gone) {
			t.Errorf("Keep of a request that ends = %v, want %v", err, gone)
		}
	})
}
