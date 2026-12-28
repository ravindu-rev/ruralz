// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
)

// wireOver returns a wire that reads src, and the payloads of the pings it
// answered.
func wireOver(src io.Reader, client, deflate bool) (*wire, *[]string) {
	pings := &[]string{}
	return &wire{
		src: bufio.NewReader(src), client: client, deflate: deflate, gate: newGate(),
		pong: func(p []byte) { *pings = append(*pings, string(p)) },
	}, pings
}

// handed returns the frames w hands on until its error, read size bytes at a
// time. Every one of them is whole.
func handed(t *testing.T, w *wire, size int) ([]frame, error) {
	t.Helper()
	var out bytes.Buffer
	p := make([]byte, size)
	for {
		n, err := w.Read(p)
		out.Write(p[:n])
		if err != nil {
			got := frames(t, out.Bytes())
			for _, f := range got {
				if f.Masked != w.client {
					t.Errorf("the frame %v was handed on with masked %t", f, f.Masked)
				}
			}
			return got, err
		}
	}
}

// joined puts the messages of fs together, each as the first byte of its first
// frame, with FIN once it is whole, and its payload.
func joined(t *testing.T, fs []frame) []frame {
	t.Helper()
	var out []frame
	open := false
	for _, f := range fs {
		if (f.First&0x0f == cont) != open || f.First&0x08 != 0 {
			t.Fatalf("the frame %v of %v is out of place", f, fs)
		}
		if !open {
			out = append(out, frame{First: f.First &^ fin})
		}
		m := &out[len(out)-1]
		m.Payload = append(m.Payload, f.Payload...)
		m.First |= f.First & fin
		open = f.First&fin == 0
	}
	return out
}

// part is a frame a peer sends, with its length in the form of so many bits, 0
// for the shortest.
type part struct {
	first   byte
	payload string
	form    int
}

// wireBytes returns parts as the bytes of a connection.
func wireBytes(client bool, parts ...part) []byte {
	var b []byte
	for _, p := range parts {
		if p.form == 0 {
			b = append(b, wspeer.Encode(p.first, []byte(p.payload), client)...)
			continue
		}
		b = append(b, wspeer.EncodeLength(p.first, []byte(p.payload), client, p.form)...)
	}
	return b
}

// causeOf returns what err says a peer did, 0 when it says nothing of one.
func causeOf(err error) peerCause {
	var p *peerError
	if !errors.As(err, &p) {
		return 0
	}
	return p.cause
}

