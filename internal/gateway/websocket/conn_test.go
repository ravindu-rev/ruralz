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
	"testing"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
)

// hops runs f on both hops, with the peer of each.
func hops(t *testing.T, s Settings, f func(t *testing.T, c *Conn, p peer)) {
	t.Helper()
	window := 0
	if s.Compression {
		window = 15
	}
	t.Run("client", func(t *testing.T) {
		c, p := clientHop(t, NewEngine(clocktest.New(epoch())), s)
		f(t, c, p)
	})
	t.Run("Upstream", func(t *testing.T) {
		c, p := upstreamHop(t, NewEngine(clocktest.New(epoch())), s, window)
		f(t, c, p)
	})
}

// TestConnReads checks the messages of a peer as Next returns them, those of
// which the reader left a part or all of it included, and that the hop answers
// pings meanwhile.
func TestConnReads(t *testing.T) {
	hops(t, pipeSettings(), func(t *testing.T, c *Conn, p peer) {
		over := make(chan struct{})
		go func() {
			defer close(over)
			p.Send(fin|text, "whole")
			p.Send(fin|binry, "left alone")
			p.Send(text, "left ")
			p.Send(cont, "in ")
			p.Send(fin|cont, "part")
			p.Send(fin|binry, "")
			p.Send(fin|ping, "are you there")
			p.Want(fin|pong, "are you there")
			p.Send(fin|text, "last")
			p.Write(wspeer.Encode(fin|closes, wspeer.ClosePayload(4001, "bye"), p.Client()))
		}()
		next := func() *Message {
			t.Helper()
			m, err := c.Next(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			return m
		}
		all := func(m *Message, isText bool, want string) {
			t.Helper()
			b, err := io.ReadAll(m)
			if err != nil || string(b) != want || m.Text != isText {
				t.Errorf("the message = %q of text %t, %v, want %q", b, m.Text, err, want)
			}
			if n, err := m.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
				t.Errorf("a read behind the message = %d, %v", n, err)
			}
		}
		all(next(), true, "whole")
		next()
		if n, err := io.ReadFull(next(), make([]byte, 3)); n != 3 || err != nil {
			t.Fatalf("a part of a message = %d, %v", n, err)
		}
		all(next(), false, "")
		all(next(), true, "last")
		for range 2 {
			var peer *peerError
			if m, err := c.Next(t.Context()); m != nil || !errors.As(err, &peer) || peer.cause != peerClosed || peer.close != (Close{Code: 4001, Reason: "bye"}) {
				t.Errorf("Next of a peer that closed = %v, %v", m, err)
			}
		}
		await(t, over, "end of the peer")
	})
}

// TestConnContext checks that a context does not end a read: only the peer does,
// and the end of the session, so nothing cuts a connection whose close frame is
// still to come.
func TestConnContext(t *testing.T) {
	hops(t, pipeSettings(), func(t *testing.T, c *Conn, p peer) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		p.Feed(wspeer.Encode(fin|text, []byte("late"), p.Client()))
		if _, err := c.Next(ctx); err != nil {
			t.Errorf("Next with a context that ended = %v", err)
		}
	})
}

// TestConnText checks that a text message is held to UTF-8 as it is read: the
// first byte that cannot be ends it, before the rest came, and so does an end
// inside a character. A binary message carries anything.
func TestConnText(t *testing.T) {
	invalid := func(err error) bool {
		var p *peerError
		return errors.As(err, &p) && p.cause == peerBroke && p.close == (Close{Code: CodeInvalidData}) && errors.Is(p.err, errText)
	}
	for _, tt := range []struct {
		name  string
		parts []part
		bad   bool
	}{
		{"a character across fragments", []part{{text, "\xce", 0}, {fin | cont, "\xba", 0}}, false},
		{"binary", []part{{fin | binry, "\xff\xfe", 0}}, false},
		{"no UTF-8", []part{{fin | text, "\xff", 0}}, true},
		{"no UTF-8 in a message that goes on", []part{{text, "ok", 0}, {cont, "\xed\xa0", 0}}, true},
		{"an end inside a character", []part{{fin | text, "a\xe2\x82", 0}}, true},
		{"an end inside a character, in a fragment of its own", []part{{text, "\xe2\x82", 0}, {fin | cont, "", 0}}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			hops(t, pipeSettings(), func(t *testing.T, c *Conn, p peer) {
				p.Feed(wireBytes(p.Client(), tt.parts...))
				m, err := c.Next(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				_, err = io.ReadAll(m)
				if tt.bad != invalid(err) || !tt.bad && err != nil {
					t.Errorf("the message = %v, want it to be bad: %t", err, tt.bad)
				}
				if !tt.bad {
					return
				}
				if _, again := c.Next(t.Context()); !invalid(again) {
					t.Errorf("Next behind it = %v, want the violation", again)
				}
			})
		})
	}
}

