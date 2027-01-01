// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestRecord checks what a broker stores for a message.
func TestRecord(t *testing.T) {
	bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
		r.open()
		now := time.Now().UnixMilli()
		for _, m := range []*messaging.Message{
			{Topic: "orders", Key: []byte("k"), Value: []byte("v"), Headers: []messaging.Header{{Name: "b", Value: "2"}, {Name: "a", Value: ""}, {Name: "b", Value: "ü"}}, ID: "id-1"},
			{Topic: "orders", Key: []byte{}, Value: nil},
			{Topic: "orders", Value: []byte{}},
			{Topic: "orders", Key: []byte("k"), Null: true, Headers: []messaging.Header{{Name: "a", Value: "1"}}, ID: "id-4"},
		} {
			if err := r.publish(t.Context(), m).end(); err != nil {
				t.Fatalf("Publish = %v", err)
			}
		}
		got := r.stored()
		if len(got) != 4 {
			t.Fatalf("%d records, want 4", len(got))
		}
		first := got[0]
		if string(first.Key) != "k" || string(first.Value) != "v" || first.Timestamp.UnixMilli() != now {
			t.Errorf("record = %s: %s at %v, want the key, the value and the time of the publish", first.Key, first.Value, first.Timestamp)
		}
		var headers []string
		for _, h := range first.Headers {
			if h.Value == nil {
				t.Errorf("the value of the header %s is null", h.Key)
			}
			headers = append(headers, h.Key+"="+string(h.Value))
		}
		if want := []string{"b=2", "a=", "b=ü", "ruralz-message-id=id-1"}; !slices.Equal(headers, want) {
			t.Errorf("headers = %q, want %q", headers, want)
		}
		if got[1].Key == nil || len(got[1].Key) != 0 || got[1].Value == nil || len(got[1].Headers) != 0 {
			t.Errorf("record = %#v, want an empty key, an empty value and no header", got[1])
		}
		if got[2].Key != nil || got[2].Value == nil {
			t.Errorf("record = %#v, want no key and an empty value", got[2])
		}
		if last := got[3]; last.Value != nil || string(last.Key) != "k" || len(last.Headers) != 2 {
			t.Errorf("record = %#v, want a key, two headers and no value", last)
		}
	})
}

// TestClientID checks that every request names the Node by the client.id that
// one quota can hold for.
func TestClientID(t *testing.T) {
	bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
		var (
			mu  sync.Mutex
			ids = map[string]int{}
		)
		r.net.sniff = func(_ string, request []byte) {
			n := int(binary.BigEndian.Uint16(request[12:]))
			mu.Lock()
			defer mu.Unlock()
			ids[string(request[14:14+n])]++
		}
		r.open()
		r.must("orders", "", "v")
		mu.Lock()
		defer mu.Unlock()
		if len(ids) != 1 || ids["ruralz"] == 0 {
			t.Errorf("the requests came from %v, want ruralz alone", ids)
		}
	})
}

// TestAcks checks what each setting of acks asks of the broker and tells of it.
func TestAcks(t *testing.T) {
	for _, tc := range []struct {
		acks       v1alpha1.MessagingAcks
		want       int16
		idempotent bool
		stored     bool
	}{
		{v1alpha1.MessagingAcksAll, -1, true, true},
		{v1alpha1.MessagingAcksLeader, 1, false, true},
		{v1alpha1.MessagingAcksNone, 0, false, false},
	} {
		t.Run(string(tc.acks), func(t *testing.T) {
			bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
				r.set.Acks = tc.acks
				var got []*kmsg.ProduceRequest
				r.watchRequests(kmsg.Produce, func(req kmsg.Request) { got = append(got, req.(*kmsg.ProduceRequest)) })
				asked := 0
				r.watchRequests(kmsg.InitProducerID, func(kmsg.Request) { asked++ })
				r.open()
				for i := range 3 {
					want := messaging.Receipt{}
					if tc.stored {
						want = messaging.Receipt{Stored: true, Partition: 0, Offset: int64(i)}
					}
					if s := r.must("orders", "k", fmt.Sprint(i)); s.receipt != want {
						t.Errorf("receipt %d = %+v, want %+v", i, s.receipt, want)
					}
				}
				r.settled()
				if n := len(r.stored()); n != 3 {
					t.Errorf("%d records are stored, want 3", n)
				}
				for i, req := range got {
					var b kmsg.RecordBatch
					if err := b.ReadFrom(req.Topics[0].Partitions[0].Records); err != nil {
						t.Fatal(err)
					}
					if req.Acks != tc.want || (b.ProducerID >= 0) != tc.idempotent || tc.idempotent && int(b.FirstSequence) != i {
						t.Errorf("request %d has acks %d, producer %d and sequence %d", i, req.Acks, b.ProducerID, b.FirstSequence)
					}
				}
				if (asked == 1) != tc.idempotent {
					t.Errorf("the client asked for %d producer IDs", asked)
				}
			})
		})
	}
}

