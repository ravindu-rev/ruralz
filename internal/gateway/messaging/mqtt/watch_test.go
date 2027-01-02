// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/eclipse/paho.golang/packets"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
)

// stream has what a broker sends, of which one read gets n bytes at most.
type stream struct {
	s []byte
	n int
}

func (r *stream) Read(p []byte) (int, error) {
	if len(r.s) == 0 {
		return 0, io.EOF
	}
	n := copy(p[:min(len(p), r.n)], r.s)
	r.s = r.s[n:]
	return n, nil
}

// heard is a taker that keeps in words what it gets. It takes the messages that
// refuses does not hold for.
type heard struct {
	refuses func(c call) bool
	all     []string
}

func (h *heard) await(c call) (takes bool, err error) {
	takes = h.refuses == nil || !h.refuses(c)
	h.all = append(h.all, fmt.Sprintf("one of QoS %d, large %v, taken %v", c.qos, c.large, takes))
	return takes, nil
}

func (h *heard) arrive(m *arrival) error {
	words := fmt.Sprintf("%d of QoS %d: %q with %q of the type %q and %q", m.id, m.qos, m.Topic, m.Headers, m.ContentType, m.Value)
	if m.oversize > 0 {
		words = fmt.Sprintf("%d of QoS %d: %q with %d bytes", m.id, m.qos, m.Topic, m.oversize)
	}
	h.all = append(h.all, words)
	return nil
}

// watched reads s through a watch. It returns what the library gets, what the client
// gets, and why the connection ends; nil where s ends before.
func watched(s []byte, n int, takes kinds, largest int) (got []byte, client []string, err error) {
	to := &heard{}
	got, err = io.ReadAll(&watch{from: &stream{s, n}, takes: takes, largest: largest, to: to})
	return got, to.all, err
}

func TestWatch(t *testing.T) {
	t.Parallel()
	connack := []byte{packets.CONNACK << 4, 3, 0, 0, 0}
	largest := append([]byte{packets.PUBACK << 4, 0xFC, 0xFF, 0x03}, bytes.Repeat([]byte{0xFF}, largestPacket-4)...)
	for _, tc := range []struct {
		name string
		says []byte
		// want is in the error; empty for none.
		want string
	}{
		{"nothing", nil, ""},
		{"a CONNACK", connack, ""},
		{"a CONNACK and confirmations", slices.Concat(connack, []byte{packets.PUBACK << 4, 2, 0xE0, 0, packets.PUBACK << 4, 3, 0, 1, 0x97}), ""},
		{"answers to pings", slices.Concat(connack, []byte{packets.PINGRESP << 4, 0, packets.PINGRESP << 4, 0}), ""},
		{"the largest packet", slices.Concat(connack, largest), ""},
		{"a packet after the largest one", slices.Concat(connack, largest, []byte{packets.PINGREQ << 4}), "begins with 0xC0"},
		{"a larger packet", slices.Concat(connack, []byte{packets.PUBACK << 4, 0xFD, 0xFF, 0x03}), "has 65537 bytes"},
		{"a length of four bytes", slices.Concat(connack, []byte{packets.PUBACK << 4, 0xFF, 0xFF, 0xFF, 0x7F}), "has 268435460 bytes"},
		{"a length with zeros", slices.Concat(connack, []byte{packets.PUBACK << 4, 0x82, 0x80, 0x00, 0, 1, disconnect, 0}), "0x00"},
		{"a DISCONNECT", slices.Concat(connack, []byte{disconnect, 1, 0x8B}), "0x8B"},
		{"a DISCONNECT with text", slices.Concat(connack, []byte{disconnect, 7, 0x98, 5, packets.PropReasonString, 0, 2, 'o', 'k'}), `"ok"`},
		{"something before the CONNACK", []byte{packets.PINGRESP << 4, 0}, "does not speak MQTT 5"},
		{"a DISCONNECT before the CONNACK", []byte{disconnect, 1, 0x87}, "does not speak MQTT 5"},
		{"a CONNACK of MQTT 3.1.1", []byte{packets.CONNACK << 4, 2, 0, 0}, "an older version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				for _, n := range []int{1, 3, 1 << 20} {
					got, _, err := watched(tc.says, n, forPublisher, 0)
					if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
						t.Errorf("in pieces of %d: %v, want %q", n, err, tc.want)
					}
					if err == nil && !bytes.Equal(got, tc.says) {
						t.Errorf("in pieces of %d: the library gets %d bytes, want all %d", n, len(got), len(tc.says))
					}
				}
			})
		})
	}
}