// TestConnReadsCompressed checks compressed messages: read as what they were,
// held to UTF-8 once decompressed, and ending the hop with 1007 when they do not
// decompress. A message without compression passes on the same hop.
func TestConnReadsCompressed(t *testing.T) {
	long := strings.Repeat("compress me ", 1000)
	s := pipeSettings()
	s.Compression = true
	for _, tt := range []struct {
		name  string
		parts []part
		want  string
		err   error
	}{
		{"one frame", []part{{fin | rsv1 | text, string(deflated(t, []byte(long))), 0}}, long, nil},
		{"fragments", []part{{rsv1 | binry, string(deflated(t, []byte(long))[:9]), 0}, {cont, "", 0}, {fin | cont, string(deflated(t, []byte(long))[9:]), 0}}, long, nil},
		{"not compressed", []part{{fin | text, "as it is", 0}}, "as it is", nil},
		{"empty", []part{{fin | rsv1 | text, "\x00", 0}}, "", nil},
		{"no text once decompressed", []part{{fin | rsv1 | text, string(deflated(t, []byte("a\xffb"))), 0}}, "", errText},
		{"cut short", []part{{fin | rsv1 | text, string(deflated(t, []byte(long))[:20]), 0}}, "", errDeflate},
		{"no DEFLATE", []part{{fin | rsv1 | binry, "\xff\xff\xff\xff\xff", 0}}, "", errDeflate},
	} {
		t.Run(tt.name, func(t *testing.T) {
			hops(t, s, func(t *testing.T, c *Conn, p peer) {
				p.Feed(wireBytes(p.Client(), tt.parts...))
				m, err := c.Next(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				b, err := io.ReadAll(m)
				if tt.err == nil {
					if err != nil || string(b) != tt.want {
						t.Errorf("%d bytes, %v, want %d", len(b), err, len(tt.want))
					}
					return
				}
				var peer *peerError
				if !errors.As(err, &peer) || peer.cause != peerBroke || peer.close.Code != CodeInvalidData || !errors.Is(peer.err, tt.err) {
					t.Errorf("the message = %v, want 1007 for %v", err, tt.err)
				}
			})
		})
	}
}

// TestConnWrites checks what a peer gets of the messages the Node writes: whole,
// in frames of 32 KiB at most, compressed where the hop agreed on it, and the
// caller's bytes left as they are.
func TestConnWrites(t *testing.T) {
	for _, compression := range []bool{false, true} {
		s := pipeSettings()
		s.Compression = compression
		for _, tt := range []struct {
			size   int
			frames int
		}{{0, 1}, {1, 1}, {pieceSize, 1}, {pieceSize + 1, 2}, {3*pieceSize - 1, 3}, {3 * pieceSize, 3}} {
			hops(t, s, func(t *testing.T, c *Conn, p peer) {
				b := noise(8, tt.size)
				if compression {
					b = bytes.Repeat([]byte("abcdefg "), tt.size/8+1)[:tt.size]
				}
				before := bytes.Clone(b)
				wrote := make(chan error, 1)
				go func() { wrote <- c.Write(t.Context(), false, b) }()
				f := p.Next()
				zipped := f.First&rsv1 != 0
				payload, n := f.Payload, 1
				for f.First&fin == 0 {
					f = p.Next()
					payload = append(payload, f.Payload...)
					n++
				}
				if zipped != (compression && tt.size >= minDeflate) {
					t.Errorf("%d bytes go out compressed: %t", tt.size, zipped)
				}
				if zipped {
					payload = inflated(t, payload)
				}
				if !bytes.Equal(payload, before) || n != tt.frames {
					t.Errorf("%d bytes arrive as %d in %d frames, want %d frames", tt.size, len(payload), n, tt.frames)
				}
				if err := await(t, wrote, "end of the write"); err != nil || !bytes.Equal(b, before) {
					t.Errorf("Write = %v, and left the bytes as they were: %t", err, bytes.Equal(b, before))
				}
			})
		}
	}
}

// TestConnWritesParts checks that a message whose parts lie in different places
// is one message, in as few frames as one that lies in one place, and that the
// caller's list of parts is left as it is.
func TestConnWritesParts(t *testing.T) {
	for _, tt := range []struct {
		name   string
		parts  []int
		frames int
	}{
		{"none", nil, 1},
		{"empty ones", []int{0, 0}, 1},
		{"short ones", []int{10, 0, 20, 1}, 1},
		{"a full frame and nothing", []int{10, pieceSize - 10, 0}, 1},
		{"a full frame and one byte", []int{10, pieceSize - 10, 0, 1}, 2},
		{"a long one between short ones", []int{17, 2 * pieceSize, 1}, 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			hops(t, pipeSettings(), func(t *testing.T, c *Conn, p peer) {
				var parts [][]byte
				var whole []byte
				for i, n := range tt.parts {
					parts = append(parts, noise(i+1, n))
					whole = append(whole, parts[i]...)
				}
				before := slices.Clone(parts)
				wrote := make(chan error, 1)
				go func() { wrote <- c.WriteParts(t.Context(), true, parts...) }()
				f := p.Next()
				payload, n := f.Payload, 1
				for f.First&fin == 0 {
					f = p.Next()
					payload = append(payload, f.Payload...)
					n++
				}
				if err := await(t, wrote, "end of the write"); err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(payload, whole) || n != tt.frames {
					t.Errorf("%d bytes arrive as %d in %d frames, want %d frames", len(whole), len(payload), n, tt.frames)
				}
				if !slices.EqualFunc(parts, before, bytes.Equal) {
					t.Error("the list of parts has changed")
				}
			})
		})
	}
}

