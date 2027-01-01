// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package kafka

import (
	"bytes"
	"crypto/tls"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/brokermsg"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// testPublish checks that a record arrives as it was sent, and where the receipt
// says, for every way to sign in, every compression and every kind of
// confirmation.
func testPublish(t *testing.T, c *cluster) {
	const scram, bearerUser = "scram", "bearer"
	c.user(t, scram)
	leaf, err := c.ca.Client("node-1")
	if err != nil {
		t.Fatal(err)
	}
	// The user of a certificate goes by its whole subject.
	certificate := leaf.Cert.Subject.String()
	cert, err := leaf.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	var tokens atomic.Int64
	for _, tc := range []struct {
		name        string
		port        int
		user        string
		in          messaging.SignIn
		compression v1alpha1.MessagingCompression
		codec       uint8
		acks        v1alpha1.MessagingAcks
	}{
		{"none", openPort, "", messaging.SignIn{}, v1alpha1.MessagingCompressionNone, 0, v1alpha1.MessagingAcksAll},
		{"certificate", mutualPort, certificate, messaging.SignIn{}, v1alpha1.MessagingCompressionGzip, 1, v1alpha1.MessagingAcksAll},
		{
			"PLAIN", securePort, plainUser, basic(plainUser, passwordOf(plainUser), v1alpha1.MessagingMechanismPlain),
			v1alpha1.MessagingCompressionSnappy, 2, v1alpha1.MessagingAcksAll,
		},
		{
			"SCRAM-SHA-256", securePort, scram, basic(scram, passwordOf(scram), v1alpha1.MessagingMechanismSCRAMSHA256),
			v1alpha1.MessagingCompressionLZ4, 3, v1alpha1.MessagingAcksLeader,
		},
		{
			"SCRAM-SHA-512", securePort, scram, basic(scram, passwordOf(scram), v1alpha1.MessagingMechanismSCRAMSHA512),
			v1alpha1.MessagingCompressionZstd, 4, v1alpha1.MessagingAcksAll,
		},
		{
			"OAUTHBEARER", securePort, bearerUser, bearer(bearerUser, time.Hour, &tokens),
			v1alpha1.MessagingCompressionNone, 0, v1alpha1.MessagingAcksNone,
		},
		{
			"OAUTHBEARER-extensions", securePort, bearerUser, extended(bearer(bearerUser, time.Hour, &tokens), map[string]string{
				"logicalCluster": "lkc-1a2b3c", "Auth": "a=b, c\t\r\n", "x": strings.Repeat("~", brokermsg.MaxExtensionValue),
			}),
			v1alpha1.MessagingCompressionNone, 0, v1alpha1.MessagingAcksAll,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			topic := "publish-" + strings.ToLower(tc.name)
			c.topic(t, topic, 3, 3)
			if tc.user != "" {
				c.allow(t, tc.user, kmsg.ACLOperationWrite, topic)
			}
			set := c.settings(tc.port, tc.in)
			set.Compression, set.Acks = tc.compression, tc.acks
			if tc.user == certificate {
				trust := set.TLS
				set.TLS = func(host string) *tls.Config {
					cfg := trust(host)
					cfg.Certificates = []tls.Certificate{cert}
					return cfg
				}
			}
			n := open(t, set)
			sent := map[string]*messaging.Message{
				"no key": {Key: nil, Value: []byte("a value")},
				"an empty key": {Key: []byte{}, Value: []byte("a value"), Headers: []messaging.Header{
					{Name: "content-type", Value: "text/plain"}, {Name: "x", Value: "1"}, {Name: "x", Value: ""}, {Name: "content-type", Value: "ünï"},
				}},
				"no value": {Key: []byte("a\x00\xff")},
				"large":    {Key: []byte("large"), Value: bytes.Repeat([]byte("words that repeat "), 50_000)},
			}
			begun := time.Now().Truncate(time.Millisecond)
			told := map[string]messaging.Receipt{}
			for id, m := range sent {
				m.Topic, m.ID = topic, id
				told[id] = n.must(t, m)
			}
			var got []*kgo.Record
			// Without a confirmation they may still be under way.
			until(t, "every message stored", func() bool {
				got = c.stored(t, topic)
				return len(got) >= len(sent)
			})
			if len(got) != len(sent) {
				t.Errorf("the topic has %d records, want %d", len(got), len(sent))
			}
			for _, r := range got {
				id := string(r.Headers[len(r.Headers)-1].Value)
				m := sent[id]
				if m == nil {
					t.Errorf("a record has the ID %q", id)
					continue
				}
				if (r.Key == nil) != (m.Key == nil) || !bytes.Equal(r.Key, m.Key) {
					t.Errorf("%s: the key is %q, want %q", id, r.Key, m.Key)
				}
				if r.Value == nil || !bytes.Equal(r.Value, m.Value) {
					t.Errorf("%s: the value has %d bytes, want %d", id, len(r.Value), len(m.Value))
				}
				want := make([]string, 0, len(m.Headers)+1)
				for _, h := range append(slices.Clone(m.Headers), messaging.Header{Name: "ruralz-message-id", Value: id}) {
					want = append(want, h.Name+": "+h.Value)
				}
				var headers []string
				for _, h := range r.Headers {
					headers = append(headers, h.Key+": "+string(h.Value))
				}
				if !slices.Equal(headers, want) {
					t.Errorf("%s: the headers are %q, want %q", id, headers, want)
				}
				if r.Timestamp.Before(begun) || r.Timestamp.After(time.Now()) {
					t.Errorf("%s: the time is %v, want one from %v on", id, r.Timestamp, begun)
				}
				at := messaging.Receipt{Stored: true, Partition: r.Partition, Offset: r.Offset}
				if tc.acks == v1alpha1.MessagingAcksNone {
					at = messaging.Receipt{}
				}
				if told[id] != at {
					t.Errorf("%s: the receipt is %+v, want %+v", id, told[id], at)
				}
				if codec := r.Attrs.CompressionType(); id == "large" && codec != tc.codec {
					t.Errorf("%s: the codec is %d, want %d", id, codec, tc.codec)
				}
			}
			if all := n.told(); len(all) != 1 || !all[0].Connected {
				t.Errorf("the states are %v, want connected alone", all)
			}
		})
	}
	if tokens.Load() == 0 {
		t.Error("nobody asked for an access token")
	}
}

