// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package packet

import (
	"bytes"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// source is a connection that brings one of its parts with each Read, and err behind them.
type source struct {
	parts [][]byte
	err   error
}

func (s *source) Read(b []byte) (int, error) {
	if len(s.parts) == 0 {
		return 0, s.err
	}
	n := copy(b, s.parts[0])
	if s.parts[0] = s.parts[0][n:]; len(s.parts[0]) == 0 {
		s.parts = s.parts[1:]
	}
	return n, nil
}

// errRead is what a connection returns when a test does not want it read.
var errRead = errors.New("read more than it had to")

// only returns a connection that brings b and may not be read any further.
func only(b []byte) *source { return &source{parts: [][]byte{b}, err: errRead} }

// message returns a PUBLISH of 3.1.1 of size bytes in all, whose topic is "t".
func message(t *testing.T, size int) []byte {
	t.Helper()
	for header := 2; header <= headerRoom; header++ {
		if b := sized(0x30, field("t"), make([]byte, size-header-3)); len(b) == size {
			return b
		}
	}
	t.Fatalf("there is no message of %d bytes", size)
	return nil
}

// TestPacketLimit: a packet above the most bytes that one may have is refused with 0x95 by its
// length, and nothing of it is read. The fixed header counts, whatever its length.
func TestPacketLimit(t *testing.T) {
	for _, size := range []int{5, 128, 129, 131, 1000, 16386, 16388, 2097155, 2097157} {
		whole := message(t, size)
		r := NewReader(bytes.NewReader(whole), Client, Limits{Packet: size, Head: size})
		r.SetVersion(V311)
		if _, err := r.Next(); err != nil {
			t.Errorf("a packet of %d bytes where that many are allowed: %v", size, err)
		} else if _, err := r.Next(); !errors.Is(err, io.EOF) {
			t.Errorf("behind a packet of %d bytes: %v", size, err)
		}

		header := len(whole) - len(bytes.TrimLeft(whole[1:], "\x80\x81\x82\xff")) + 1
		r = NewReader(only(whole[:header]), Client, Limits{Packet: size - 1, Head: size})
		r.SetVersion(V311)
		_, err := r.Next()
		wantCode(t, err, PacketTooLarge)
		if r.Unread() != 0 {
			t.Errorf("%d bytes of a payload that was refused are to be read", r.Unread())
		}
	}
	// Every type has the same limit.
	b := sized(0x82, []byte{0, 1, 0}, field("abcdef"), []byte{0})
	r := NewReader(only(b[:2]), Client, Limits{Packet: len(b) - 1, Head: MaxSize})
	r.SetVersion(V5)
	_, err := r.Next()
	wantCode(t, err, PacketTooLarge)
}

// TestHeadLimit: what a Reader holds of a packet of its own accord has a limit too. A payload
// does not count, which the caller asks for.
func TestHeadLimit(t *testing.T) {
	properties := func(n int) Properties { return text(ContentType, strings.Repeat("a", n-3)) }
	tests := []struct {
		name string
		p    Packet
		v    Version
		// head is how much of the packet a Reader has to hold, and read how many of its bytes
		// say so.
		head, read int
	}{
		{"SUBSCRIBE", &Subscribe{ID: 1, Filters: subscriptions(0, "abc")}, V311, 10, 2},
		{"DISCONNECT", &Disconnect{Properties: text(ReasonString, "abc")}, V5, 10, 2},
		{"PUBLISH, its topic", &Publish{Topic: "abcdef", Payload: make([]byte, 100)}, V311, 8, 4},
		{"PUBLISH, its packet identifier", &Publish{Topic: "abcdef", QoS: 1, ID: 1, Payload: make([]byte, 100)}, V311, 10, 11},
		{"PUBLISH, the length of its properties", &Publish{Topic: "abcdef", Payload: make([]byte, 100)}, V5, 9, 10},
		{"PUBLISH, its properties", &Publish{Topic: "abcdef", Properties: properties(20), Payload: make([]byte, 100)}, V5, 29, 12},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, err := tt.p.Append(nil, tt.v)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := readOne(b, tt.v, Client, Limits{Packet: MaxSize, Head: tt.head}); err != nil {
				t.Errorf("with %d bytes: %v", tt.head, err)
			}
			r := NewReader(only(b[:tt.read]), Client, Limits{Packet: MaxSize, Head: tt.head - 1})
			r.SetVersion(tt.v)
			_, err = r.Next()
			wantCode(t, err, PacketTooLarge)
		})
	}
}