// TestConnTraffic checks the bytes of a hop, those of the frames' headers
// included, in both directions: also those of a frame that came with the last
// message and that nobody took any more.
func TestConnTraffic(t *testing.T) {
	hops(t, pipeSettings(), func(t *testing.T, c *Conn, p peer) {
		first := wireBytes(p.Client(), part{fin | text, "hello", 0}, part{fin | ping, "p", 0})
		second := wireBytes(p.Client(), part{fin | binry, "x", 0}, part{fin | ping, "late", 0})
		wrote := make(chan struct{})
		go func() {
			defer close(wrote)
			p.Write(first)
			p.Want(fin|pong, "p")
			p.Write(second)
			p.Want(fin|text, "answer")
		}()
		for range 2 {
			m, err := c.Next(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.ReadAll(m); err != nil {
				t.Fatal(err)
			}
		}
		if err := c.Write(t.Context(), true, []byte("answer")); err != nil {
			t.Fatal(err)
		}
		await(t, wrote, "end of the peer")
		out := len(wspeer.Encode(fin|pong, []byte("p"), !p.Client())) + len(wspeer.Encode(fin|text, []byte("answer"), !p.Client()))
		if read, written := c.Traffic(); read != int64(len(first)+len(second)) || written != int64(out) {
			t.Errorf("%d bytes read and %d written, want %d and %d", read, written, len(first)+len(second), out)
		}
	})
}

// TestFeedOnlyReads checks that the library neither writes to a connection nor
// closes it.
func TestFeedOnlyReads(t *testing.T) {
	c, _ := clientHop(t, NewEngine(clocktest.New(epoch())), pipeSettings())
	f := &feed{wire: &c.in}
	if n, err := f.Write([]byte("x")); n != 0 || !errors.Is(err, errFraming) {
		t.Errorf("Write = %d, %v", n, err)
	}
	if err := f.Close(); err != nil {
		t.Errorf("Close = %v", err)
	}
}