// Each client takes the packets that it asks for alone. One that consumes asks for
// messages of QoS 1, so that none of QoS 2 comes.
func TestWatchTakesWhatItsClientAsksFor(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		connack := []byte{packets.CONNACK << 4, 3, 0, 0, 0}
		for _, tc := range []struct {
			name  string
			takes kinds
			want  []byte
		}{
			{"forPublisher", forPublisher, []byte{0x40, 0xD0, 0xE0}},
			{"forConsumer", forConsumer, []byte{0x30, 0x31, 0x32, 0x33, 0x38, 0x39, 0x3A, 0x3B, 0x90, 0xB0, 0xD0, 0xE0}},
		} {
			var got []byte
			for first := range 256 {
				if _, _, err := watched(append(slices.Clone(connack), byte(first)), 100, tc.takes, 0); err == nil {
					got = append(got, byte(first))
				} else if !strings.Contains(err.Error(), fmt.Sprintf("out of place, which begins with 0x%02X", first)) {
					t.Errorf("%s: a packet that begins with 0x%02X: %v", tc.name, first, err)
				}
			}
			if !bytes.Equal(got, tc.want) {
				t.Errorf("%s takes packets that begin with % X, want % X", tc.name, got, tc.want)
			}
		}
	})
}

// An answer of a broker has as many bytes for a client that consumes as for one that
// publishes, however large a message may be. The library makes many times as much of some.
func TestWatchKnowsTheLargestAnswer(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		for _, kind := range []byte{packets.CONNACK, packets.SUBACK, packets.UNSUBACK, packets.PINGRESP, packets.DISCONNECT} {
			for _, tc := range []struct {
				length []byte
				want   string
			}{
				{[]byte{0x7F}, ""},
				{[]byte{0x80, 0x01}, ""},
				{[]byte{0xFC, 0xFF, 0x03}, ""},
				{[]byte{0xFD, 0xFF, 0x03}, "has 65537 bytes, more than 65536"},
				{[]byte{0xFF, 0xFF, 0xFF, 0x7F}, "has 268435460 bytes, more than 65536"},
			} {
				says := append([]byte{kind << 4}, tc.length...)
				w := &watch{from: bytes.NewReader(says), takes: forConsumer, largest: ingress.MaxMessageBytes, greeted: kind != packets.CONNACK, to: &heard{}}
				_, err := w.Read(make([]byte, 5))
				if kind == packets.DISCONNECT && errors.Is(err, io.EOF) {
					err = nil // The client reads that one by itself.
				}
				if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
					t.Errorf("a packet that begins with % X: %v, want %q", says, err, tc.want)
				}
			}
		}
	})
}

// publish returns a PUBLISH whose payload makes it size bytes long.
func publish(t *testing.T, m packets.Publish, size int) []byte {
	t.Helper()
	if m.Properties == nil {
		m.Properties = &packets.Properties{}
	}
	var p bytes.Buffer
	empty, _ := m.WriteTo(io.Discard)
	for n := size - int(empty); p.Len() != size; n-- { // The length may have more bytes then.
		if p.Reset(); n < 0 {
			t.Fatalf("no message of %s has %d bytes", m.Topic, size)
		}
		m.Payload = bytes.Repeat([]byte{'x'}, n)
		_, _ = m.WriteTo(&p)
	}
	return p.Bytes()
}

