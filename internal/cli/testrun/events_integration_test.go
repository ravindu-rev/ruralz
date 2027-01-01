// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && unix

package testrun

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl/scram"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// recordsOf returns what topic, which has one partition, holds by now. A client with opts reads it.
func recordsOf(t *testing.T, topic string, opts ...kgo.Opt) []*kgo.Record {
	t.Helper()
	cl, err := kgo.NewClient(append(opts, kgo.DefaultProduceTopic(topic), kgo.ConsumeTopics(topic), kgo.ConsumeStartOffset(kgo.NewOffset().AtStart()))...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cl.Close)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	// What the topic has before this one came from the cases.
	if err := cl.ProduceSync(ctx, kgo.StringRecord("the last one")).FirstErr(); err != nil {
		t.Fatal(err)
	}
	var got []*kgo.Record
	for len(got) == 0 || string(got[len(got)-1].Value) != "the last one" {
		fetched := cl.PollFetches(ctx)
		if err := fetched.Err(); err != nil {
			t.Fatal(err)
		}
		got = append(got, fetched.Records()...)
	}
	return got[:len(got)-1]
}

// kafkaWith starts a Kafka with topic inside the test. It returns the address of its broker and what
// returns the records that the topic holds by then.
func kafkaWith(t *testing.T, topic string) (address string, records func() []*kgo.Record) {
	t.Helper()
	cluster, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(1, topic))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cluster.Close)
	address = cluster.ListenAddrs()[0]
	return address, func() []*kgo.Record { return recordsOf(t, topic, kgo.SeedBrokers(address)) }
}

// TestEventsCases checks that the cases beside the example Bundle that publishes to
// Kafka pass against it, run as docs/architecture/07-multi-protocol.md "Events example
// Bundle" has an operator run them, and that the topic has the event then. The brokers
// are a cluster inside the test, and the key of the Consumer is one of the test.
func TestEventsCases(t *testing.T) {
	builtRuralzd.NeedServed(t, milestone.Item{Milestone: 4, Track: milestone.EventPublishing})
	const (
		topic         = "shop.order-events"
		user, service = "ruralz", "parcel-service"
		key, password = "key-of-the-parcel-service", "password-of-the-nodes"
	)
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Server("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	trusted, err := leaf.ServerTLS(nil)
	if err != nil {
		t.Fatal(err)
	}
	cluster, err := kfake.NewCluster(kfake.NumBrokers(2), kfake.SeedTopics(1, topic), kfake.TLS(trusted),
		kfake.EnableSASL(), kfake.Superuser("SCRAM-SHA-512", user, password))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cluster.Close)

	dir, brokers, sum := t.TempDir(), cluster.ListenAddrs(), sha256.Sum256([]byte(key))
	bundle := copied(t, dir, "events-bundle", "kafka-0.shop.svc:9093", brokers[0], "kafka-1.shop.svc:9093", brokers[1],
		"01b633a74f696ddf7e5ff1012bf2563121be70252e41990d91f27a66a34c7b57", hex.EncodeToString(sum[:]))
	cases := copied(t, dir, "tests/events.yaml")
	write(t, dir, "tests/"+service+".key", key)
	write(t, dir, "ca.pem", string(ca.CertPEM))
	overrides := write(t, dir, "overrides.yaml", "file:/etc/ruralz/kafka/ca.crt: ca.pem\n")
	code, stdout, stderr := runCases(t, []string{"RURALZ_SECRET_KAFKA_PASSWORD=" + password}, bundle, "--secret-overrides", overrides, cases)
	if code != command.ExitOK || !strings.Contains(stdout, "4/4 cases passed\n") {
		t.Fatalf("exit %d, want 0 with every case passed\n--- stdout ---\n%s\n--- stderr ---\n%s", code, stdout, stderr)
	}

	got := recordsOf(t, topic, kgo.SeedBrokers(brokers...), kgo.DialTLSConfig(&tls.Config{RootCAs: ca.Pool(), MinVersion: tls.VersionTLS12}),
		kgo.SASL(scram.Auth{User: user, Pass: password}.AsSha512Mechanism()))
	if len(got) != 1 {
		t.Fatalf("the topic has %d records, want one event", len(got))
	}
	event, headers := got[0], map[string]string{}
	for _, h := range got[0].Headers {
		headers[h.Key] = string(h.Value)
	}
	delete(headers, "traceparent")
	want := map[string]string{"content-type": "application/json", "partner": service, "ruralz-message-id": service + ":tour-17"}
	if string(event.Key) != "4711" || string(event.Value) != `{"orderId":4711,"state":"shipped"}` || !maps.Equal(headers, want) {
		t.Errorf("the event has the key %q, the value %q and the headers %v, want %v", event.Key, event.Value, headers, want)
	}
}