// TestConnectLimit: a CONNECT is as large as what a Reader holds may be. The most bytes of a
// packet do not bound it, since the client does not know them yet. The version is known when it
// is refused, for the answer.
func TestConnectLimit(t *testing.T) {
	for _, v := range []Version{V311, V5} {
		b, err := (&Connect{Version: v, CleanStart: true, HasUserName: true, UserName: "u", HasPassword: true, Password: strings.Repeat("p", 1000)}).Append(nil, v)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := readOne(b, 0, Client, Limits{Packet: 10, Head: len(b)}); err != nil {
			t.Errorf("%s: a CONNECT of %d bytes where that many are allowed: %v", v, len(b), err)
		}
		// The protocol name and the level are read, and nothing behind them.
		r := NewReader(only(b[:3+7]), Client, Limits{Packet: MaxSize, Head: len(b) - 1})
		_, err = r.Connect()
		wantCode(t, err, PacketTooLarge)
		if r.Version() != v {
			t.Errorf("the version of a CONNECT that is too large is %s, want %s", r.Version(), v)
		}
	}
}

// TestAnswerVersion: after a CONNECT that is refused, Version is the one that an answer can
// have (MQTT-3.1.2-2, MQTT-3.1.4-1), and none for a client that does not speak MQTT.
func TestAnswerVersion(t *testing.T) {
	level := func(name string, level byte) []byte {
		return sized(0x10, field(name), []byte{level, 2, 0, 0, 0, 0, 0})
	}
	tests := []struct {
		name  string
		bytes []byte
		want  Version
	}{
		{"version 3 under its old name", level("MQIsdp", 3), V311},
		{"version 4 under the old name", level("MQIsdp", 4), V311},
		{"version 3", level("MQTT", 3), V311},
		{"version 0", level("MQTT", 0), V311},
		{"version 6", level("MQTT", 6), V5},
		{"version 0x84", level("MQTT", 0x84), V5},
		{"a CONNECT of 3.1.1 that is malformed", sized(0x10, field("MQTT"), []byte{4, 1, 0, 0}), V311},
		{"a CONNECT of 5.0 that is malformed", sized(0x10, field("MQTT"), []byte{5, 1, 0, 0}), V5},
		{"another protocol", level("mqtt", 5), 0},
		{"a longer name", level("MQTT-SN", 5), 0},
		{"no level", sized(0x10, field("MQTT")), 0},
		{"another packet", raw(t, "c0 00"), 0},
		{"a request of HTTP", []byte("GET / HTTP/1.1\r\n\r\n"), 0},
		{"the start of TLS", raw(t, "16 0301 0200 01 0001fc 0303"), 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := NewReader(bytes.NewReader(tt.bytes), Client, roomy())
			c, err := r.Connect()
			if e := (*Error)(nil); c != nil || !errors.As(err, &e) {
				t.Errorf("the CONNECT is %v with %v", c, err)
			}
			if r.Version() != tt.want {
				t.Errorf("the version for an answer is %s, want %s", r.Version(), tt.want)
			}
		})
	}
}

// TestFirstPacket: the first packet of a client is a CONNECT (MQTT-3.1.0-1), whatever follows it.
func TestFirstPacket(t *testing.T) {
	for first := range 1 << 8 {
		typ := Type(first >> 4 & 0xf)
		if typ == TypeConnect && first&0xf == 0 {
			continue
		}
		r := NewReader(only([]byte{byte(first & 0xff)}), Client, roomy())
		_, err := r.Connect()
		// One that is none of the packets, or whose flags are not its own, is malformed first.
		if typ != 0 && (typ == TypePublish || byte(first&0xf) == typ.flags()) {
			wantCode(t, err, ProtocolError)
		} else {
			wantCode(t, err, MalformedPacket)
		}
	}
}

