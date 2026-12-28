// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

// inflate returns what f makes of the payload r.
func inflate(f *inflater, r io.Reader) (string, error) {
	f.reset(r)
	defer f.reset(nil)
	b, err := io.ReadAll(f)
	return string(b), err
}

// TestInflateExamples checks the messages of RFC 7692 sections 7.2.3.1 to
// 7.2.3.6 and what no message is, on one inflater, so nothing of a message shows
// in the next.
func TestInflateExamples(t *testing.T) {
	stored := "\x00\x05\x00\xfa\xffHello"
	f := newInflater()
	for _, tt := range []struct {
		name, payload, want string
		bad                 bool
	}{
		{"one block", "\xf2\x48\xcd\xc9\xc9\x07\x00", "Hello", false},
		{"a block that is not compressed", stored + "\x00", "Hello", false},
		{"a last block", "\xf3\x48\xcd\xc9\xc9\x07\x00\x00", "Hello", false},
		{"two blocks", "\xf2\x48\x05\x00\x00\x00\xff\xff\xca\xc9\xc9\x07\x00", "Hello", false},
		{"an empty message", "\x00", "", false},
		{"no payload", "", "", false},
		{"a last block and another message part", "\xf3\x48\xcd\xc9\xc9\x07\x00" + "\xf2\x48\xcd\xc9\xc9\x07\x00", "HelloHello", false},
		{"a last block and another last one", "\x01\x05\x00\xfa\xffHello" + "\xf3\x48\xcd\xc9\xc9\x07\x00\x00", "HelloHello", false},
		{"a reference to the message before", "\xf2\x00\x11\x00\x00", "", true},
		{"a message cut short", "\xf2\x48\xcd", "", true},
		{"a stored block cut short", stored[:8], "", true},
		{"a block of no type", "\xff\xff\xff\xff", "", true},
		{"a stored block with a wrong length", "\x00\x05\x00\x00\x00Hello\x00", "", true},
		{"a last block and no block behind it", "\x01\x05\x00\xfa\xffHello" + "\xff\xff\xff\xff\xff\xff\xff\xff\xff\xff\xff\xff", "", true},
		{"one block, once more", "\xf2\x48\xcd\xc9\xc9\x07\x00", "Hello", false},
	} {
		for name, src := range map[string]io.Reader{
			"at once":      strings.NewReader(tt.payload),
			"byte by byte": iotest.OneByteReader(strings.NewReader(tt.payload)),
			"with its end": iotest.DataErrReader(strings.NewReader(tt.payload)),
		} {
			got, err := inflate(f, src)
			if tt.bad {
				if !errors.Is(err, errDeflate) {
					t.Errorf("%s, %s = %q, %v, want errDeflate", tt.name, name, got, err)
				}
				continue
			}
			if err != nil || got != tt.want {
				t.Errorf("%s, %s = %q, %v, want %q", tt.name, name, got, err, tt.want)
			}
		}
	}
}

// TestInflateAsItComes checks that a reader has every block that came before the
// payload is read on, those behind a last block too, however short they are.
func TestInflateAsItComes(t *testing.T) {
	last, block, flush := "\xf3\x48\xcd\xc9\xc9\x07\x00", "\xf2\x48\xcd\xc9\xc9\x07\x00", "\x00\x00\xff\xff"
	for _, tt := range []struct {
		name  string
		parts []string
		// want is what was given out before each part and before the end.
		want []string
		msg  string
	}{
		{"last blocks", []string{last, last, last}, []string{"", "Hello", "HelloHello", "HelloHelloHello"}, "HelloHelloHello"},
		{"a last block cut in two", []string{last[:3], last[3:], last[:1], last[1:]}, []string{"", "", "Hello", "Hello", "HelloHello"}, "HelloHello"},
		{"a flushed block behind a last one", []string{last, block + flush, block}, []string{"", "Hello", "HelloHello", "HelloHello"}, "HelloHelloHello"},
	} {
		var got []byte
		src := &arrivals{}
		for _, p := range tt.parts {
			src.parts = append(src.parts, []byte(p))
		}
		src.waits = func() {
			if string(got) != tt.want[src.at] {
				t.Errorf("%s: with %d parts in, %q was given out, want %q", tt.name, src.at, got, tt.want[src.at])
			}
		}
		f := newInflater()
		f.reset(src)
		var err error
		for p := make([]byte, 16); err == nil; {
			var n int
			n, err = f.Read(p)
			got = append(got, p[:n]...)
		}
		if !errors.Is(err, io.EOF) || string(got) != tt.msg {
			t.Errorf("%s = %q, %v, want %q", tt.name, got, err, tt.msg)
		}
	}
}

