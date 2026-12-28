// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"slices"
	"testing"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket/handshake"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
)

// heard is what comes of the bytes a peer sends.
type heard struct {
	// messages are those that came whole, each as one frame, and part what came
	// of one that did not.
	messages []frame
	part     []byte
	// pings are the payloads of the pings answered.
	pings []string
	// cause and close say how the hop ended.
	cause peerCause
	close Close
}

// listen reads b, all that a peer sends, the simple way: with every byte at
// hand, and each message checked from its start with each of its frames. A
// patient reader checks a compressed message once it is whole only. Between the
// two lies what a decompressor does, which gives out what it has when a block
// ends: that a text is none shows then, and pings are answered until it does.
func listen(b []byte, client, deflate, patient bool) heard {
	var (
		h heard
		// open is the first byte of the message that began and is not whole,
		// 0 for none, and payload what came of it.
		open    byte
		payload []byte
	)
	end := func(cause peerCause, c Close) heard {
		h.cause, h.close = cause, c
		return h
	}
	broke := func(code Code) heard { return end(peerBroke, Close{Code: code}) }
	for {
		if len(b) < 2 {
			return end(peerGone, Close{})
		}
		first, op, control := b[0], b[0]&wspeer.Opcode, b[0]&0x08 != 0
		n, size := uint64(b[1]&0x7f), 2
		switch {
		case first&0x30 != 0, (b[1]&0x80 != 0) != client,
			first&rsv1 != 0 && (!deflate || op != text && op != binry),
			control && (op > pong || first&fin == 0 || n > 125),
			!control && (op > binry || (op == cont) != (open != 0)):
			return broke(1002)
		case n == 126:
			size += 2
		case n == 127:
			size += 8
		}
		var key [4]byte
		if client {
			size += len(key)
		}
		if len(b) < size {
			return end(peerGone, Close{})
		}
		switch n {
		case 126:
			n = uint64(binary.BigEndian.Uint16(b[2:]))
		case 127:
			n = binary.BigEndian.Uint64(b[2:])
		}
		if n>>63 != 0 {
			return broke(1002)
		}
		if client {
			copy(key[:], b[size-len(key):])
		}
		b = b[size:]
		came := bytes.Clone(b[:min(n, uint64(len(b)))])
		whole := uint64(len(came)) == n
		b = b[len(came):]
		for i := range came {
			came[i] ^= key[i%len(key)]
		}
		if control {
			switch {
			case !whole:
				return end(peerGone, Close{})
			case op == ping:
				h.pings = append(h.pings, string(came))
			case op == closes:
				c, bad := readClose(came)
				if bad != 0 {
					return broke(bad)
				}
				return end(peerClosed, c)
			}
			continue
		}
		if open == 0 {
			open, payload = first, nil
		}
		payload = append(payload, came...)
		last := first&fin != 0 && whole
		msg, ok, early := payload, true, false
		if open&rsv1 != 0 {
			msg, ok = unpacked(payload, last)
			early = patient && !last
		}
		if open&wspeer.Opcode == text {
			ok = ok && beginsText(msg, last)
		}
		ok = ok || early
		h.part = msg
		switch {
		case !ok:
			return broke(1007)
		case !whole:
			return end(peerGone, Close{})
		case last:
			h.messages = append(h.messages, frame{First: fin | open&wspeer.Opcode, Payload: msg})
			open, h.part = 0, nil
		}
	}
}

// unpacked returns what payload, all of that of a compressed message or its
// beginning, holds of the message, and false when no message begins with it.
func unpacked(payload []byte, whole bool) (msg []byte, ok bool) {
	if len(payload) == 0 {
		return nil, true
	}
	tail := ""
	if whole {
		tail = inflateTail
	}
	r := bytes.NewReader(append(bytes.Clone(payload), tail...))
	for {
		part, err := io.ReadAll(flate.NewReader(r))
		msg = append(msg, part...)
		switch {
		case errors.Is(err, io.ErrUnexpectedEOF) && !whole:
			return msg, true
		case err != nil:
			return msg, false
		case r.Len() <= len(tail):
			return msg, true
		}
		// Another block follows the last one.
	}
}

// beginsText reports whether p is UTF-8, or, unless it is whole, the beginning
// of some.
func beginsText(p []byte, whole bool) bool {
	ends := []string{""}
	if !whole {
		// One of these ends a character that is cut anywhere.
		ends = append(ends, "\x80", "\x90", "\xa0", "\x80\x80", "\x90\x80", "\xa0\x80", "\x80\x80\x80", "\x90\x80\x80")
	}
	return slices.ContainsFunc(ends, func(end string) bool { return utf8.Valid(append(slices.Clip(p), end...)) })
}

// fixed is a connection on which src arrives and that takes whatever is written.
type fixed struct {
	net.Conn
	src io.Reader
}

// Read implements net.Conn.
func (f *fixed) Read(p []byte) (int, error) { return f.src.Read(p) }

// Write implements net.Conn.
func (*fixed) Write(p []byte) (int, error) { return len(p), nil }

// Close implements net.Conn.
func (*fixed) Close() error { return nil }