// TestWireMessages checks that the messages of a peer are handed on as it sent
// them, whatever frames and reads they come in, and that pings are answered in
// between.
func TestWireMessages(t *testing.T) {
	long := string(noise(2, 70_000))
	for _, tt := range []struct {
		name  string
		parts []part
		want  []frame
		pings []string
	}{
		{"a text", []part{{fin | text, "hello", 0}}, []frame{sent(fin|text, "hello")}, nil},
		{"an empty message", []part{{fin | binry, "", 0}}, []frame{sent(fin|binry, "")}, nil},
		{"two messages", []part{{fin | text, "a", 0}, {fin | binry, "b", 0}}, []frame{sent(fin|text, "a"), sent(fin|binry, "b")}, nil},
		{"fragments", []part{{text, "he", 0}, {cont, "ll", 0}, {fin | cont, "o", 0}}, []frame{sent(fin|text, "hello")}, nil},
		{"empty fragments", []part{{text, "", 0}, {cont, "", 0}, {cont, "a", 0}, {fin | cont, "", 0}}, []frame{sent(fin|text, "a")}, nil},
		{"nothing but empty fragments", []part{{binry, "", 0}, {cont, "", 0}, {fin | cont, "", 0}}, []frame{sent(fin|binry, "")}, nil},
		{"a length of 16 bits", []part{{fin | text, long[:126], 0}, {fin | binry, long[:65535], 0}}, []frame{sent(fin|text, long[:126]), sent(fin|binry, long[:65535])}, nil},
		{"a length of 64 bits", []part{{fin | binry, long, 0}}, []frame{sent(fin|binry, long)}, nil},
		{"a length in more bytes than it needs", []part{{fin | text, "ab", 16}, {fin | text, "c", 64}}, []frame{sent(fin|text, "ab"), sent(fin|text, "c")}, nil},
		{
			"control frames in between",
			[]part{{fin | ping, "1", 0}, {text, "a", 0}, {fin | ping, "", 0}, {fin | pong, "unasked", 0}, {fin | cont, "b", 0}, {fin | ping, long[:125], 0}},
			[]frame{sent(fin|text, "ab")},
			[]string{"1", "", long[:125]},
		},
	} {
		for _, client := range []bool{false, true} {
			b := wireBytes(client, tt.parts...)
			for name, src := range map[string]func() io.Reader{
				"at once":           func() io.Reader { return bytes.NewReader(b) },
				"byte by byte":      func() io.Reader { return iotest.OneByteReader(bytes.NewReader(b)) },
				"in halves":         func() io.Reader { return iotest.HalfReader(bytes.NewReader(b)) },
				"with its end":      func() io.Reader { return iotest.DataErrReader(bytes.NewReader(b)) },
				"in pieces of 1000": func() io.Reader { return &pieces{b: b, n: 1000} },
			} {
				for _, size := range []int{1, 16, 5000} {
					w, pings := wireOver(src(), client, false)
					got, err := handed(t, w, size)
					if causeOf(err) != peerGone {
						t.Errorf("%s, %s: the end of the connection is %v", tt.name, name, err)
					}
					if n := w.bytes.Load(); n != int64(len(b)) {
						t.Errorf("%s, %s: %d bytes counted, want %d", tt.name, name, n, len(b))
					}
					wantFrames(t, joined(t, got), tt.want...)
					if !slices.Equal(*pings, tt.pings) {
						t.Errorf("%s, %s: pings %q answered, want %q", tt.name, name, *pings, tt.pings)
					}
				}
			}
		}
	}
}

// pieces is a connection on which n bytes at a time arrive.
type pieces struct {
	b []byte
	n int
}

// Read implements io.Reader.
func (p *pieces) Read(b []byte) (int, error) {
	if len(p.b) == 0 {
		return 0, io.EOF
	}
	n := copy(b[:min(len(b), p.n)], p.b)
	p.b = p.b[n:]
	return n, nil
}

// arrivals is a connection on which parts arrive one by one, each when a read
// finds nothing left of the one before; waits runs first.
type arrivals struct {
	parts [][]byte
	waits func()
	at    int
}

// Read implements io.Reader.
func (a *arrivals) Read(p []byte) (int, error) {
	a.waits()
	if a.at == len(a.parts) {
		return 0, io.EOF
	}
	n := copy(p, a.parts[a.at])
	a.at++
	return n, nil
}

// TestWireHandsOnWhatArrived checks that nothing that arrived waits for what
// has not: whoever reads the wire has every byte of a message, in whole frames,
// before the wire waits for the peer.
func TestWireHandsOnWhatArrived(t *testing.T) {
	for _, client := range []bool{false, true} {
		var out bytes.Buffer
		b := slices.Concat(wireBytes(client, part{text, "abcdef", 0}), wireBytes(client, part{cont, "gh", 0}), wireBytes(client, part{fin | cont, "ij", 0}))
		head := 2
		if client {
			head = 6
		}
		// The first frame comes in its header, "ab" and "cdef"; the second
		// whole, with the header of the third.
		cuts := []int{0, head, head + 2, head + 6, 3*head + 8, 3*head + 10}
		want := []string{"", "", "ab", "abcdef", "abcdefgh", "abcdefghij"}
		src := &arrivals{}
		for i, from := range cuts[:len(cuts)-1] {
			src.parts = append(src.parts, b[from:cuts[i+1]])
		}
		src.waits = func() {
			var got []byte
			for _, f := range frames(t, out.Bytes()) {
				got = append(got, f.Payload...)
			}
			if string(got) != want[src.at] {
				t.Errorf("client %t: with %d parts in, %q was handed on, want %q", client, src.at, got, want[src.at])
			}
		}
		w, _ := wireOver(src, client, false)
		p := make([]byte, 64)
		for {
			n, err := w.Read(p)
			out.Write(p[:n])
			if err != nil {
				break
			}
		}
		if src.at != len(src.parts) {
			t.Errorf("client %t: %d of %d parts read", client, src.at, len(src.parts))
		}
	}
}

