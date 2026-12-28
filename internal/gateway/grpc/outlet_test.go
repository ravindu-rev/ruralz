// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// Tests for how the messages of an answer go out, and for the memory that takes.

// noise returns n bytes that no compression makes fewer, the same ones every time.
func noise(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.NewChaCha8([32]byte{1}).Read(b)
	return b
}

// TestDeflated: compressed bytes never take more than deflated says, which is what a
// stream reserves for them, however badly they compress.
func TestDeflated(t *testing.T) {
	l := NewLibrary(nil, nil)
	for _, n := range []int{0, 1, 100, 1 << 10, 64<<10 - 1, 64 << 10, 64<<10 + 1, 1<<20 + 7} {
		mixed := noise(n)
		for at := 5000; at < n; at += 10000 {
			clear(mixed[at:min(at+5000, n)])
		}
		for kind, p := range map[string][]byte{"noise": noise(n), "noise and nothing": mixed, "nothing": make([]byte, n)} {
			var to jsonval.Buffer
			if err := l.deflate(&to, p); err != nil {
				t.Fatal(err)
			}
			zipped := to.Bytes()
			if int64(len(zipped)) > deflated(int64(n)) {
				t.Errorf("%d bytes of %s take %d compressed, and %d are said to be enough", n, kind, len(zipped), deflated(int64(n)))
			}
			z, err := gzip.NewReader(bytes.NewReader(zipped))
			if err != nil {
				t.Fatal(err)
			}
			if back, err := io.ReadAll(z); err != nil || !bytes.Equal(back, p) {
				t.Errorf("%d bytes of %s come back as %d others, %v", n, kind, len(back), err)
			}
		}
	}
}

// TestDeflateChargesFirst: the compressed form of a message has its memory from the
// budget before it takes any, and one that finds no room there leaves nothing behind.
func TestDeflateChargesFirst(t *testing.T) {
	l := NewLibrary(nil, nil)
	z := gzip.NewWriter(io.Discard)
	l.deflaters = sync.Pool{New: func() any { return z }}
	var works []allocs.Work
	for _, p := range [][]byte{noise(2 << 10), noise(300 << 10), make([]byte, 5<<20)} {
		works = append(works, allocs.Work{Name: fmt.Sprintf("%d bytes", len(p)), Do: func(b *allocs.Ledger) (any, int64, error) {
			return body.Build(b, len(p)/4, func(to *jsonval.Buffer) error { return l.deflate(to, p) })
		}})
	}
	allocs.CheckFirst(t, works...)
	for _, p := range [][]byte{noise(2 << 10), noise(300 << 10)} {
		b := &allocs.Ledger{Limit: int64(len(p)) / 2, Refusal: body.ErrBudget}
		_, _, err := body.Build(b, len(p)/4, func(to *jsonval.Buffer) error { return l.deflate(to, p) })
		if !errors.Is(err, body.ErrBudget) || b.Reserved != 0 || len(l.deflating) != 0 {
			t.Errorf("%d bytes in half the room: %v with %d bytes reserved and %d writers in use", len(p), err, b.Reserved, len(l.deflating))
		}
	}
}

// gate is a budget that lets nobody through until open is closed, and counts who asked.
type gate struct {
	asked atomic.Int64
	open  chan struct{}
}

func (g *gate) Reserve(int64) error {
	g.asked.Add(1)
	<-g.open
	return nil
}

func (*gate) Release(int64) {}

// TestDeflaters: a gzip writer takes far more memory than most messages do, which is
// in no budget, so there are never more of them in use than the Node has processors,
// and those who wait get theirs.
func TestDeflaters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := NewLibrary(nil, nil)
		g := &gate{open: make(chan struct{})}
		var done atomic.Int64
		most := cap(l.deflating)
		for range 3 * most {
			go func() {
				var to jsonval.Buffer
				to.Reset(g, 0)
				if err := l.deflate(&to, []byte("message")); err != nil {
					t.Error(err)
				}
				done.Add(1)
			}()
		}
		synctest.Wait()
		if in := g.asked.Load(); in != int64(most) || most < 1 {
			t.Errorf("%d writers are in use at once, want %d", in, most)
		}
		close(g.open)
		synctest.Wait()
		if n := done.Load(); n != int64(3*most) || len(l.deflating) != 0 {
			t.Errorf("%d messages of %d are done, and %d writers in use", n, 3*most, len(l.deflating))
		}
	})
}

// sink is an http.ResponseWriter that counts what it gets.
type sink struct {
	h http.Header
	n int
}

func (s *sink) Header() http.Header { return s.h }

func (*sink) WriteHeader(int) {}

func (*sink) Flush() {}

func (s *sink) Write(p []byte) (int, error) {
	s.n += len(p)
	return len(p), nil
}

// TestMessagesAreNotCopied: the messages of an answer go out of the memory that they
// stand in, in every protocol, so what an answer takes beside them is no more for a
// long one.
func TestMessagesAreNotCopied(t *testing.T) {
	l := NewLibrary(nil, nil)
	long := bytes.Repeat([]byte("m"), 4<<20)
	for _, media := range []string{mediaGRPC, mediaWeb, "application/grpc-web-text", mediaConnect, mediaUnary} {
		c, r := callOf(t, media)
		terms, err := termsOf(c, r)
		if err != nil {
			t.Fatal(err)
		}
		answers := map[string]func(msg []byte) *answer{
			"the one message": func(msg []byte) *answer {
				return &answer{message: msg, stream: func(out *outlet) error { return out.only(msg, false) }}
			},
			"messages of a stream": func(msg []byte) *answer {
				return &answer{message: msg, stream: func(out *outlet) error {
					return errors.Join(out.open(), out.send(msg, false), out.send(msg, true))
				}}
			},
		}
		for name, of := range answers {
			write := func(msg []byte) uint64 {
				return allocs.Least(3, func() {
					w := &sink{h: http.Header{}}
					l.write(t.Context(), w, terms, of(msg))
					if w.n < len(msg) {
						t.Errorf("%s: %s has %d bytes for a message of %d", media, name, w.n, len(msg))
					}
				})
			}
			if short, much := write([]byte("m")), write(long); much > short+4<<10 {
				t.Errorf("%s: %s of %d bytes takes %d bytes, and a short one %d", media, name, len(long), much, short)
			}
		}
	}
}
