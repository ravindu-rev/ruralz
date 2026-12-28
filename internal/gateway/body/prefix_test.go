// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package body

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"testing"
	"testing/iotest"
)

// prefixSize is the length of the prefixes of the tests, the one that
// match.graphql reads.
const prefixSize = 64 * kib

// client is a request body that counts what was read of it.
type client struct {
	io.Reader
	read   int64
	closed int
}

func (c *client) Read(p []byte) (int, error) {
	n, err := c.Reader.Read(p)
	c.read += int64(n)
	return n, err
}

func (c *client) Close() error {
	c.closed++
	return nil
}

// TestReadPrefix checks the prefix of bodies on both sides of its size, that the
// whole body is read again from its first byte, and that the reservation, made in
// full before the first read, goes back with the last byte of the prefix.
func TestReadPrefix(t *testing.T) {
	const limit = 1 << 20
	cases := []struct {
		name     string
		size     int
		declared int64
		wrap     func(io.Reader) io.Reader
		prefix   int
		whole    bool
	}{
		{"one byte", 1, 1, nil, 1, true},
		{"one byte of unknown length", 1, -1, nil, 1, true},
		{"a byte short of the prefix", prefixSize - 1, -1, nil, prefixSize - 1, true},
		{"the length of the prefix", prefixSize, prefixSize, nil, prefixSize, true},
		// Whether more follows is known only once it does or the body ends.
		{"the length of the prefix, unknown", prefixSize, -1, nil, prefixSize, false},
		{"a byte more than the prefix", prefixSize + 1, prefixSize + 1, nil, prefixSize, false},
		{"four times the prefix", 4 * prefixSize, -1, nil, prefixSize, false},
		{"byte by byte", 3000, 3000, iotest.OneByteReader, 3000, true},
		{"the end with the last byte", 3000, -1, iotest.DataErrReader, 3000, true},
		{"the end of a long body with its last byte", prefixSize + 9, -1, iotest.DataErrReader, prefixSize, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bud, sent := NewBudget(1<<20, nil), pattern(tc.size)
			var r io.Reader = bytes.NewReader(sent)
			if tc.wrap != nil {
				r = tc.wrap(r)
			}
			src := &client{Reader: readerFunc(func(p []byte) (int, error) {
				if got := bud.GateUsed(); got != prefixSize {
					t.Errorf("reserved %d while the prefix is read, want %d", got, prefixSize)
				}
				return r.Read(p)
			})}
			p, err := ReadPrefix(t.Context(), src, prefixSize, tc.declared, limit, bud, 0)
			if err != nil {
				t.Fatal(err)
			}
			if got := p.Bytes(); !bytes.Equal(got, sent[:tc.prefix]) || p.Whole() != tc.whole {
				t.Errorf("prefix of %d bytes, whole %t; want the first %d, whole %t", len(got), p.Whole(), tc.prefix, tc.whole)
			}
			if cap(p.Bytes()) != tc.prefix {
				t.Errorf("the prefix has a capacity of %d, want its length %d", cap(p.Bytes()), tc.prefix)
			}
			src.Reader = r // The rest is read with nothing reserved.
			got := make([]byte, tc.prefix)
			if _, err := io.ReadFull(p, got); err != nil {
				t.Fatal(err)
			}
			if used := bud.Used(); used != 0 {
				t.Errorf("%d bytes stay reserved once the prefix was read", used)
			}
			rest, err := io.ReadAll(p)
			if err != nil || !bytes.Equal(append(got, rest...), sent) {
				t.Errorf("read %d bytes again (%v), want the %d of the body", len(got)+len(rest), err, len(sent))
			}
			if err := p.Close(); err != nil || src.closed != 1 {
				t.Errorf("Close = %v and closed the client's body %d times, want once", err, src.closed)
			}
			p.Release()
			if p.Len() != int64(tc.prefix) || len(p.Bytes()) != 0 {
				t.Errorf("after its release the prefix has length %d and %d bytes, want the length %d alone", p.Len(), len(p.Bytes()), tc.prefix)
			}
			checkInvariants(t, bud)
		})
	}
}