// TestWirePauses checks that whoever passes a message on learns when it may have
// to wait for another fragment of it: the bytes in hand should go on then.
func TestWirePauses(t *testing.T) {
	for _, tt := range []struct {
		name string
		// behind is what came with the fragment, all but the last cut bytes of
		// it.
		behind []part
		cut    int
		// plain and zipped are whether the sender may pause in a message that
		// is not compressed and in one that is.
		plain, zipped bool
	}{
		{"nothing", nil, 0, true, true},
		{"a byte of the next header", []part{{cont, "", 0}}, -1, true, true},
		{"the next header without its payload", []part{{cont, "bcd", 0}}, 3, true, true},
		{"the next fragment but its last byte", []part{{cont, "bcd", 0}}, 1, true, true},
		{"the next fragment", []part{{cont, "bcd", 0}}, 0, false, true},
		{"the next fragment with a long length", []part{{cont, "bcd", 64}}, 0, false, true},
		{"the next fragment and the last one", []part{{cont, "bcd", 0}, {fin | cont, "e", 0}}, 0, false, true},
		{"the last fragment", []part{{fin | cont, "bcd", 0}}, 0, false, false},
		{"the last fragment but its last byte", []part{{fin | cont, "bcd", 0}}, 1, true, true},
		{"an empty fragment", []part{{cont, "", 0}}, 0, true, true},
		{"empty fragments and another", []part{{cont, "", 0}, {cont, "", 0}, {cont, "b", 0}}, 0, false, true},
		{"empty fragments and the last one", []part{{cont, "", 0}, {cont, "", 0}, {fin | cont, "b", 0}}, 0, false, false},
		{"the end of the message", []part{{fin | cont, "", 0}}, 0, false, false},
		{"a ping", []part{{fin | ping, "now?", 0}}, 0, true, true},
		{"a ping and the next fragment", []part{{fin | ping, "now?", 0}, {cont, "b", 0}}, 0, true, true},
		{"a ping and the last fragment", []part{{fin | ping, "now?", 0}, {fin | cont, "b", 0}}, 0, true, true},
		{"a part of a ping", []part{{fin | ping, "now?", 0}}, 2, true, true},
	} {
		for i := range 4 {
			client, zips := i&1 != 0, i&2 != 0
			first, want := byte(text), tt.plain
			if zips {
				first, want = first|rsv1, tt.zipped
			}
			b := wireBytes(client, tt.behind...)
			if tt.cut < 0 {
				b = b[:1]
			} else {
				b = b[:len(b)-tt.cut]
			}
			w, _ := wireOver(bytes.NewReader(append(wireBytes(client, part{first, "a", 0}), b...)), client, zips)
			p := make([]byte, 64)
			// The header of a frame comes in a read of its own.
			for _, size := range []int{len(wspeer.Encode(first, []byte("a"), client)) - 1, 1} {
				if n, err := w.Read(p); err != nil || n != size {
					t.Fatalf("%s, client %t, compressed %t: Read = %d, %v, want %d bytes", tt.name, client, zips, n, err, size)
				}
			}
			if got := w.pausing.Load(); got != want {
				t.Errorf("with %s behind a fragment, client %t, compressed %t, the sender may pause: %t, want %t", tt.name, client, zips, got, want)
			}
		}
	}
	// What is left of a compressed fragment may decompress to nothing.
	for _, tt := range []struct {
		name          string
		first         byte
		payload       string
		plain, zipped bool
	}{
		{"a part of a fragment", text, "abc", false, true},
		{"a part of the last fragment", fin | text, "abc", false, true},
		{"the whole message", fin | text, "a", false, false},
	} {
		for zips, want := range map[bool]bool{false: tt.plain, true: tt.zipped} {
			first := tt.first
			if zips {
				first |= rsv1
			}
			w, _ := wireOver(bytes.NewReader(wireBytes(false, part{first, tt.payload, 0})[:3]), false, zips)
			if _, err := io.ReadFull(w, make([]byte, 3)); err != nil || w.pausing.Load() != want {
				t.Errorf("behind %s, compressed %t, the sender may pause: %t, %v, want %t", tt.name, zips, w.pausing.Load(), err, want)
			}
		}
	}
}

