// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pdk

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/ravindu-rev/ruralz/sdk/go/abi"
)

// TestErrors: a negative result is an *Error that errors.Is matches by
// code; the sticky ones are ERR_PHASE, ERR_BUDGET and ERR_DENIED.
func TestErrors(t *testing.T) {
	if errOf(0) != nil || errOf(5) != nil {
		t.Fatal("a non-negative result is an error")
	}
	err := errOf(int32(abi.ErrAbsent))
	if !errors.Is(err, ErrAbsent) || errors.Is(err, ErrLimit) {
		t.Errorf("errors.Is(%v) mismatched", err)
	}
	for code, sticky := range map[abi.Err]bool{
		abi.ErrAbsent: false, abi.ErrPhase: true, abi.ErrBudget: true, abi.ErrLimit: false,
		abi.ErrUnavailable: false, abi.ErrInvalid: false, abi.ErrDenied: true,
	} {
		e := &Error{Code: code}
		if e.Sticky() != sticky || e.Error() == "" {
			t.Errorf("%v: Sticky = %v, want %v", code, e.Sticky(), sticky)
		}
	}
	if (&Error{Code: -99}).Error() != "ruralz: error -99" {
		t.Error("an unknown code's text")
	}
}

// TestReadOutput: a value that fits returns at once; a longer one comes
// back as its length and is read again with that capacity; an error
// returns the Error; every buffer the host wrote into is zeroed.
func TestReadOutput(t *testing.T) {
	value := bytes.Repeat([]byte("v"), initialOutput+10)
	var seen [][]byte
	got, err := readOutput(func(buf []byte) int32 {
		seen = append(seen, buf)
		if len(buf) < len(value) {
			copy(buf, "partial")
			return n32(len(value))
		}
		copy(buf, value)
		return n32(len(value))
	})
	if err != nil || !bytes.Equal(got, value) || len(seen) != 2 {
		t.Fatalf("readOutput = %d bytes, %v after %d calls", len(got), err, len(seen))
	}
	for i, b := range seen {
		if bytes.ContainsFunc(b, func(r rune) bool { return r != 0 }) {
			t.Errorf("buffer %d not zeroed", i)
		}
	}
	if _, err := readOutput(func([]byte) int32 { return int32(abi.ErrAbsent) }); !errors.Is(err, ErrAbsent) {
		t.Errorf("readOutput error = %v", err)
	}
}

// TestReadStream reads until the host returns 0, and fails on an error.
func TestReadStream(t *testing.T) {
	src := bytes.Repeat([]byte("abc"), 3000)
	off := 0
	got, err := readStream(func(buf []byte) int32 {
		n := copy(buf, src[off:])
		off += n
		return n32(n)
	})
	if err != nil || !bytes.Equal(got, src) {
		t.Fatalf("readStream = %d bytes, %v", len(got), err)
	}
	if _, err := readStream(func([]byte) int32 { return int32(abi.ErrPhase) }); !errors.Is(err, ErrPhase) {
		t.Errorf("readStream error = %v", err)
	}
}

// TestDecodeHeaders reads the header list encoding and refuses a
// truncated one.
func TestDecodeHeaders(t *testing.T) {
	var b []byte
	for _, f := range [][2]string{{"accept", "*/*"}, {"x-a", ""}} {
		b = binary.LittleEndian.AppendUint32(b, u32(len(f[0])))
		b = append(b, f[0]...)
		b = binary.LittleEndian.AppendUint32(b, u32(len(f[1])))
		b = append(b, f[1]...)
	}
	hs, err := decodeHeaders(b)
	if err != nil || len(hs) != 2 || hs[0] != (Header{"accept", "*/*"}) || hs[1] != (Header{"x-a", ""}) {
		t.Fatalf("decodeHeaders = %v, %v", hs, err)
	}
	for _, bad := range [][]byte{b[:2], b[:7], b[:len(b)-1]} {
		if _, err := decodeHeaders(bad); err == nil {
			t.Errorf("decodeHeaders(%x) accepted a truncated list", bad)
		}
	}
}

// TestAllocations: rz_alloc buffers live until rz_free, which zeroes them;
// rz_configure hands the handler a copy and refuses on its error or an
// unknown buffer.
func TestAllocations(t *testing.T) {
	a := allocations{live: map[uintptr][]byte{}}
	p := a.alloc(5)
	b, ok := a.bytes(p, 5)
	if !ok {
		t.Fatal("a live buffer is unknown")
	}
	copy(b, "hello")
	if _, ok := a.bytes(p, 6); ok {
		t.Error("bytes past the buffer")
	}
	a.free(p)
	if !bytes.Equal(b, make([]byte, 5)) {
		t.Errorf("rz_free left %q", b)
	}
	if _, ok := a.bytes(p, 1); ok {
		t.Error("a freed buffer is still known")
	}
	if z := a.alloc(0); z == 0 {
		t.Error("a zero-length buffer has no address")
	}

	old := heap
	t.Cleanup(func() { heap, configure = old, nil })
	heap = allocations{live: map[uintptr][]byte{}}
	cp := heap.alloc(7)
	cb, _ := heap.bytes(cp, 7)
	copy(cb, `{"a":1}`)
	var got []byte
	SetConfigure(func(c []byte) error { got = c; return nil })
	if r := configureAt(cp, 7); r != 0 || string(got) != `{"a":1}` {
		t.Fatalf("configureAt = %d, %q", r, got)
	}
	heap.free(cp)
	if string(got) != `{"a":1}` {
		t.Error("the handler's copy was zeroed with the host buffer")
	}
	SetConfigure(func([]byte) error { return errors.New("no") })
	cp = heap.alloc(2)
	if r := configureAt(cp, 2); r != 1 {
		t.Errorf("a refused config = %d", r)
	}
	if r := configureAt(12345, 1); r != 1 {
		t.Errorf("an unknown buffer = %d", r)
	}
	SetConfigure(nil)
	if r := configureAt(cp, 2); r != 0 {
		t.Errorf("without a handler = %d", r)
	}
}

// n32 is a test length as a host return value.
func n32(n int) int32 { return int32(n) } //nolint:gosec // G115: test buffers are far below 2 GiB

// u32 is a test length as a header list length field.
func u32(n int) uint32 { return uint32(n) } //nolint:gosec // G115: test strings are far below 4 GiB