// The library never hears of a message. The client gets each one whole, in its order
// between the other packets, unless it does not take it.
func TestWatchHandsOverMessages(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const largest = 50
		connack, pong := []byte{packets.CONNACK << 4, 3, 0, 0, 0}, []byte{packets.PINGRESP << 4, 0}
		rich := packets.Publish{Topic: "b/é", QoS: 1, PacketID: 0x0203, Retain: true, Duplicate: true, Properties: &packets.Properties{ContentType: "a/b", User: []packets.User{{Key: "k", Value: "v"}}}}
		says := slices.Concat(
			connack, publish(t, packets.Publish{Topic: "a", QoS: 1, PacketID: 1}, largest), pong, publish(t, packets.Publish{Topic: "a"}, largest),
			publish(t, rich, largest+1), publish(t, packets.Publish{Topic: "a"}, largest+1), publish(t, packets.Publish{Topic: "a", QoS: 1}, 8), pong,
			publish(t, packets.Publish{Topic: strings.Repeat("t", 65535), QoS: 1, PacketID: 7}, 3*windowBytes+65535), []byte{packets.PUBLISH << 4, 4, 0, 1, 'e', 0},
		)
		x := func(n int) string { return strings.Repeat("x", n) }
		plain := func(id uint16, qos byte, topic, value string) string {
			return fmt.Sprintf("%d of QoS %d: %q with [] of the type %q and %q", id, qos, topic, "", value)
		}
		want := []string{
			"one of QoS 1, large false, taken true", plain(1, 1, "a", x(largest-8)),
			"one of QoS 0, large false, taken true", plain(0, 0, "a", x(largest-6)),
			"one of QoS 1, large true, taken true", fmt.Sprintf(`515 of QoS 1: "b/é" with [{"k" "v"}] of the type "a/b" and %q`, x(largest+1-24)),
			"one of QoS 0, large true, taken false",
			"one of QoS 1, large false, taken true", plain(0, 1, "a", ""),
			"one of QoS 1, large true, taken true", plain(7, 1, strings.Repeat("t", 65535), x(3*windowBytes-9)),
			"one of QoS 0, large false, taken true", plain(0, 0, "e", ""),
		}
		for _, n := range []int{1, 3, 7, 1 << 20} {
			to := &heard{refuses: func(c call) bool { return c.large && c.qos == 0 }}
			got, err := io.ReadAll(&watch{from: &stream{says, n}, takes: forConsumer, largest: largest, to: to})
			if err != nil || !bytes.Equal(got, slices.Concat(connack, pong, pong)) {
				t.Errorf("in pieces of %d: the library gets % X and %v, want nothing of a message", n, got, err)
			}
			if !slices.Equal(to.all, want) {
				t.Errorf("in pieces of %d: the client gets\n%.100q, want\n%.100q", n, to.all, want)
			}
		}
	})
}

// The client says whether it has room for a message before anything of that is read
// but its length.
func TestWatchAsksBeforeItReads(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tail := append([]byte{0, 1, 'a', 0}, make([]byte, windowBytes)...)
		head := binary.AppendUvarint([]byte{packets.PUBLISH << 4}, uint64(len(tail)))
		from := bytes.NewReader(slices.Concat(head, tail))
		to := &heard{refuses: func(call) bool {
			if from.Len() != len(tail) {
				t.Errorf("%d bytes are left when the client is asked, want the %d after the length", from.Len(), len(tail))
			}
			return false
		}}
		if _, err := io.ReadAll(&watch{from: from, takes: forConsumer, largest: 1 << 20, greeted: true, to: to}); err != nil || len(to.all) != 2 {
			t.Errorf("the client gets %.100q, and %v", to.all, err)
		}
	})
}

// A message that ends before its content is none.
func TestWatchKnowsTheEndOfAMessage(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		for name, tc := range map[string]struct {
			says []byte
			want error
		}{
			"nothing":                     {[]byte{0x30, 0}, errShort},
			"half a length":               {[]byte{0x30, 1, 0}, errShort},
			"a topic too long":            {append([]byte{0x30, 60, 0, 59}, make([]byte, 58)...), errShort},
			"no Packet ID":                {append([]byte{0x32, 60, 0, 58}, make([]byte, 58)...), errShort},
			"half of a Packet ID":         {append([]byte{0x32, 60, 0, 57}, make([]byte, 58)...), errShort},
			"no properties":               {[]byte{0x30, 3, 0, 1, 'a'}, errShort},
			"no properties after the ID":  {[]byte{0x32, 5, 0, 1, 'a', 0, 1}, errShort},
			"half a length of properties": {[]byte{0x30, 4, 0, 1, 'a', 0x80}, errShort},
			"properties too long":         {[]byte{0x30, 5, 0, 1, 'a', 2, 1}, errShort},
			"properties without an end":   {[]byte{0x30, 9, 0, 1, 'a', 0x80, 0x80, 0x80, 0x80, 0, 0}, errEndless},
			"an unknown property":         {[]byte{0x30, 5, 0, 1, 'a', 1, 0x7F}, errProtocol},
			"half a property":             {[]byte{0x30, 5, 0, 1, 'a', 1, packets.PropContentType}, errShort},
			"a property of a CONNACK":     {[]byte{0x30, 7, 0, 1, 'a', 3, packets.PropReceiveMaximum, 0, 1}, errProtocol},
		} {
			to := &heard{}
			w := &watch{from: bytes.NewReader(tc.says), takes: forConsumer, largest: 100, greeted: true, to: to}
			if _, err := w.Read(make([]byte, 100)); !errors.Is(err, tc.want) || len(to.all) != 1 {
				t.Errorf("%s: %v, want %v; the client gets %q", name, err, tc.want, to.all)
			}
		}
	})
}