// TestWireViolations checks every way a peer breaks the protocol, on both
// hops: the code that answers it, that it ends what the wire hands on for good,
// and that the messages before it were handed on.
func TestWireViolations(t *testing.T) {
	type row struct {
		name  string
		bytes func(client bool) []byte
		code  Code
		err   error
	}
	one := func(p part) func(bool) []byte { return func(client bool) []byte { return wireBytes(client, p) } }
	inside := func(p part) func(bool) []byte {
		return func(client bool) []byte { return wireBytes(client, part{text, "a", 0}, p) }
	}
	rows := []row{
		{"a frame masked the wrong way", func(client bool) []byte { return wireBytes(!client, part{fin | text, "a", 0}) }, CodeProtocol, errMasking},
		{"a ping masked the wrong way", func(client bool) []byte { return wireBytes(!client, part{fin | ping, "a", 0}) }, CodeProtocol, errMasking},
		{"a close frame masked the wrong way", func(client bool) []byte {
			return wireBytes(!client, part{fin | closes, string(wspeer.ClosePayload(1000, "")), 0})
		}, CodeProtocol, errMasking},
		{"RSV1 without compression", one(part{fin | rsv1 | text, "a", 0}), CodeProtocol, errReserved},
		{"RSV2", one(part{fin | 0x20 | text, "a", 0}), CodeProtocol, errReserved},
		{"RSV3", one(part{fin | 0x10 | text, "a", 0}), CodeProtocol, errReserved},
		{"RSV2 on a ping", one(part{fin | 0x20 | ping, "", 0}), CodeProtocol, errReserved},
		{"a fragmented ping", one(part{ping, "a", 0}), CodeProtocol, errControl},
		{"a fragmented pong", one(part{pong, "a", 0}), CodeProtocol, errControl},
		{"a fragmented close frame", one(part{closes, "", 0}), CodeProtocol, errControl},
		{"a ping of 126 bytes", one(part{fin | ping, strings.Repeat("a", 126), 0}), CodeProtocol, errControl},
		{"a close frame of 126 bytes", one(part{fin | closes, string(wspeer.ClosePayload(1000, strings.Repeat("a", 124))), 0}), CodeProtocol, errControl},
		{"a short ping with a long length", one(part{fin | ping, "a", 16}), CodeProtocol, errControl},
		{"a continuation of nothing", one(part{fin | cont, "a", 0}), CodeProtocol, errContinuation},
		{"an unfinished continuation of nothing", one(part{cont, "a", 0}), CodeProtocol, errContinuation},
		{"a text inside a message", inside(part{fin | text, "b", 0}), CodeProtocol, errContinuation},
		{"a binary fragment inside a message", inside(part{binry, "b", 0}), CodeProtocol, errContinuation},
		{"a length of more than 63 bits", func(client bool) []byte {
			b := []byte{fin | binry, 127, 0x80, 0, 0, 0, 0, 0, 0, 1}
			if client {
				b[1] |= 0x80
				b = append(b, 1, 2, 3, 4)
			}
			return append(b, 'a')
		}, CodeProtocol, errLength},
		{"a close frame of one byte", one(part{fin | closes, "a", 0}), CodeProtocol, errCloseFrame},
		{"a close frame with 1005", one(part{fin | closes, string(wspeer.ClosePayload(1005, "")), 0}), CodeProtocol, errCloseFrame},
		{"a close frame whose reason is no text", one(part{fin | closes, string(wspeer.ClosePayload(1000, "\xff")), 0}), CodeInvalidData, errCloseFrame},
	}
	for op := byte(3); op < 16; op++ {
		if op < closes || op > pong {
			rows = append(rows, row{fmt.Sprintf("opcode %#x", op), one(part{fin | op, "a", 0}), CodeProtocol, errReserved})
		}
	}
	for _, tt := range rows {
		for _, client := range []bool{false, true} {
			w, pings := wireOver(bytes.NewReader(slices.Concat(wireBytes(client, part{fin | text, "before", 0}), tt.bytes(client), wireBytes(client, part{fin | ping, "after", 0}))), client, false)
			got, err := handed(t, w, 100)
			var p *peerError
			if !errors.As(err, &p) || p.cause != peerBroke || p.close != (Close{Code: tt.code}) || !errors.Is(p.err, tt.err) {
				t.Errorf("%s, client %t: %v answered with %+v, want %v answered with %d", tt.name, client, err, p, tt.err, tt.code)
			}
			if got[0].First != fin|text || string(got[0].Payload) != "before" {
				t.Errorf("%s, client %t: %v was handed on, want the message before it", tt.name, client, got)
			}
			if n, again := w.Read(make([]byte, 100)); n != 0 || again == nil || again.Error() != err.Error() {
				t.Errorf("%s, client %t: the next read = %d, %v, want the violation once more", tt.name, client, n, again)
			}
			if len(*pings) != 0 {
				t.Errorf("%s, client %t: a ping behind it was answered", tt.name, client)
			}
		}
	}
}