// testPartitions checks that a key has the partition that Kafka's own producer
// gives it.
func testPartitions(t *testing.T, c *cluster) {
	const partitions = 7
	c.topic(t, "theirs", partitions, 1)
	c.topic(t, "ours", partitions, 1)
	var (
		keys  []string
		lines strings.Builder
	)
	for i := range 300 {
		// Of every length modulo four, and not of ASCII alone.
		key := strings.Repeat("é", i%3) + strconv.Itoa(i) + strings.Repeat("~", i%11)
		keys = append(keys, key)
		fmt.Fprintf(&lines, "%s=%d\n", key, i)
	}
	const path = "/tmp/keyed"
	if err := c.brokers[0].CopyToContainer(t.Context(), []byte(lines.String()), path, 0o644); err != nil {
		t.Fatal(err)
	}
	c.run(t, "/opt/kafka/bin/kafka-console-producer.sh --bootstrap-server "+addresses(openPort)[0]+
		" --topic theirs --property parse.key=true --property key.separator== < "+path)
	want := map[string]int32{}
	for _, r := range c.stored(t, "theirs") {
		want[string(r.Key)] = r.Partition
	}
	if len(want) != len(keys) {
		t.Fatalf("Kafka's own producer stored %d keys, want %d", len(want), len(keys))
	}
	n := open(t, c.settings(openPort, messaging.SignIn{}))
	for _, key := range keys {
		if at := n.must(t, message("ours", key, "a value")); at.Partition != want[key] {
			t.Errorf("the key %q has partition %d, want %d", key, at.Partition, want[key])
		}
	}
}

// testTopicAgain checks that the client notices when somebody deletes a topic and
// creates it again, with and without a message in between.
func testTopicAgain(t *testing.T, c *cluster) {
	const topic = "again"
	n := open(t, c.settings(openPort, messaging.SignIn{}))
	// send publishes one message more for each of some keys and checks that the
	// topic has them all.
	send := func(round string) {
		t.Helper()
		var want []string
		for i := range 20 {
			value := fmt.Sprint(round, " ", i)
			want = append(want, value)
			n.must(t, message(topic, strconv.Itoa(i), value))
		}
		var got []string
		for _, r := range c.stored(t, topic) {
			got = append(got, string(r.Value))
		}
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("the topic has %q, want %q", got, want)
		}
	}
	c.topic(t, topic, 2, 3)
	send("first")
	c.remove(t, topic)
	c.topic(t, topic, 2, 3)
	send("second")
	c.remove(t, topic)
	_, err := n.send(t.Context(), message(topic, "1", "nowhere"))
	failed(t, err, resilience.KindRefused, messaging.ReasonUnknownTopic)
	c.topic(t, topic, 5, 3)
	// For a moment the client refuses the topic by itself.
	until(t, "the client sees the topic", func() bool {
		_, err = n.send(t.Context(), message(topic, "", "first again"))
		return err == nil
	})
	if got := c.stored(t, topic); len(got) != 1 {
		t.Errorf("the topic has %d records, want 1", len(got))
	}
}