// readerFunc is a Reader of one function.
type readerFunc func(p []byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// TestReadPrefixEmpty checks that a request without a body takes nothing of the
// budget and reads nothing.
func TestReadPrefixEmpty(t *testing.T) {
	src := &client{Reader: iotest.ErrReader(errors.New("read"))}
	for name, tc := range map[string]struct {
		src      io.ReadCloser
		declared int64
	}{"declared empty": {src, 0}, "none": {nil, -1}, "http.NoBody": {http.NoBody, -1}} {
		p, err := ReadPrefix(t.Context(), tc.src, prefixSize, tc.declared, 100, nil, 0)
		if err != nil || len(p.Bytes()) != 0 || !p.Whole() {
			t.Fatalf("%s: prefix %+v (%v), want an empty whole one", name, p, err)
		}
		if b, err := io.ReadAll(p); len(b) != 0 || err != nil {
			t.Errorf("%s: read %q (%v), want nothing", name, b, err)
		}
		if err := p.Close(); err != nil {
			t.Errorf("%s: Close = %v", name, err)
		}
		p.Release()
	}
}

// TestReadPrefixLimit checks that a body past limits.maxRequestBodyBytes is
// refused as soon as that is known: before a byte is read by its declared length,
// else with the first byte past the limit, although the prefix may be longer.
func TestReadPrefixLimit(t *testing.T) {
	bud := NewBudget(1<<20, nil)
	src := &client{Reader: bytes.NewReader(pattern(500))}
	if _, err := ReadPrefix(t.Context(), src, prefixSize, 101, 100, bud, 0); !errors.Is(err, ErrTooLarge) || src.read != 0 {
		t.Errorf("declared a byte over the limit: %v after %d bytes, want ErrTooLarge after none", err, src.read)
	}
	if _, err := ReadPrefix(t.Context(), src, prefixSize, -1, 100, bud, 0); !errors.Is(err, ErrTooLarge) || src.read != 101 {
		t.Errorf("sent over the limit: %v after %d bytes, want ErrTooLarge after 101", err, src.read)
	}
	for _, declared := range []int64{100, -1} {
		p, err := ReadPrefix(t.Context(), &client{Reader: bytes.NewReader(pattern(100))}, prefixSize, declared, 100, bud, 0)
		if err != nil || !p.Whole() {
			t.Fatalf("the limit itself, declared %d: %v", declared, err)
		}
		p.Release()
	}
	if used := bud.Used(); used != 0 {
		t.Errorf("%d bytes stay reserved", used)
	}
}

// TestReadPrefixBudget checks that a prefix the budget has no room for is refused
// before a byte is read, however short the body is.
func TestReadPrefixBudget(t *testing.T) {
	// A quarter is the stream share, which no gate takes.
	bud := NewBudget(4*Increment, nil)
	held, err := ReadPrefix(t.Context(), &client{Reader: bytes.NewReader(pattern(9))}, prefixSize, 9, 1<<20, bud, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range []*Budget{bud, nil} {
		src := &client{Reader: bytes.NewReader(pattern(9))}
		if _, err := ReadPrefix(t.Context(), src, prefixSize, 9, 1<<20, b, 0); !errors.Is(err, ErrBudget) || src.read != 0 {
			t.Errorf("without room: %v after %d bytes, want ErrBudget after none", err, src.read)
		}
	}
	held.Release()
	if used := bud.Used(); used != 0 {
		t.Errorf("%d bytes stay reserved", used)
	}
}

// TestReadPrefixFails checks a body that cannot be read and a request that ends
// meanwhile: the error is that of either and nothing stays reserved.
func TestReadPrefixFails(t *testing.T) {
	bud, broken := NewBudget(1<<20, nil), errors.New("broken framing")
	src := &client{Reader: io.MultiReader(bytes.NewReader(pattern(10)), iotest.ErrReader(broken))}
	if _, err := ReadPrefix(t.Context(), src, prefixSize, -1, 1<<20, bud, 0); !errors.Is(err, broken) {
		t.Errorf("ReadPrefix = %v, want the error of the body", err)
	}
	ctx, cancel := context.WithCancelCause(t.Context())
	src = &client{Reader: readerFunc(func(p []byte) (int, error) {
		cancel(nil)
		return copy(p, "x"), nil
	})}
	if _, err := ReadPrefix(ctx, src, prefixSize, -1, 1<<20, bud, 0); !errors.Is(err, context.Canceled) || src.read != 1 {
		t.Errorf("ReadPrefix = %v after %d bytes, want the end of the context after one", err, src.read)
	}
	if used := bud.Used(); used != 0 {
		t.Errorf("%d bytes stay reserved", used)
	}
}

// TestPrefixRelease checks that a prefix nobody read, or read in part, gives its
// memory back when its request ends, once, and that a reader left over gets an
// error from then on and none of the next request's bytes.
func TestPrefixRelease(t *testing.T) {
	bud := NewBudget(1<<20, nil)
	for _, taken := range []int{0, 5} {
		src := &client{Reader: bytes.NewReader(pattern(2 * prefixSize))}
		p, err := ReadPrefix(t.Context(), src, prefixSize, -1, 1<<20, bud, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(p, make([]byte, taken)); err != nil {
			t.Fatal(err)
		}
		if used := bud.Used(); used != prefixSize {
			t.Errorf("%d bytes reserved with %d of the prefix read, want %d", used, taken, prefixSize)
		}
		p.Release()
		p.Release()
		if used := bud.Used(); used != 0 {
			t.Errorf("%d bytes stay reserved after Release", used)
		}
		if n, err := p.Read(make([]byte, 9)); n != 0 || err == nil || errors.Is(err, io.EOF) || src.read != prefixSize {
			t.Errorf("Read after Release = %d, %v with %d bytes taken of the client; want an error and no more than the prefix", n, err, src.read)
		}
	}
	checkInvariants(t, bud)
}

// TestPrefixReleaseWhileRead checks a reader of another goroutine, such as a
// protocol library's, that goes on while the request ends.
func TestPrefixReleaseWhileRead(t *testing.T) {
	bud, sent := NewBudget(1<<20, nil), pattern(prefixSize+100)
	for range 200 {
		p, err := ReadPrefix(t.Context(), &client{Reader: bytes.NewReader(sent)}, prefixSize, -1, 1<<20, bud, 0)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		wg.Go(func() {
			got := make([]byte, 0, len(sent))
			for buf := make([]byte, 4096); ; {
				n, err := p.Read(buf)
				got = append(got, buf[:n]...)
				if err != nil {
					break
				}
			}
			if !bytes.HasPrefix(sent, got) {
				t.Error("a reader got bytes that are not the client's")
			}
		})
		p.Release()
		wg.Wait()
	}
	if used := bud.Used(); used != 0 {
		t.Errorf("%d bytes stay reserved", used)
	}
}
