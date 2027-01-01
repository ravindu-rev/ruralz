// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/eclipse/paho.golang/packets"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/mqtt/packet"
)

// kept is a taker that takes every message and keeps it.
type kept struct{ all []*arrival }

func (*kept) await(call) (bool, error) { return true, nil }

func (k *kept) arrive(m *arrival) error {
	k.all = append(k.all, m)
	return nil
}

// reading returns a watch that reads from after the CONNACK, for a client whose ordinary
// messages have up to 1 MiB.
func reading(from io.Reader, to taker) *watch {
	return &watch{from: from, takes: forConsumer, largest: 1 << 20, greeted: true, to: to}
}

// texts returns a property with its texts, each behind its length.
func texts(id byte, all ...string) []byte {
	p := []byte{id}
	for _, s := range all {
		p = append(binary.BigEndian.AppendUint16(p, uint16(len(s))), s...) //nolint:gosec // G115: no text has more than 65,535 bytes.
	}
	return p
}

// packetWith returns a PUBLISH of QoS 1 to the topic a with the Packet ID 7, whose
// properties and value are as they are here.
func packetWith(properties []byte, value string) []byte {
	body := slices.Concat(binary.AppendUvarint([]byte{0, 1, 'a', 0, 7}, uint64(len(properties))), properties, []byte(value))
	return append(binary.AppendUvarint([]byte{packets.PUBLISH<<4 | 1<<1}, uint64(len(body))), body...)
}

// eachProperty returns an example of each property that a message may have.
func eachProperty() map[string][]byte {
	return map[string][]byte{
		"a Payload Format Indicator": {packets.PropPayloadFormat, 1},
		"a Message Expiry Interval":  {packets.PropMessageExpiry, 0, 0, 0, 9},
		"a Content Type":             texts(packets.PropContentType, "a/b"),
		"a Response Topic":           texts(packets.PropResponseTopic, "answers"),
		"Correlation Data":           texts(packets.PropCorrelationData, "\x00\xff"),
		"a Subscription Identifier":  {packets.PropSubscriptionIdentifier, 0x80, 0x80, 0x80, 1},
		"a Topic Alias":              {packets.PropTopicAlias, 0, 5},
		"a user property":            texts(packets.PropUser, "k", "vw"),
	}
}

// A message has the first of its user properties as they came, however many there are. It
// has its Content Type, and the client sees a Topic Alias, wherever these stand.
func TestTheFirstUserPropertiesOfAMessage(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		others := slices.Concat(eachProperty()["a Message Expiry Interval"], eachProperty()["a Content Type"], eachProperty()["a Topic Alias"], eachProperty()["Correlation Data"])
		for _, n := range []int{0, 1, 4095, 4096, 4097, 10_000} {
			for where, at := range map[string]int{"before": 0, "between": n / 2, "behind": n} {
				var all []byte
				var want []messaging.Header
				for i := range n {
					if i == at {
						all = append(all, others...)
					}
					h := messaging.Header{Name: fmt.Sprintf("x-%d", i%7), Value: fmt.Sprint(i)}
					if all = append(all, texts(packets.PropUser, h.Name, h.Value)...); i < 4096 {
						want = append(want, h)
					}
				}
				if at == n {
					all = append(all, others...)
				}
				to := &kept{}
				if _, err := io.ReadAll(reading(bytes.NewReader(packetWith(all, "value")), to)); err != nil || len(to.all) != 1 {
					t.Fatalf("%d user properties with others %s them: %d messages and %v", n, where, len(to.all), err)
				}
				m := to.all[0]
				if !slices.Equal(m.Headers, want) {
					t.Errorf("%d user properties with others %s them: the message has %d, want the first %d", n, where, len(m.Headers), len(want))
				}
				if m.ContentType != "a/b" || !m.aliased || m.Topic != "a" || m.id != 7 || string(m.Value) != "value" {
					t.Errorf("%d user properties with others %s them: a message with the ID %d to %q of the type %q, aliased %v, with %q", n, where, m.id, m.Topic, m.ContentType, m.aliased, m.Value)
				}
			}
		}
	})
}