// TestPayload reads payloads whole, in pieces and not at all. What is left of one is dropped
// before the next packet.
func TestPayload(t *testing.T) {
	payload := make([]byte, 3*bufferSize+7)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	b, err := (&Publish{Topic: "t", Payload: payload}).Append(nil, V311)
	if err != nil {
		t.Fatal(err)
	}
	b = append(b, 0xc0, 0)
	for _, pieces := range [][]int{{len(payload)}, {}, {1}, {0, 1, bufferSize, 0, bufferSize}, {bufferSize - 4}, {bufferSize, 2*bufferSize + 7}} {
		for name, src := range map[string]io.Reader{
			"at once":           bytes.NewReader(b),
			"byte by byte":      iotest.OneByteReader(bytes.NewReader(b)),
			"with its end":      iotest.DataErrReader(bytes.NewReader(b)),
			"half of each read": iotest.HalfReader(bytes.NewReader(b)),
		} {
			r := NewReader(src, Client, roomy())
			r.SetVersion(V311)
			if r.Begun() {
				t.Error("a packet has begun before the first byte")
			}
			p, err := r.Next()
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if m := p.(*Publish); m.Payload != nil || r.Unread() != len(payload) || !r.Begun() {
				t.Errorf("%s: the message has %d bytes of its payload and %d are to be read", name, len(m.Payload), r.Unread())
			}
			var got []byte
			for _, n := range pieces {
				piece := make([]byte, n)
				if err := r.ReadPayload(piece); err != nil {
					t.Fatalf("%s: a piece of %d bytes: %v", name, n, err)
				}
				got = append(got, piece...)
				if r.Unread() != len(payload)-len(got) || r.Begun() != (r.Unread() > 0) {
					t.Errorf("%s: %d bytes are to be read after %d, and the packet goes on: %v", name, r.Unread(), len(got), r.Begun())
				}
			}
			if !bytes.Equal(got, payload[:len(got)]) {
				t.Errorf("%s: the first %d bytes of the payload are others", name, len(got))
			}
			if err := r.ReadPayload(make([]byte, r.Unread()+1)); !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Errorf("%s: a piece above what is there: %v", name, err)
			}
			if p, err := r.Next(); err != nil || p.Type() != TypePingreq || r.Unread() != 0 || r.Begun() {
				t.Errorf("%s: behind the message: %v, %v", name, p, err)
			}
			if _, err := r.Next(); !errors.Is(err, io.EOF) {
				t.Errorf("%s: behind the last packet: %v", name, err)
			}
		}
	}
}

// TestPayloadInterrupted: a read of a payload that somebody interrupts loses nothing. What is left
// is read afterwards, or dropped before the next packet.
func TestPayloadInterrupted(t *testing.T) {
	b, err := (&Publish{Topic: "t", Payload: []byte("0123456789")}).Append(nil, V311)
	if err != nil {
		t.Fatal(err)
	}
	for _, drops := range []bool{false, true} {
		src := &source{parts: [][]byte{b[:len(b)-4]}, err: os.ErrDeadlineExceeded}
		r := NewReader(src, Client, roomy())
		r.SetVersion(V311)
		if _, err := r.Next(); err != nil {
			t.Fatal(err)
		}
		payload := make([]byte, 10)
		if err := r.ReadPayload(payload); !errors.Is(err, os.ErrDeadlineExceeded) || r.Unread() != 4 || !r.Begun() {
			t.Errorf("a read that is interrupted returns %v, with %d bytes to be read", err, r.Unread())
		}
		src.parts = [][]byte{[]byte("6789\xc0\x00")}
		if !drops {
			if err := r.ReadPayload(payload[6:]); err != nil || string(payload) != "0123456789" || r.Unread() != 0 || r.Begun() {
				t.Errorf("the payload is %q with %v, and %d bytes are to be read", payload, err, r.Unread())
			}
		}
		if p, err := r.Next(); err != nil || p.Type() != TypePingreq {
			t.Errorf("behind the message: %v, %v", p, err)
		}
	}
}

// TestStream reads packets that come together and in parts, one after the other.
func TestStream(t *testing.T) {
	var b []byte
	want := []Packet{
		&Connect{Version: V5, ClientID: "a"},
		&Publish{Topic: "x", QoS: AtLeastOnce, ID: 7},
		&Pingreq{},
		&Subscribe{ID: 8, Filters: subscriptions(0, "a", "b")},
		&Publish{Topic: "y"},
		&Disconnect{},
	}
	for _, p := range want {
		var err error
		if b, err = p.Append(b, V5); err != nil {
			t.Fatal(err)
		}
	}
	for step := range len(b) {
		src := &source{err: io.EOF}
		for part := range slices.Chunk(b, step+1) {
			src.parts = append(src.parts, part)
		}
		r := NewReader(src, Client, roomy())
		c, err := r.Connect()
		if err != nil || c.ClientID != "a" || r.Version() != V5 {
			t.Fatalf("in parts of %d bytes: %v, %v", step+1, c, err)
		}
		for _, w := range want[1:] {
			if p, err := r.Next(); err != nil || p.Type() != w.Type() {
				t.Errorf("in parts of %d bytes: %v, %v, want a %s", step+1, p, err, w.Type())
			}
		}
		if _, err := r.Next(); !errors.Is(err, io.EOF) {
			t.Errorf("in parts of %d bytes: %v at the end", step+1, err)
		}
	}
}

