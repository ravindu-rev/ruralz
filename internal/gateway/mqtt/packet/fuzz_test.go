// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package packet

import (
	"bytes"
	"errors"
	"io"
	"reflect"
	"slices"
	"testing"
	"testing/iotest"

	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// heard is what a Reader makes of all that comes on a connection: the packets, how many bytes
// each of them took, and why there are no more. The payload of a PUBLISH is nil where the
// caller had no memory for it.
type heard struct {
	packets []Packet
	sizes   []int
	err     error
}

// hear reads all that src brings, of a client from its CONNECT on, and of a server of version v.
// It has memory for payloads of up to granted bytes.
func hear(src io.Reader, from Side, v Version, l Limits, granted int) (h heard) {
	count := &counter{src: src}
	r := NewReader(count, from, l)
	// next is where the next packet begins, once what is unread of this one is dropped.
	next := func() int { return count.n - (r.w - r.r) + r.Unread() }
	if from == Client {
		c, err := r.Connect()
		if err != nil {
			h.err = err
			return h
		}
		h.packets, h.sizes = append(h.packets, c), append(h.sizes, next())
	} else {
		r.SetVersion(v)
	}
	for {
		start := next()
		p, err := r.Next()
		if err != nil {
			h.err = err
			return h
		}
		h.packets, h.sizes = append(h.packets, p), append(h.sizes, next()-start)
		if m, ok := p.(*Publish); ok && r.Unread() <= granted {
			m.Payload = make([]byte, r.Unread())
			if err := r.ReadPayload(m.Payload); err != nil {
				h.err = err
				return h
			}
		}
	}
}

// counter counts the bytes that src brings.
type counter struct {
	src io.Reader
	n   int
}

func (c *counter) Read(b []byte) (int, error) {
	n, err := c.src.Read(b)
	c.n += n
	return n, err
}

// FuzzPackets has a Reader take whatever bytes come as the packets of a client or of a server.
// None of them panics or takes more memory than its bytes, and it does not matter in which parts
// they come. A packet that a Reader takes can be written, in no more bytes than it had, and reads
// back as the same.
func FuzzPackets(f *testing.F) {
	connect := connects(V5, 2, field("a"))
	for _, g := range goldens() {
		b := raw(f, g.bytes...)
		switch {
		case g.from == Server:
			f.Add(b, true, g.v == V5)
		case g.p.Type() == TypeConnect:
			f.Add(b, false, false)
		case g.v == V5:
			f.Add(slices.Concat(connect, b, raw(f, "c0 00")), false, false)
		default:
			f.Add(slices.Concat(connects(V311, 2, field("a")), b, raw(f, "c0 00")), false, false)
		}
	}
	f.Add(slices.Concat(connect, raw(f, "30 ffffff7f 0001 61")), false, false)
	f.Add(slices.Concat(connect, sized(0x30, field("a"), make([]byte, 100)), raw(f, "e0 00")), false, false)
	f.Fuzz(func(t *testing.T, b []byte, server, five bool) {
		from, v := Client, V311
		if server {
			from = Server
		}
		if five {
			v = V5
		}
		// Limits that an input meets, one of which is above all that the caller has memory for.
		const granted = 64
		limits := Limits{Packet: 512, Head: 256}
		var h heard
		took := allocs.Bytes(func() { h = hear(bytes.NewReader(b), from, v, limits, granted) })
		if most := uint64(2*bufferSize + 2*kib + 128*len(b)); took > most {
			t.Errorf("%d bytes took %d bytes of memory, want at most %d", len(b), took, most)
		}
		var refused *Error
		switch {
		case errors.Is(h.err, io.EOF), errors.Is(h.err, io.ErrUnexpectedEOF):
		case !errors.As(h.err, &refused):
			t.Fatalf("the packets end with %v", h.err)
		case refused.Problem == "":
			t.Errorf("a packet was refused without a reason: %+v", refused)
		default:
			switch refused.Code {
			case MalformedPacket, ProtocolError, UnsupportedProtocolVersion, TopicAliasInvalid, PacketTooLarge:
			default:
				t.Errorf("a packet was refused with %v", refused)
			}
		}
		if parts := hear(iotest.OneByteReader(bytes.NewReader(b)), from, v, limits, granted); !reflect.DeepEqual(parts, h) {
			t.Errorf("byte by byte the packets are\n%+v, want\n%+v", parts, h)
		}
		for i, p := range h.packets {
			at := v
			if c, ok := h.packets[0].(*Connect); ok {
				at = c.Version
			}
			m, isMessage := p.(*Publish)
			if isMessage && m.Payload == nil {
				continue
			}
			again, err := p.Append(nil, at)
			if err != nil {
				t.Errorf("a packet that was read cannot be written: %v\n%+v", err, p)
				continue
			}
			if len(again) > h.sizes[i] {
				t.Errorf("a packet of %d bytes was written in %d\n%+v", h.sizes[i], len(again), p)
			}
			if p.Type() == TypeConnect {
				at = 0
			}
			if back, err := readOne(again, at, from, limits); err != nil || !reflect.DeepEqual(back, p) {
				t.Errorf("a packet reads back as\n%+v with %v, want\n%+v", back, err, p)
			}
		}
	})
}