// TestWireCompressedBit checks where RSV1 may stand on a hop that agreed on
// permessage-deflate: on the first frame of a message, compressed or not as each
// is.
func TestWireCompressedBit(t *testing.T) {
	w, _ := wireOver(bytes.NewReader(wireBytes(true, part{rsv1 | text, "a", 0}, part{fin | cont, "b", 0}, part{fin | binry, "c", 0})), true, true)
	got, _ := handed(t, w, 1)
	// The bit is the wire's to know: the library agreed on nothing.
	wantFrames(t, joined(t, got), sent(fin|text, "ab"), sent(fin|binry, "c"))
	for name, parts := range map[string][]part{
		"a continuation":  {{text, "a", 0}, {fin | rsv1 | cont, "b", 0}},
		"a ping":          {{fin | rsv1 | ping, "b", 0}},
		"a close frame":   {{fin | rsv1 | closes, "", 0}},
		"with RSV2 on it": {{fin | rsv1 | 0x20 | text, "a", 0}},
	} {
		w, _ := wireOver(bytes.NewReader(wireBytes(true, parts...)), true, true)
		if _, err := handed(t, w, 100); causeOf(err) != peerBroke {
			t.Errorf("RSV1 on %s = %v, want a violation", name, err)
		}
	}
}

// TestWireClose checks a peer's goodbye: what it says ends the wire, and what
// follows it is not read.
func TestWireClose(t *testing.T) {
	for _, tt := range []struct {
		name, payload string
		want          Close
	}{
		{"a code and a reason", string(wspeer.ClosePayload(4001, "done")), Close{Code: 4001, Reason: "done"}},
		{"a code", string(wspeer.ClosePayload(1000, "")), Close{Code: CodeNormal}},
		{"nothing", "", Close{Code: CodeNoStatus}},
	} {
		for _, client := range []bool{false, true} {
			w, pings := wireOver(bytes.NewReader(wireBytes(client, part{fin | text, "a", 0}, part{fin | closes, tt.payload, 0}, part{fin | ping, "late", 0})), client, false)
			got, err := handed(t, w, 100)
			var p *peerError
			if !errors.As(err, &p) || p.cause != peerClosed || p.close != tt.want {
				t.Errorf("a close with %s, client %t = %v, want %+v", tt.name, client, err, tt.want)
			}
			wantFrames(t, got, sent(fin|text, "a"))
			if len(*pings) != 0 {
				t.Errorf("a close with %s, client %t: a ping behind it was answered", tt.name, client)
			}
		}
	}
}