// What a message takes of the memory is what Work gets of it, once. Beside that the client
// has its window and the list of the headers, however many user properties there are. No
// other test runs beside this one, which counts what the process makes room for.
func TestWhatAMessageTakes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const size, beside = 8 << 20, 1 << 20
		full := func(property []byte) io.Reader {
			return bytes.NewReader(packetWith(bytes.Repeat(property, size/len(property)), ""))
		}
		for _, tc := range []struct {
			name string
			from io.Reader
			most uint64
		}{
			{"a large value", oneOf(1, size), size + beside},
			{"the smallest user properties", full(texts(packets.PropUser, "", "")), beside},
			{"short user properties", full(texts(packets.PropUser, "k", "v")), beside},
			{"long user properties", full(texts(packets.PropUser, strings.Repeat("k", 1<<10), strings.Repeat("v", 1<<10))), size + beside},
			{"Content Types", full(texts(packets.PropContentType, "a/b")), beside},
			{"the longest Response Topics", full(texts(packets.PropResponseTopic, strings.Repeat("r", 65535))), beside},
		} {
			var before, after runtime.MemStats
			to := &kept{}
			w := reading(tc.from, to)
			runtime.ReadMemStats(&before)
			_, err := w.Read(make([]byte, 1))
			runtime.ReadMemStats(&after)
			if !errors.Is(err, io.EOF) || len(to.all) != 1 {
				t.Fatalf("%s: the client gets %d messages, and %v", tc.name, len(to.all), err)
			}
			if n := after.TotalAlloc - before.TotalAlloc; n > tc.most {
				t.Errorf("%s: the client made room for %d bytes, want %d at most", tc.name, n, tc.most)
			}
			runtime.KeepAlive(to)
		}
	})
}

// The client knows each property and where it ends. One that is cut short is none.
func TestWatchKnowsEachProperty(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		last := texts(packets.PropUser, "last", "1")
		for name, p := range eachProperty() {
			to := &kept{}
			if _, err := io.ReadAll(reading(bytes.NewReader(packetWith(slices.Concat(p, last), "v")), to)); err != nil || len(to.all) != 1 {
				t.Fatalf("%s: %d messages and %v", name, len(to.all), err)
			}
			m := to.all[0]
			if n := len(m.Headers); n == 0 || m.Headers[n-1] != (messaging.Header{Name: "last", Value: "1"}) || string(m.Value) != "v" {
				t.Errorf("%s: the message has %q behind it, and the value %q", name, m.Headers, m.Value)
			}
			for n := 1; n < len(p); n++ {
				to := &kept{}
				if _, err := io.ReadAll(reading(bytes.NewReader(packetWith(slices.Concat(last, p[:n]), "value")), to)); !errors.Is(err, errShort) || len(to.all) > 0 {
					t.Errorf("%d bytes of %s: %d messages and %v, want %v", n, name, len(to.all), err, errShort)
				}
			}
		}
		endless := []byte{packets.PropSubscriptionIdentifier, 0x80, 0x80, 0x80, 0x80, 1}
		if _, err := io.ReadAll(reading(bytes.NewReader(packetWith(endless, "")), &kept{})); !errors.Is(err, errEndless) {
			t.Errorf("a Subscription Identifier without an end: %v, want %v", err, errEndless)
		}
	})
}

// oddities returns properties that no publisher may send, and that some brokers pass on.
func oddities() map[string][]byte {
	return map[string][]byte{
		"texts that are not UTF-8":      slices.Concat(texts(packets.PropUser, "\xff", "\xc3"), texts(packets.PropContentType, "\xfe")),
		"a null character":              slices.Concat(texts(packets.PropUser, "\x00", "\x00"), texts(packets.PropContentType, "\x00")),
		"two Content Types":             slices.Concat(texts(packets.PropContentType, "a/b"), texts(packets.PropContentType, "c/d")),
		"two Message Expiry Intervals":  {packets.PropMessageExpiry, 0, 0, 0, 1, packets.PropMessageExpiry, 0, 0, 0, 2},
		"an unknown Payload Format":     {packets.PropPayloadFormat, 7},
		"a Response Topic for all":      texts(packets.PropResponseTopic, "answers/#"),
		"no Response Topic":             texts(packets.PropResponseTopic, ""),
		"the Subscription Identifier 0": {packets.PropSubscriptionIdentifier, 0},
	}
}