// zeros has as many bytes as anybody reads.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// oneOf returns a PUBLISH of MQTT 5 to the topic a with the Packet ID 7, unless qos is 0,
// whose packet has size bytes. All of its value is zero, and nobody holds it.
func oneOf(qos byte, size uint32) io.Reader {
	rest := uint64(size) - 2
	for 1+uint64(len(binary.AppendUvarint(nil, rest)))+rest > uint64(size) {
		rest--
	}
	head := append(binary.AppendUvarint([]byte{packets.PUBLISH<<4 | qos<<1}, rest), 0, 1, 'a')
	if qos > 0 {
		head = append(head, 0, 7)
	}
	return io.MultiReader(bytes.NewReader(append(head, 0)), io.LimitReader(zeros{}, int64(size)-int64(len(head))-1))
}

// filled returns the packet that begins with head, and that is zero where that ends.
func filled(head []byte) io.Reader {
	length := &part{from: bufio.NewReader(bytes.NewReader(head[1:])), left: 4}
	rest, _ := length.length()
	has := len(head) - 1 - (4 - length.left)
	return io.MultiReader(bytes.NewReader(head), io.LimitReader(zeros{}, int64(rest-has)))
}

// A packet with as many bytes as the Node takes comes whole. The client reads past one
// with a byte more, and gets what it has to know of it.
func TestWatchReadsPastOversizeMessages(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		pong := []byte{packets.PINGRESP << 4, 0}
		for qos, want := range []string{`0 of QoS 0: "a" with 67108865 bytes`, `7 of QoS 1: "a" with 67108865 bytes`} {
			to := &heard{}
			w := &watch{from: io.MultiReader(oneOf(byte(qos), ingress.MaxMessageBytes+1), bytes.NewReader(pong)), takes: forConsumer, largest: 100, greeted: true, to: to}
			if got, err := io.ReadAll(w); err != nil || !bytes.Equal(got, pong) || !slices.Equal(to.all, []string{want}) {
				t.Errorf("QoS %d: the library gets % X and %v, and the client %q, want %q alone", qos, got, err, to.all, want)
			}
		}
		to := &kept{}
		if _, err := io.ReadAll(reading(oneOf(1, ingress.MaxMessageBytes), to)); err != nil || len(to.all) != 1 || len(to.all[0].Value) != ingress.MaxMessageBytes-11 {
			t.Errorf("the client gets %d messages, and %v, want one with all of its value", len(to.all), err)
		}
	})
}

// What is read of a message counts, whether the client takes it or not, so that one
// that comes slowly is seen to get on.
func TestWatchCountsTheMessagesAlone(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		for name, tc := range map[string]struct {
			says []byte
			want bool
		}{
			"an answer to a ping":     {[]byte{packets.PINGRESP << 4, 0}, false},
			"a SUBACK":                {[]byte{packets.SUBACK << 4, 4, 0, 1, 0, 1}, false},
			"a message":               {[]byte{0x30, 4, 0, 1, 'a'}, true},
			"one that nobody gets":    {[]byte{0x32, 6, 0, 1, 'a'}, true},
			"one that has not begun":  {[]byte{0x30, 4}, false},
			"a large one that begins": {append([]byte{0x30, 100, 0, 1, 'a'}, make([]byte, 50)...), true},
		} {
			w := &watch{from: bytes.NewReader(tc.says), takes: forConsumer, largest: 50, greeted: true, to: &heard{refuses: func(c call) bool { return c.qos > 0 }}}
			_, _ = io.Copy(io.Discard, w)
			if got := w.pieces.Load() > 0; got != tc.want {
				t.Errorf("%s: counted %v, want %v", name, got, tc.want)
			}
		}
	})
}