// TestWireGone checks a connection that ends anywhere, between two frames or
// inside one: the peer is gone, and nobody who reads a message takes that for
// its end.
func TestWireGone(t *testing.T) {
	b := wireBytes(true, part{text, "ab", 0}, part{fin | ping, "x", 0}, part{fin | cont, strings.Repeat("c", 200), 0}, part{fin | closes, string(wspeer.ClosePayload(1000, "")), 0})
	for cut := range b {
		w, _ := wireOver(bytes.NewReader(b[:cut]), true, false)
		got, err := handed(t, w, 100)
		if causeOf(err) != peerGone || errors.Is(err, io.EOF) || !fromHop(err) {
			t.Errorf("cut at %d of %d: %v, want a peer that is gone", cut, len(b), err)
		}
		if !w.over {
			t.Errorf("cut at %d of %d: the wire waits for more", cut, len(b))
		}
		joined(t, got)
	}
}

// TestWireGate checks a session that goes away: a message in hand is handed on
// to its end, and one that has not begun stays unread.
func TestWireGate(t *testing.T) {
	src := &arrivals{parts: [][]byte{
		wireBytes(true, part{text, "a", 0}),
		wireBytes(true, part{cont, "b", 0}, part{fin | cont, "c", 0}, part{fin | text, "next", 0}, part{fin | closes, string(wspeer.ClosePayload(1000, "")), 0}),
	}}
	w, _ := wireOver(src, true, false)
	src.waits = func() {
		if src.at == 1 {
			w.gate.close()
		}
	}
	got, err := handed(t, w, 100)
	if !errors.Is(err, errClosing) || !fromHop(err) {
		t.Errorf("the message after the gate shut = %v, want errClosing", err)
	}
	wantFrames(t, joined(t, got), sent(fin|text, "abc"))
	if n := w.gate.inHand; n != 1 {
		t.Errorf("%d messages in hand before the reader let go of its message, want 1", n)
	}
	w.done()
	w.done()
	if n := w.gate.inHand; n != 0 {
		t.Errorf("%d messages in hand, want none", n)
	}
	// The peer's goodbye is still there for a hop that closes.
	w.drain(false)
	if !w.over {
		t.Error("the peer's close frame was not found")
	}
}