// TestInflateHopEnds checks a hop that ends inside a compressed message: that is
// what the reader learns, and not that the message does not decompress.
func TestInflateHopEnds(t *testing.T) {
	for _, end := range []error{&peerError{cause: peerGone, err: io.EOF}, errClosing} {
		f := newInflater()
		if _, err := inflate(f, io.MultiReader(strings.NewReader("\xf2\x48\xcd"), iotest.ErrReader(end))); !errors.Is(err, end) || !fromHop(err) {
			t.Errorf("a hop that ended with %v = %v", end, err)
		}
	}
}

// TestDeflateRoundTrip checks that every peer reads what the Node compresses,
// whatever the size of the message, of its pieces and of the window: with the
// decompressor of the tests and with the package's own.
func TestDeflateRoundTrip(t *testing.T) {
	texts := strings.Repeat("The quick brown fox jumps over the lazy dog. ", 4000)
	mixed := string(noise(4, 5000)) + texts[:50_000] + string(noise(5, 5000))
	f, d := newInflater(), newDeflater()
	for _, window := range []int{8, 9, 12, 15} {
		for _, msg := range []string{"", "a", texts[:511], texts[:512], texts[:32<<10], texts[:32<<10+1], texts, string(noise(6, 40_000)), mixed} {
			for _, size := range []int{1000, pieceSize} {
				if size == 1000 && len(msg) > 60_000 {
					continue
				}
				var payload []byte
				rest := msg
				for {
					n := min(size, len(rest))
					payload = append(payload, d.piece([]byte(rest[:n]), window, n == len(rest))...)
					if rest = rest[n:]; rest == "" {
						break
					}
				}
				if got := inflated(t, payload); string(got) != msg {
					t.Errorf("%d bytes in pieces of %d and a window of %d bits come back as %d others", len(msg), size, window, len(got))
				}
				if got, err := inflate(f, bytes.NewReader(payload)); err != nil || got != msg {
					t.Errorf("%d bytes in pieces of %d and a window of %d bits come back to the Node as %d, %v", len(msg), size, window, len(got), err)
				}
			}
		}
	}
}

// TestDeflateKeepsToTheWindow checks that a message refers back no further than
// the window the peer holds: what repeats after more than that costs its size
// again.
func TestDeflateKeepsToTheWindow(t *testing.T) {
	d := newDeflater()
	for window := 8; window < 15; window++ {
		once := noise(window, 1<<window)
		if twice := d.piece(bytes.Repeat(once, 2), window, true); len(twice) < 2*len(once) {
			t.Errorf("a window of %d bits: what repeats after %d bytes was compressed", window, len(once))
		}
		if wide := d.piece(bytes.Repeat(once, 2), 15, true); len(wide) > len(once)*3/2 {
			t.Errorf("a window of 15 bits: %d bytes that repeat after %d went out as %d", 2*len(once), len(once), len(wide))
		}
	}
}

// TestDeflateFitsItsBuffer checks that a piece nothing compresses still fits in
// the buffer that it came in, whatever the window: the frame then has one length, and
// the hop no second buffer.
func TestDeflateFitsItsBuffer(t *testing.T) {
	e := NewEngine(nil)
	piece := noise(7, pieceSize)
	for window := 8; window <= 15; window++ {
		for _, last := range []bool{false, true} {
			buf := e.buffer()
			copy(buf.b[headerSize:], piece)
			b := e.deflate(buf.b[:headerSize+pieceSize], window, last)
			if len(b) <= headerSize+pieceSize || &b[0] != &buf.b[0] {
				t.Errorf("a window of %d bits: a piece takes %d bytes, or memory beside the %d of its buffer", window, len(b), bufferSize)
			}
			if last && !bytes.Equal(inflated(t, b[headerSize:]), piece) {
				t.Errorf("a window of %d bits: the piece does not come back", window)
			}
		}
	}
}

// TestDeflatersAreFew checks that the Engine makes a compressor only once it
// needs one, and no more than there are.
func TestDeflatersAreFew(t *testing.T) {
	e := NewEngine(nil)
	made := func() (n int) {
		for range cap(e.deflaters) {
			d := <-e.deflaters
			if d != nil {
				n++
			}
			e.deflaters <- d
		}
		return n
	}
	if n := made(); n != 0 {
		t.Errorf("an Engine that compressed nothing has %d compressors", n)
	}
	for range 3 * cap(e.deflaters) {
		e.deflate(append(make([]byte, headerSize), 'a'), 15, true)
	}
	if n := made(); n < 1 || n > cap(e.deflaters) {
		t.Errorf("%d compressors, want 1 to %d", n, cap(e.deflaters))
	}
}