// What a broker says with a reason code is in the error, cut where it is long.
func TestWhatABrokerSaysIsCut(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		text := "because " + strings.Repeat("x", 1000)
		p := &packets.Properties{ReasonString: text, ServerReference: "other " + text}
		for name, err := range map[string]error{
			"a PUBACK":     confirmation(&packets.Puback{ReasonCode: 0x80, Properties: p}),
			"a SUBACK":     ungranted(0x87, strings.Repeat("a/", 1000), text),
			"a DISCONNECT": parted(&packets.Disconnect{ReasonCode: 0x9C, Properties: p}),
		} {
			if s := err.Error(); !strings.Contains(s, "because xxx") || len(s) > 1000 {
				t.Errorf("%s: an error of %d bytes: %s", name, len(s), s)
			}
		}
		var e *messaging.Error
		if err := confirmation(&packets.Puback{ReasonCode: 0x80}); !errors.As(err, &e) {
			t.Errorf("confirmation without properties = %v", err)
		}
	})
}

// Whatever a broker sends, the watch does the same in any pieces. The library can
// read or refuse what it gets, and the client gets each message whole.
func FuzzWatch(f *testing.F) {
	connack := []byte{packets.CONNACK << 4, 3, 0, 0, 0}
	for _, s := range [][]byte{
		connack,
		{packets.CONNACK << 4, 2, 0, 0},
		slices.Concat(connack, []byte{packets.PUBACK << 4, 2, 0, 1, disconnect, 1, 0x8B}),
		slices.Concat(connack, []byte{disconnect, 7, 0x98, 5, packets.PropReasonString, 0, 2, 'o', 'k'}),
		slices.Concat(connack, []byte{packets.PUBACK << 4, 0xFF, 0xFF, 0xFF, 0xFF}),
	} {
		f.Add(s, uint8(0))
		f.Add(s, uint8(2))
	}
	f.Add(slices.Concat(connack, []byte{packets.PUBACK << 4, 6, 0, 1, 0, 2, packets.PropReasonString, 0xFF}), uint8(0))
	f.Add(slices.Concat(connack, []byte{packets.SUBACK << 4, 4, 0, 1, 0, 1, packets.PUBLISH<<4 | 2, 8, 0, 1, 'a', 0, 1, 0, '{', '}', packets.UNSUBACK << 4, 4, 0, 2, 0, 0}), uint8(0))
	f.Add(slices.Concat(connack, []byte{packets.PUBLISH << 4, 4, 0, 1, 'a', 0, packets.PUBLISH<<4 | 4, 6, 0, 1, 'a', 0, 1, 0}), uint8(3))
	f.Add(slices.Concat(connack, []byte{packets.PUBLISH<<4 | 2, 20, 0, 1, 'a', 0, 7, 0}, make([]byte, 14), []byte{packets.PINGRESP << 4, 0}), uint8(4))
	for _, p := range eachProperty() {
		f.Add(slices.Concat(connack, packetWith(p, "v"), packetWith(p[:len(p)-1], "")), uint8(1))
	}
	f.Fuzz(func(t *testing.T, s []byte, n uint8) {
		for _, c := range []struct {
			takes   kinds
			largest int
		}{{forPublisher, largestPacket}, {forConsumer, largestPacket}, {forConsumer, 20}} {
			got, client, err := watched(s, int(n)+1, c.takes, c.largest)
			all, whole, allErr := watched(s, len(s)+1, c.takes, c.largest)
			if !bytes.Equal(got, all) || !slices.Equal(client, whole) || fmt.Sprint(err) != fmt.Sprint(allErr) {
				t.Errorf("in pieces of %d: % X, %q and %v; at once % X, %q and %v", int(n)+1, got, client, err, all, whole, allErr)
			}
			for from := bytes.NewReader(all); ; {
				if _, err := packets.ReadPacket(from); err != nil {
					break
				}
			}
		}
	})
}
