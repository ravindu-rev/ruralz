// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/eclipse/paho.golang/packets"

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

// watched reads s through a watch. It returns what the library gets, the Packet IDs
// of the messages that are too large, and why the connection ends; nil where s ends
// before.
func watched(s []byte, n int, takes kinds, largest int) (got []byte, past []uint16, err error) {
	w := &watch{from: &stream{s, n}, takes: takes, largest: largest, past: func(id uint16) error {
		past = append(past, id)
		return nil
	}}
	got, err = io.ReadAll(w)
	return got, past, err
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
			for _, n := range []int{1, 3, 1 << 20} {
				got, _, err := watched(tc.says, n, forPublisher, largestPacket)
				if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
					t.Errorf("in pieces of %d: %v, want %q", n, err, tc.want)
				}
				if err == nil && !bytes.Equal(got, tc.says) {
					t.Errorf("in pieces of %d: the library gets %d bytes, want all %d", n, len(got), len(tc.says))
				}
			}
		})
	}
}

// Each client takes the packets that it asks for alone. One that consumes asks for
// messages of QoS 1, so that none of QoS 2 comes.
func TestWatchTakesWhatItsClientAsksFor(t *testing.T) {
	t.Parallel()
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
			if _, _, err := watched(append(slices.Clone(connack), byte(first)), 100, tc.takes, largestPacket); err == nil {
				got = append(got, byte(first))
			} else if !strings.Contains(err.Error(), fmt.Sprintf("out of place, which begins with 0x%02X", first)) {
				t.Errorf("%s: a packet that begins with 0x%02X: %v", tc.name, first, err)
			}
		}
		if !bytes.Equal(got, tc.want) {
			t.Errorf("%s takes packets that begin with % X, want % X", tc.name, got, tc.want)
		}
	}
}

// A client that consumes takes packets as large as its messages may be.
func TestWatchKnowsTheLargestPacket(t *testing.T) {
	t.Parallel()
	connack := []byte{packets.CONNACK << 4, 3, 0, 0, 0}
	for _, tc := range []struct {
		length []byte
		size   int
	}{
		{[]byte{0x7F}, 129},
		{[]byte{0x80, 0x01}, 131},
		{[]byte{0xFF, 0xFF, 0x3F}, 1<<20 + 3},
		{[]byte{0xFF, 0xFF, 0xFF, 0x7F}, largestOfAll},
	} {
		says := slices.Concat(connack, []byte{packets.SUBACK << 4}, tc.length)
		if got, _, err := watched(says, 100, forConsumer, tc.size); err != nil || len(got) != len(says) {
			t.Errorf("a packet of %d bytes: %v, want that the client takes it", tc.size, err)
		}
		want := fmt.Sprintf("has %d bytes, more than %d", tc.size, tc.size-1)
		if _, _, err := watched(says, 100, forConsumer, tc.size-1); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("a packet of %d bytes: %v, want %q", tc.size, err, want)
		}
	}
}

// A message that is too large is no fault of the broker. The library never hears of
// it, and the client gets its Packet ID, where it has one.
func TestWatchReadsPastLargeMessages(t *testing.T) {
	t.Parallel()
	const largest = 50
	// message returns a PUBLISH whose payload makes it size bytes long, without those
	// of its length after the first one.
	message := func(qos byte, id uint16, topic string, size int) []byte {
		var p bytes.Buffer
		m := packets.Publish{QoS: qos, PacketID: id, Topic: topic, Properties: &packets.Properties{}}
		empty, _ := m.WriteTo(io.Discard)
		m.Payload = bytes.Repeat([]byte{0xFF}, size-int(empty))
		_, _ = m.WriteTo(&p)
		return p.Bytes()
	}
	connack, pong := []byte{packets.CONNACK << 4, 3, 0, 0, 0}, []byte{packets.PINGRESP << 4, 0}
	first, last := message(1, 1, "a", largest), message(0, 0, "a", largest)
	if len(first) != largest || len(last) != largest {
		t.Fatalf("messages of %d and %d bytes, want %d", len(first), len(last), largest)
	}
	says := slices.Concat(
		connack, message(1, 0x0203, "a", largest+1), first, message(0, 0, "a", largest+1), pong,
		message(1, 4, strings.Repeat("t", scrap+1), 3*scrap), message(1, 0, "a", 1000), last, message(1, 5, "a", 1000),
	)
	want := slices.Concat(connack, first, pong, last)
	for _, n := range []int{1, 3, 7, 1 << 20} {
		got, past, err := watched(says, n, forConsumer, largest)
		if err != nil || !bytes.Equal(got, want) || !slices.Equal(past, []uint16{0x0203, 4, 0, 5}) {
			t.Errorf("in pieces of %d: the library gets\n% X, want\n% X; the client %v, and %v", n, got, want, past, err)
		}
	}

	// One that ends before its content is none.
	for name, says := range map[string][]byte{
		"nothing":            {0x30, 0},
		"half a length":      {0x30, 1, 0},
		"a topic too long":   append([]byte{0x30, 60, 0, 59}, make([]byte, 58)...),
		"without an ID":      append([]byte{0x32, 60, 0, 58}, make([]byte, 58)...),
		"with half of an ID": append([]byte{0x32, 60, 0, 57}, make([]byte, 58)...),
	} {
		w := &watch{from: bytes.NewReader(says), takes: forConsumer, largest: 1, greeted: true, past: func(id uint16) error {
			t.Errorf("%s: the client gets %d", name, id)
			return nil
		}}
		if _, err := w.Read(make([]byte, 100)); !errors.Is(err, errShort) {
			t.Errorf("%s: %v, want that it ends too early", name, err)
		}
	}
}

