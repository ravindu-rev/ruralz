// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/eclipse/paho.golang/packets"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
)

// watched feeds s to a watch in pieces of n bytes and returns what it says.
func watched(s []byte, n int, takes kinds) error {
	w := &watch{takes: takes}
	for p := range slices.Chunk(s, n) {
		if err := w.see(p); err != nil {
			return err
		}
	}
	return nil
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
				err := watched(tc.says, n, forPublisher)
				if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
					t.Errorf("in pieces of %d: %v, want %q", n, err, tc.want)
				}
			}
		})
	}
}

// Each client takes the packets that it asks for alone.
func TestWatchTakesWhatItsClientAsksFor(t *testing.T) {
	t.Parallel()
	connack := []byte{packets.CONNACK << 4, 3, 0, 0, 0}
	for first := range 256 {
		kind := byte(first >> 4)
		for _, takes := range []kinds{forPublisher, kindsOf(packets.PUBLISH, packets.SUBACK)} {
			err := watched(append(slices.Clone(connack), byte(first)), 100, takes)
			if want := takes.has(kind) && (first&0xF == 0 || kind == packets.PUBLISH); (err == nil) != want {
				t.Errorf("a packet that begins with 0x%02X: %v", first, err)
			}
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

// Whatever a broker sends, the watch sees the same in any pieces, and the library
// can read or refuse what it lets through.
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
	f.Fuzz(func(t *testing.T, s []byte, n uint8) {
		got, want := watched(s, int(n)+1, forPublisher), watched(s, len(s)+1, forPublisher)
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("in pieces of %d: %v; at once %v", int(n)+1, got, want)
		}
		for from := bytes.NewReader(s); want == nil; {
			if _, err := packets.ReadPacket(from); err != nil {
				break
			}
		}
	})
}