// A message that no publisher may send comes to Work as it is, whose limits decide on it.
func TestWatchTakesWhatABrokerPassesOn(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		for name, p := range oddities() {
			to := &kept{}
			if _, err := io.ReadAll(reading(bytes.NewReader(packetWith(p, "v")), to)); err != nil || len(to.all) != 1 || string(to.all[0].Value) != "v" {
				t.Errorf("%s: %d messages and %v, want the one", name, len(to.all), err)
				continue
			}
			m := to.all[0]
			switch name {
			case "texts that are not UTF-8":
				if m.ContentType != "\xfe" || !slices.Equal(m.Headers, []messaging.Header{{Name: "\xff", Value: "\xc3"}}) {
					t.Errorf("%s: the message has %q and the type %q", name, m.Headers, m.ContentType)
				}
			case "two Content Types":
				if m.ContentType != "a/b" {
					t.Errorf("%s: the message has the type %q, want the first one", name, m.ContentType)
				}
			}
		}
	})
}

// FuzzArrival holds what the client makes of a message to two other readers. The library
// takes each message that the client takes, and finds the same in it. The client takes
// each message that the reader of package packet takes, which lets nothing pass that the
// standard forbids, and finds the same in it.
func FuzzArrival(f *testing.F) {
	for _, p := range eachProperty() {
		f.Add(packetWith(p, "v")[2:], true)
	}
	for _, p := range oddities() {
		f.Add(packetWith(slices.Concat(p, texts(packets.PropUser, "last", "1")), "")[2:], true)
	}
	f.Add([]byte{0, 1, 'a', 0, '{', '}'}, false)
	f.Add([]byte{0, 1, 'a', 4, packets.PropTopicAlias, 0, 5, 1}, false)
	f.Fuzz(func(t *testing.T, body []byte, confirmed bool) {
		first := packets.PUBLISH << 4
		if confirmed {
			first |= 1 << 1
		}
		message := append(binary.AppendUvarint([]byte{first}, uint64(len(body))), body...)
		to := &kept{}
		_, err := io.ReadAll(reading(bytes.NewReader(message), to))
		strict := packet.NewReader(bytes.NewReader(message), packet.Server, packet.Limits{Packet: len(message), Head: len(message)})
		strict.SetVersion(packet.V5)
		theirs, strictErr := strict.Next()
		if err != nil {
			if strictErr == nil {
				t.Errorf("the client refuses % X: %v", message, err)
			}
			return
		}
		got := to.all[0]
		library, err := packets.ReadPacket(bytes.NewReader(message))
		if err != nil {
			t.Fatalf("the client takes % X, and the library says %v", message, err)
		}
		m, ok := library.Content.(*packets.Publish)
		if !ok || got.Topic != m.Topic || got.id != m.PacketID || !bytes.Equal(got.Value, m.Payload) || got.aliased != (m.Properties.TopicAlias != nil) {
			t.Errorf("the client makes %+v of % X, and the library %v", got, message, m)
		}
		if !slices.EqualFunc(got.Headers, m.Properties.User, func(h messaging.Header, u packets.User) bool { return h.Name == u.Key && h.Value == u.Value }) {
			t.Errorf("the client finds %q in % X, and the library %q", got.Headers, message, m.Properties.User)
		}
		if strictErr != nil {
			return
		}
		s, ok := theirs.(*packet.Publish)
		if !ok {
			t.Fatalf("% X is a %T", message, theirs)
		}
		value := make([]byte, strict.Unread())
		kind, _ := s.Properties.Text(packet.ContentType)
		if err := strict.ReadPayload(value); err != nil || got.Topic != s.Topic || got.id != s.ID || got.ContentType != kind || !bytes.Equal(got.Value, value) {
			t.Errorf("the client makes %+v of % X, and the strict reader %+v with %q, and %v", got, message, s, value, err)
		}
		var headers []messaging.Header
		for name, value := range s.Properties.User() {
			headers = append(headers, messaging.Header{Name: name, Value: value})
		}
		if !slices.Equal(got.Headers, headers) {
			t.Errorf("the client finds %q in % X, and the strict reader %q", got.Headers, message, headers)
		}
	})
}