// TestCutShort: a connection that ends in the middle of a packet says so, and between two of
// them that it ended. Any other error comes as it is, and every later call returns the same.
func TestCutShort(t *testing.T) {
	first, err := (&Connect{Version: V5, CleanStart: true, ClientID: "abc", Will: &Will{Topic: "t"}}).Append(nil, V5)
	if err != nil {
		t.Fatal(err)
	}
	second, err := (&Publish{Topic: "a/b", QoS: AtLeastOnce, ID: 1, Payload: []byte("12345"), Properties: text(ContentType, "c")}).Append(nil, V5)
	if err != nil {
		t.Fatal(err)
	}
	read := func(b []byte, end error) (r *Reader, err error) {
		r = NewReader(&source{parts: slices.Collect(slices.Chunk(b, 3)), err: end}, Client, roomy())
		if _, err = r.Connect(); err != nil {
			return r, err
		}
		if _, err = r.Next(); err != nil {
			return r, err
		}
		return r, r.ReadPayload(make([]byte, r.Unread()))
	}
	whole := slices.Concat(first, second)
	for n := range whole {
		for _, end := range []error{io.EOF, os.ErrDeadlineExceeded} {
			want := end
			if errors.Is(end, io.EOF) && n != 0 && n != len(first) {
				want = io.ErrUnexpectedEOF
			}
			r, err := read(whole[:n], end)
			if !errors.Is(err, want) {
				t.Errorf("after %d of %d bytes and %v: %v, want %v", n, len(whole), end, err, want)
			}
			if begun := n != 0 && n != len(first); r.Begun() != begun {
				t.Errorf("after %d of %d bytes a packet has begun: %v, want %v", n, len(whole), r.Begun(), begun)
			}
			_, again := r.Next()
			_, connect := r.Connect()
			if payload := r.ReadPayload(nil); !errors.Is(again, want) || !errors.Is(connect, want) || !errors.Is(payload, want) {
				t.Errorf("after %d of %d bytes the later calls return %v, %v and %v, want %v", n, len(whole), again, connect, payload, want)
			}
		}
	}
	if _, err := read(whole, errRead); err != nil {
		t.Errorf("all of it: %v", err)
	}
	// A payload that is dropped may be cut short too.
	r := NewReader(bytes.NewReader(whole[:len(whole)-1]), Client, roomy())
	_, _ = r.Connect()
	_, _ = r.Next()
	if _, err := r.Next(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("a payload that is cut short while it is dropped: %v", err)
	}
	// Nor is anything read behind a packet that was refused.
	r = NewReader(only(raw(t, "c1 00 c0 00")), Client, roomy())
	r.SetVersion(V311)
	for range 3 {
		_, err := r.Next()
		wantCode(t, err, MalformedPacket)
	}
}

// TestNoProgress: a connection that brings nothing again and again is given up.
func TestNoProgress(t *testing.T) {
	r := NewReader(reader(func([]byte) (int, error) { return 0, nil }), Client, roomy())
	if _, err := r.Connect(); !errors.Is(err, io.ErrNoProgress) {
		t.Errorf("a connection that brings nothing: %v", err)
	}
}

// reader is a function that reads.
type reader func(b []byte) (int, error)

func (f reader) Read(b []byte) (int, error) { return f(b) }