// TestGoesOutAtOnce checks that a message waits for no other one.
func TestGoesOutAtOnce(t *testing.T) {
	bubble(t, 1, topics(3, "orders"), func(t *testing.T, r *rig) {
		r.open()
		for range 50 {
			if s := r.must("orders", "", "v"); s.took != 0 {
				t.Fatalf("a message took %v between two others", s.took)
			}
		}
	})
}

// TestCompression checks that a batch goes out with the codec of the Upstream,
// and as it is where that is shorter.
func TestCompression(t *testing.T) {
	noise := make([]byte, 300)
	source := rand.NewChaCha8([32]byte{})
	_, _ = source.Read(noise)
	for _, tc := range []struct {
		compression v1alpha1.MessagingCompression
		codec       int16
	}{
		{v1alpha1.MessagingCompressionNone, 0},
		{v1alpha1.MessagingCompressionGzip, 1},
		{v1alpha1.MessagingCompressionSnappy, 2},
		{v1alpha1.MessagingCompressionLZ4, 3},
		{v1alpha1.MessagingCompressionZstd, 4},
	} {
		t.Run(string(tc.compression), func(t *testing.T) {
			// Not in a bubble: a decoder of zstd closes its channels when it is
			// collected, which can be after the bubble has ended.
			r := newRig(t, 1, topics(1, "orders"))
			r.set.Compression = tc.compression
			var codecs []int16
			r.watchRequests(kmsg.Produce, func(req kmsg.Request) {
				records := req.(*kmsg.ProduceRequest).Topics[0].Partitions[0].Records
				codecs = append(codecs, int16(binary.BigEndian.Uint16(records[21:])&7))
			})
			r.open()
			long := strings.Repeat("event ", 1000)
			r.must("orders", "", long)
			r.must("orders", "", string(noise))
			if got := values(r.stored()); !slices.Equal(got, []string{long, string(noise)}) {
				t.Errorf("the values changed on their way")
			}
			if want := []int16{tc.codec, 0}; !slices.Equal(codecs, want) {
				t.Errorf("codecs = %v, want %v: the second batch is shorter without one", codecs, want)
			}
		})
	}
}

// TestLargeMessages checks that a message of any size that the Upstream allows
// goes out, alone where it is larger than a batch.
func TestLargeMessages(t *testing.T) {
	opts := append(topics(1, "orders"), kfake.BrokerConfigs(map[string]string{"message.max.bytes": "9000000"}))
	bubble(t, 1, opts, func(t *testing.T, r *rig) {
		r.set.MaxValueBytes = 8 << 20
		r.open()
		r.must("orders", "", "first")
		r.net.hush(true)
		var all []*sent
		for _, n := range []int{10, 8 << 20, 600_000, 600_000, 20} {
			all = append(all, r.publish(t.Context(), message("orders", "k", strings.Repeat("x", n))))
			time.Sleep(time.Millisecond)
		}
		r.net.hush(false)
		for i, s := range all {
			if err := s.end(); err != nil {
				t.Errorf("message %d: %v", i, err)
			}
		}
		var sizes []int
		for _, x := range r.stored()[1:] {
			sizes = append(sizes, len(x.Value))
		}
		if want := []int{10, 8 << 20, 600_000, 600_000, 20}; !slices.Equal(sizes, want) {
			t.Errorf("sizes = %v, want %v", sizes, want)
		}
	})
}

// TestRecordSize checks that the size that bounds a batch is never below what its
// records take.
func TestRecordSize(t *testing.T) {
	for _, m := range []*messaging.Message{
		{},
		{Key: []byte{}, Value: []byte("v")},
		{Key: []byte("k"), Null: true, Headers: []messaging.Header{{Name: "a", Value: "b"}}},
		{Key: bytes.Repeat([]byte("k"), 70_000), Value: bytes.Repeat([]byte("v"), 3<<20), ID: strings.Repeat("i", 9000)},
		{Headers: []messaging.Header{{Name: "a", Value: "b"}, {Name: strings.Repeat("n", 256), Value: strings.Repeat("v", 20_000)}}, ID: "id"},
	} {
		// The second offset and the time difference take the most bytes that they can.
		got := len(appendRecord(nil, m, -1<<62, 1<<30))
		if most := sizeOf(m); got > most || most-got > 60+10*len(m.Headers) {
			t.Errorf("sizeOf = %d for a record of %d bytes", most, got)
		}
	}
}

// TestTooLargeForAnyBroker checks that a record over the largest request is
// refused before it goes out.
func TestTooLargeForAnyBroker(t *testing.T) {
	p := &publisher{}
	why := p.add(&record{size: maxRecordBytes + 1})
	if why == nil || why.Kind != resilience.KindRefused || why.Reason != messaging.ReasonTooLarge || !why.Final() {
		t.Errorf("add = %v, want a refusal for good", why)
	}
}