// TestWireDrain checks what a hop that closes reads: everything up to the
// peer's close frame, whatever it is, and for an Upstream up to the end of the
// connection.
func TestWireDrain(t *testing.T) {
	bye := part{fin | closes, string(wspeer.ClosePayload(1000, "")), 0}
	for _, tt := range []struct {
		name  string
		bytes []byte
		// read is how many bytes a reader gets before the hop closes.
		read int
		eof  bool
		// left is what stays unread.
		left string
	}{
		{"the close frame", wireBytes(true, bye), 0, false, ""},
		{"messages before it", wireBytes(true, part{fin | text, "a", 0}, part{fin | ping, "p", 0}, part{binry, string(noise(3, 70_000)), 0}, bye), 0, false, ""},
		{"the rest of a frame", wireBytes(true, part{fin | text, "abcdef", 0}, bye), 8, false, ""},
		{"frames that break the protocol", wireBytes(true, part{fin | 0x70 | 3, "a", 0}, part{closes ^ 0x01, "b", 0}, bye), 0, false, ""},
		{"what follows a close frame", append(wireBytes(true, bye), "later"...), 0, false, "later"},
		{"the end of the connection", append(wireBytes(true, bye), "later"...), 0, true, ""},
		{"no close frame", wireBytes(true, part{fin | text, "a", 0}), 0, false, ""},
		{"a length without a meaning", append([]byte{fin | binry, 0xff, 0xff, 0, 0, 0, 0, 0, 0, 0, 1, 2, 3, 4}, wireBytes(true, bye)...), 0, false, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			src := &pieces{b: tt.bytes, n: 1 << 20}
			w, pings := wireOver(src, true, false)
			for n := 0; n < tt.read; {
				k, err := w.Read(make([]byte, tt.read-n))
				if err != nil {
					t.Fatal(err)
				}
				n += k
			}
			w.drain(tt.eof)
			left := make([]byte, w.src.Buffered())
			_, _ = io.ReadFull(w.src, left)
			if string(left)+string(src.b) != tt.left {
				t.Errorf("%q was left unread, want %q", string(left)+string(src.b), tt.left)
			}
			if got := w.bytes.Load(); got != int64(len(tt.bytes)-len(tt.left)) {
				t.Errorf("%d bytes counted, want %d", got, len(tt.bytes)-len(tt.left))
			}
			if len(*pings) != 0 {
				t.Error("a ping was answered on a hop that closes")
			}
		})
	}
}

// TestWireDrainTakesOver checks a hop that closes while its reader waits for
// the peer: the reader leaves with the next bytes, which it leaves alone.
func TestWireDrainTakesOver(t *testing.T) {
	near, far := net.Pipe()
	defer func() { _ = near.Close() }()
	defer func() { _ = far.Close() }()
	w, _ := wireOver(near, false, false)
	read, drained := make(chan error, 1), make(chan struct{})
	waiting := make(chan struct{})
	go func() {
		close(waiting)
		_, err := w.Read(make([]byte, 100))
		read <- err
	}()
	<-waiting
	go func() {
		defer close(drained)
		w.drain(false)
	}()
	if _, err := far.Write(wspeer.Encode(fin|text, []byte("late"), false)); err != nil {
		t.Fatal(err)
	}
	if _, err := far.Write(wspeer.Encode(fin|closes, wspeer.ClosePayload(1000, ""), false)); err != nil {
		t.Fatal(err)
	}
	await(t, drained, "end of the drain")
	// The reader may have taken the message before the hop closed.
	if err := await(t, read, "end of the read"); err != nil && !errors.Is(err, errClosing) {
		t.Errorf("the reader ended with %v, want errClosing", err)
	}
	if n, err := w.Read(make([]byte, 100)); n != 0 || err == nil {
		t.Errorf("a read of a hop that closed = %d, %v", n, err)
	}
}

// TestWireAllocatesNothing checks that the frames of a session cost no memory
// each.
func TestWireAllocatesNothing(t *testing.T) {
	const rounds = 200
	one := wireBytes(true, part{text, "abc", 0}, part{fin | ping, "p", 0}, part{fin | cont, "def", 0})
	w, _ := wireOver(bytes.NewReader(bytes.Repeat(one, 2*rounds)), true, false)
	w.pong = func([]byte) {}
	p := make([]byte, 64)
	allocs := testing.AllocsPerRun(rounds, func() {
		for w.done(); ; {
			if _, err := w.Read(p); err != nil {
				t.Fatal(err)
			}
			if !w.open && w.chunk == 0 && len(w.head) == 0 {
				return
			}
		}
	})
	if allocs != 0 {
		t.Errorf("a message costs %v allocations", allocs)
	}
}