// What is read of a message counts, whether it is too large or not, so that one that
// comes slowly is seen to get on.
func TestWatchCountsTheMessagesAlone(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		says []byte
		want bool
	}{
		"an answer to a ping": {[]byte{packets.PINGRESP << 4, 0}, false},
		"a SUBACK":            {[]byte{packets.SUBACK << 4, 4, 0, 1, 0, 1}, false},
		"a message":           {[]byte{0x30, 4, 0, 1, 'a'}, true},
		"a large message":     {append([]byte{0x30, 100, 0, 1, 'a'}, make([]byte, 50)...), true},
	} {
		w := &watch{from: bytes.NewReader(tc.says), takes: forConsumer, largest: 50, greeted: true}
		_, _ = io.Copy(io.Discard, w)
		if got := w.pieces.Load() > 0; got != tc.want {
			t.Errorf("%s: counted %v, want %v", name, got, tc.want)
		}
	}
}

// Once all of a message of QoS 0 has come, and not before, the library has to wait
// for the client.
func TestWatchKnowsMessagesOfQoS0(t *testing.T) {
	t.Parallel()
	const message = packets.PUBLISH << 4
	var from bytes.Buffer
	w := &watch{from: &from, takes: forConsumer, largest: 20, greeted: true}
	for _, tc := range []struct {
		name string
		says []byte
		// gets is how much of it the library gets, which is all that it can read.
		gets int
		want bool
	}{
		{"an answer to a ping", []byte{packets.PINGRESP << 4, 0}, 2, false},
		{"a message of QoS 1", []byte{message | 2, 6, 0, 1, 'a', 0, 1, 0}, 8, false},
		{"most of a message of QoS 0", []byte{message, 5, 0, 1, 'a', 0}, 6, false},
		{"its last byte", []byte{'x'}, 1, true},
		{"a second one", []byte{message, 4, 0, 1, 'a', 0}, 6, true},
		{"a retained one of QoS 0", []byte{message | 1, 4, 0, 1, 'a', 0}, 6, true},
		{"a large one, and an answer to a ping", slices.Concat([]byte{message, 20, 0, 1, 'a', 0}, make([]byte, 16), []byte{packets.PINGRESP << 4, 0}), 2, false},
	} {
		from.Write(tc.says)
		if _, err := io.ReadFull(w, make([]byte, tc.gets)); err != nil || w.loose != tc.want {
			t.Errorf("%s: loose = %v and %v, want %v", tc.name, w.loose, err, tc.want)
		}
	}
}

// What a broker says with a reason code is in the error, cut where it is long.
func TestWhatABrokerSaysIsCut(t *testing.T) {
	t.Parallel()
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
}

// Whatever a broker sends, the watch does the same in any pieces, and the library
// can read or refuse what it gets.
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
	f.Fuzz(func(t *testing.T, s []byte, n uint8) {
		for _, c := range []struct {
			takes   kinds
			largest int
		}{{forPublisher, largestPacket}, {forConsumer, largestPacket}, {forConsumer, 20}} {
			got, past, err := watched(s, int(n)+1, c.takes, c.largest)
			all, allPast, allErr := watched(s, len(s)+1, c.takes, c.largest)
			if !bytes.Equal(got, all) || !slices.Equal(past, allPast) || fmt.Sprint(err) != fmt.Sprint(allErr) {
				t.Errorf("in pieces of %d: % X, %v and %v; at once % X, %v and %v", int(n)+1, got, past, err, all, allPast, allErr)
			}
			for from := bytes.NewReader(all); ; {
				if _, err := packets.ReadPacket(from); err != nil {
					break
				}
			}
		}
	})
}
