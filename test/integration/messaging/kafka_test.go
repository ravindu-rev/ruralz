// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package messaging

import (
	"context"
	"crypto/pbkdf2"
	"crypto/sha512"
	"crypto/tls"
	"net"
	"slices"
	"strings"
	"testing"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/testkit/brokerimage"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// scramSHA512 is the number of the SASL mechanism among those of a password.
const scramSHA512 = 2

// kafkaOperator asks the broker by a listener without TLS and without a sign-in.
type kafkaOperator struct {
	dial func(ctx context.Context, network, _ string) (net.Conn, error)
	// client writes each record to the partition that the record names.
	client *kgo.Client
	// rounds is how often the last password was hashed, another number for each, by
	// which the broker tells them apart.
	rounds int32
}

// startKafka runs one broker that is its own controller.
func startKafka(t *testing.T, leaf *pki.Leaf, _ *tls.Config, front string) (operator, string) {
	t.Helper()
	ctr := contain(t, brokerimage.Kafka, map[string]string{
		"/etc/kafka/secrets/broker.pem": string(leaf.KeyPEM) + string(leaf.ChainPEM),
		"/mnt/shared/config/server.properties": strings.Join([]string{
			"process.roles=broker,controller",
			"node.id=1",
			"controller.quorum.voters=1@localhost:9093",
			"controller.listener.names=CONTROLLER",
			"listeners=OPEN://:9092,CONTROLLER://:9093,SECURE://:9095",
			"advertised.listeners=OPEN://localhost:9092,SECURE://" + front,
			"listener.security.protocol.map=OPEN:PLAINTEXT,CONTROLLER:PLAINTEXT,SECURE:SASL_SSL",
			"inter.broker.listener.name=OPEN",
			"log.dirs=/tmp/kafka",
			"ssl.keystore.type=PEM",
			"ssl.keystore.location=/etc/kafka/secrets/broker.pem",
			"listener.name.secure.sasl.enabled.mechanisms=SCRAM-SHA-512",
			"listener.name.secure.scram-sha-512.sasl.jaas.config=org.apache.kafka.common.security.scram.ScramLoginModule required;",
			"offsets.topic.num.partitions=1",
			"offsets.topic.replication.factor=1",
			// A group waits for further members by default before it begins.
			"group.initial.rebalance.delay.ms=0",
			// By default the cleaner takes half of the heap.
			"log.cleaner.dedupe.buffer.size=2097152",
			"",
		}, "\n"),
	}, []string{"9092/tcp", "9095/tcp"},
		testcontainers.WithEnv(map[string]string{"KAFKA_HEAP_OPTS": "-Xms256m -Xmx256m"}),
		testcontainers.WithWaitStrategyAndDeadline(startTimeout, wait.ForLog("Kafka Server started").WithStartupTimeout(startTimeout)))
	open := endpoint(t, ctr, "9092/tcp")
	k := &kafkaOperator{rounds: 4096, dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, network, open)
	}}
	k.client = k.connect(t, kgo.RecordPartitioner(kgo.ManualPartitioner()))
	return k, endpoint(t, ctr, "9095/tcp")
}

// connect returns a client until t ends.
func (k *kafkaOperator) connect(t *testing.T, opts ...kgo.Opt) *kgo.Client {
	t.Helper()
	cl, err := kgo.NewClient(append(opts, kgo.SeedBrokers("localhost:9092"), kgo.Dialer(k.dial), kgo.DisableClientMetrics(), kgo.RetryTimeout(patience))...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cl.Close)
	return cl
}

// ask sends req to the broker.
func (k *kafkaOperator) ask(t *testing.T, req kmsg.Request) kmsg.Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	resp, err := k.client.Request(ctx, req)
	if err != nil {
		t.Fatalf("%s: %v", kmsg.NameForKey(req.Key()), err)
	}
	return resp
}