// TestClaimsTakeNoMemory: a length that a packet only says takes no memory, however large it is
// and whichever field says it. The bytes have to come first.
func TestClaimsTakeNoMemory(t *testing.T) {
	const most = "ffffff7f"
	tests := []struct {
		name  string
		v     Version
		bytes []byte
	}{
		{"CONNECT", 0, raw(t, "10", most, "0004", `"MQTT`, "05 02 0000", "00")},
		{"the properties of a CONNECT", 0, raw(t, "10", most, "0004", `"MQTT`, "05 02 0000", most)},
		{"the client identifier", 0, raw(t, "10", most, "0004", `"MQTT`, "04 02 0000 ffff")},
		{"SUBSCRIBE", V5, raw(t, "82", most)},
		{"UNSUBSCRIBE", V311, raw(t, "a2", most, "0001 ffff")},
		{"PINGREQ", V5, raw(t, "c0", most)},
		{"AUTH", V5, raw(t, "f0", most, "18", most)},
		{"the topic of a PUBLISH", V5, raw(t, "30", most, "ffff")},
		{"the properties of a PUBLISH", V5, raw(t, "30", most, "0001 61 f0ffff7f")},
		{"the payload of a PUBLISH", V311, raw(t, "30", most, "0001 61")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := allocs.Least(3, func() {
				r := NewReader(bytes.NewReader(tt.bytes), Client, roomy())
				if tt.v == 0 {
					_, _ = r.Connect()
				} else {
					r.SetVersion(tt.v)
					_, _ = r.Next()
					_, _ = r.Next()
				}
				if !errors.Is(r.err, io.ErrUnexpectedEOF) {
					t.Errorf("a packet that is cut short: %v", r.err)
				}
			})
			// The buffer of the Reader, and as much for the start of a field.
			if got > 2*bufferSize+kib {
				t.Errorf("%d bytes that say they are many more took %d", len(tt.bytes), got)
			}
		})
	}
}

// TestDroppedPayload: a payload that nobody has memory for takes none.
func TestDroppedPayload(t *testing.T) {
	head := raw(t, "30 ffffff7f 0001 61")
	r := NewReader(io.MultiReader(bytes.NewReader(head), io.LimitReader(reader(func(b []byte) (int, error) { return len(b), nil }), maxVarint-3)), Client, roomy())
	r.SetVersion(V311)
	if _, err := r.Next(); err != nil || r.Unread() != maxVarint-3 {
		t.Fatalf("%d bytes are to be read, %v", r.Unread(), err)
	}
	if got := allocs.Bytes(func() { _, _ = r.Next() }); got > kib {
		t.Errorf("%d bytes were dropped with %d bytes of memory", maxVarint-3, got)
	}
	if r.Unread() != 0 || !errors.Is(r.err, io.EOF) {
		t.Errorf("%d bytes are to be read, and %v", r.Unread(), r.err)
	}
}

// TestHeldEncoded: many properties and many filters take the memory of their bytes, however
// small each one is and in however many parts they come.
func TestHeldEncoded(t *testing.T) {
	const n = 20_000
	properties := bytes.Repeat([]byte{byte(UserProperty), 0, 0, 0, 0}, n)
	tests := map[string][]byte{
		"PUBLISH":     sized(0x30, field("a"), appendVarint(nil, len(properties)), properties),
		"SUBSCRIBE":   sized(0x82, []byte{0, 1, 0}, bytes.Repeat([]byte{0, 1, 'a', 0}, n)),
		"UNSUBSCRIBE": sized(0xa2, []byte{0, 1, 0}, bytes.Repeat([]byte{0, 1, 'a'}, n)),
	}
	for name, b := range tests {
		held := allocs.Held(func() any {
			p, err := readOne(b, V5, Client, roomy())
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
			return p
		})
		// The allocator rounds up to a page of 8 KiB.
		if held > int64(len(b)+9*kib) {
			t.Errorf("a %s of %d bytes holds %d", name, len(b), held)
		}
	}
}

// TestKeptOfConnect: what a connection keeps of its CONNECT does not hold the rest of it, such as
// a long password.
func TestKeptOfConnect(t *testing.T) {
	b, err := (&Connect{
		Version: V5, CleanStart: true, ClientID: "device", HasUserName: true, UserName: "user",
		HasPassword: true, Password: strings.Repeat("p", maxText), Properties: text(AuthenticationMethod, strings.Repeat("m", maxText)),
		Will: &Will{Topic: "will/topic", Payload: []byte("gone"), Properties: text(ContentType, "text/plain")},
	}).Append(nil, V5)
	if err != nil {
		t.Fatal(err)
	}
	type kept struct {
		id, user string
		will     *Will
	}
	held := allocs.Held(func() any {
		p, err := readOne(b, 0, Client, roomy())
		if err != nil {
			t.Error(err)
			return nil
		}
		c := p.(*Connect)
		return kept{c.ClientID, c.UserName, c.Will}
	})
	if held > kib {
		t.Errorf("%d bytes are held of a CONNECT of %d", held, len(b))
	}
}