// hear returns what the hop c hears until it ends.
func hear(t *testing.T, c *Conn) heard {
	t.Helper()
	var h heard
	c.in.pong = func(p []byte) { h.pings = append(h.pings, string(p)) }
	for {
		m, err := c.Next(t.Context())
		if err == nil {
			first := byte(fin | binry)
			if m.Text {
				first = fin | text
			}
			if h.part, err = io.ReadAll(m); err == nil {
				h.messages, h.part = append(h.messages, frame{First: first, Payload: h.part}), nil
				continue
			}
		}
		var end *peerError
		if !errors.As(err, &end) {
			t.Fatalf("the hop ended with %v, which is nothing its peer did", err)
		}
		h.cause, h.close = end.cause, end.close
		return h
	}
}

// FuzzMessages: however reads cut the bytes of a peer, a hop hears the messages
// a reference reader finds in them and what came of the last, answers the
// pings, ends as that one does, and counts every byte.
func FuzzMessages(f *testing.F) {
	hello := "\xf2\x48\xcd\xc9\xc9\x07\x00"
	for _, parts := range [][]part{
		{{fin | text, "hello", 0}, {fin | binry, "", 0}, {fin | ping, "1", 0}},
		{{text, "gr", 0}, {fin | ping, "1", 0}, {cont, "\xc3", 0}, {fin | pong, "", 0}, {fin | cont, "\xbc\xc3\x9fe", 0}, {fin | closes, "\x03\xe8bye", 0}},
		{{fin | text, "a", 16}, {fin | binry, "b", 64}, {fin | binry, string(noise(9, 200)), 0}, {fin | closes, "", 0}, {fin | text, "late", 0}},
		{{fin | rsv1 | text, hello, 0}, {rsv1 | binry, hello[:3], 0}, {fin | ping, "2", 0}, {fin | cont, hello[3:], 0}, {fin | rsv1 | text, "", 0}},
		{{fin | rsv1 | text, "\xf3\x48\xcd\xc9\xc9\x07\x00" + hello, 0}, {rsv1 | text, "\xf3\x48\xcd\xc9\xc9\x07\x00", 0}, {fin | cont, "", 0}},
		{{fin | rsv1 | binry, "\xf2\x48\x05\x00\x00\x00\xff\xff\xca\xc9\xc9\x07\x00", 0}, {fin | rsv1 | binry, "\xff\xff\xff\xff", 0}},
		{{rsv1 | text, "\x00\x02\x00\xfd\xffa\xff", 0}, {fin | ping, "3", 0}, {fin | cont, "\x00", 0}},
		{{fin | rsv1 | binry, hello[:3], 0}},
		{{fin | text, "\xed\xa0\x80", 0}},
		{{text, "\xf0\x9f", 0}, {fin | ping, "4", 0}, {fin | cont, "", 0}},
		{{fin | closes, "\x03", 0}},
		{{fin | closes, "\x03\xed", 0}},
		{{fin | closes, "\x0f\xa0\xff", 0}},
		{{fin | cont, "a", 0}},
		{{binry, "a", 0}, {fin | text, "b", 0}},
		{{ping, "", 0}},
		{{fin | ping, string(noise(9, 126)), 0}},
		{{fin | 0x20 | text, "", 0}},
		{{fin | 0x3, "", 0}},
	} {
		for _, client := range []bool{false, true} {
			b := wireBytes(client, parts...)
			f.Add(b, client, true, byte(0))
			f.Add(b, client, false, byte(6))
			f.Add(b[:len(b)-1], client, true, byte(255))
		}
	}
	f.Add([]byte{fin | binry, 127, 0x80, 0, 0, 0, 0, 0, 0, 0, 'a'}, false, false, byte(3))
	f.Add([]byte{fin | binry, 127, 0x7f, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 'a'}, false, true, byte(3))

	e := NewEngine(clocktest.New(epoch()))
	f.Fuzz(func(t *testing.T, b []byte, client, deflate bool, cut byte) {
		if len(b) > kib {
			t.Skip("the reference reads each message once for each of its frames")
		}
		s, near := pipeSettings(), &fixed{src: &pieces{b: b, n: int(cut) + 1}}
		s.Compression = deflate
		var c *Conn
		if client {
			c = clientHopOver(t, e, s, near)
		} else {
			window := 0
			if deflate {
				window = handshake.MaxWindow
			}
			c = upstreamHopOver(t, e, s, window, near)
		}
		defer c.Dismiss()

		got, want, late := hear(t, c), listen(b, client, deflate, false), listen(b, client, deflate, true)
		wantFrames(t, got.messages, want.messages...)
		if got.cause != want.cause || got.close != want.close {
			t.Errorf("the hop ended with %d %v, want %d %v", got.cause, got.close, want.cause, want.close)
		}
		if n := len(got.pings); n < len(want.pings) || n > len(late.pings) || !slices.Equal(got.pings, late.pings[:n]) {
			t.Errorf("pings %q answered, want %q and at most %q", got.pings, want.pings, late.pings)
		}
		// Of a message that is not what it says, a reader gets some of what is
		// good.
		if !bytes.HasPrefix(want.part, got.part) || got.close.Code != CodeInvalidData && len(got.part) != len(want.part) {
			t.Errorf("%q came of the last message, want %q", got.part, want.part)
		}
		c.in.drain(true)
		if n := c.in.bytes.Load(); n != int64(len(b)) {
			t.Errorf("%d bytes counted, want %d", n, len(b))
		}
	})
}