func (k *kafkaOperator) password(t *testing.T, value string) {
	t.Helper()
	k.rounds++
	salt := []byte("the salt of the node")
	salted, err := pbkdf2.Key(sha512.New, value, salt, int(k.rounds), sha512.Size)
	if err != nil {
		t.Fatal(err)
	}
	one := kmsg.NewAlterUserSCRAMCredentialsRequestUpsertion()
	one.Name, one.Mechanism, one.Iterations, one.Salt, one.SaltedPassword = nodeUser, scramSHA512, k.rounds, salt, salted
	req := kmsg.NewPtrAlterUserSCRAMCredentialsRequest()
	req.Upsertions = append(req.Upsertions, one)
	for _, a := range k.ask(t, req).(*kmsg.AlterUserSCRAMCredentialsResponse).Results {
		if err := kerr.ErrorForCode(a.ErrorCode); err != nil {
			t.Fatalf("another password: %v", err)
		}
	}
	until(t, "another password", func() bool {
		all := k.ask(t, kmsg.NewPtrDescribeUserSCRAMCredentialsRequest()).(*kmsg.DescribeUserSCRAMCredentialsResponse).Results
		return len(all) == 1 && len(all[0].CredentialInfos) == 1 && all[0].CredentialInfos[0].Iterations == k.rounds
	})
}

func (k *kafkaOperator) create(t *testing.T, _ string, partitions int, topics ...string) {
	t.Helper()
	req := kmsg.NewPtrCreateTopicsRequest()
	for _, name := range topics {
		topic := kmsg.NewCreateTopicsRequestTopic()
		topic.Topic, topic.NumPartitions, topic.ReplicationFactor = name, int32(partitions), 1 //nolint:gosec // G115: a handful.
		req.Topics = append(req.Topics, topic)
	}
	for _, a := range k.ask(t, req).(*kmsg.CreateTopicsResponse).Topics {
		if err := kerr.ErrorForCode(a.ErrorCode); err != nil {
			t.Fatalf("create %s: %v", a.Topic, err)
		}
	}
	for _, name := range topics {
		until(t, "the leaders of "+name, func() bool {
			about := kmsg.NewMetadataRequestTopic()
			about.Topic = &name
			req := kmsg.NewPtrMetadataRequest()
			req.AllowAutoTopicCreation = false
			req.Topics = append(req.Topics, about)
			a := k.ask(t, req).(*kmsg.MetadataResponse).Topics[0]
			return a.ErrorCode == 0 && len(a.Partitions) == partitions && !slices.ContainsFunc(a.Partitions, func(p kmsg.MetadataResponseTopicPartition) bool {
				return p.ErrorCode != 0 || p.Leader != 1
			})
		})
	}
}

func (k *kafkaOperator) publish(t *testing.T, m message) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	r := &kgo.Record{Topic: m.topic, Partition: int32(m.partition)} //nolint:gosec // G115: a handful.
	if !m.null {
		r.Value = []byte(m.value)
	}
	if m.key != "" {
		r.Key = []byte(m.key)
	}
	for name, value := range m.headers {
		r.Headers = append(r.Headers, kgo.RecordHeader{Key: name, Value: []byte(value)})
	}
	if m.id != "" {
		r.Headers = append(r.Headers, kgo.RecordHeader{Key: idHeader, Value: []byte(m.id)})
	}
	if err := k.client.ProduceSync(ctx, r).FirstErr(); err != nil {
		t.Fatalf("publish to %s: %v", m.topic, err)
	}
}

func (k *kafkaOperator) read(t *testing.T, name string) <-chan message {
	t.Helper()
	cl := k.connect(t, kgo.ConsumeTopics(name), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	return reading(t, func(ctx context.Context, give func(message)) {
		for ctx.Err() == nil {
			cl.PollFetches(ctx).EachRecord(func(r *kgo.Record) {
				m := message{topic: r.Topic, key: string(r.Key), value: string(r.Value), null: r.Value == nil, headers: map[string]string{}}
				if r.Key != nil && len(r.Key) == 0 {
					t.Errorf("there came a record with a key of no bytes, want none or some")
				}
				for _, h := range r.Headers {
					m.header(h.Key, string(h.Value), idHeader)
				}
				give(m)
			})
		}
	})
}
