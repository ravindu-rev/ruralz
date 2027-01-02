// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package kafka

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/kafka"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestKafka runs the client against each release.
func TestKafka(t *testing.T) {
	for _, r := range releases() {
		t.Run(r.name, func(t *testing.T) {
			c := startCluster(t, r)
			for _, tc := range []struct {
				name string
				run  func(t *testing.T, c *cluster)
			}{
				{"publish", testPublish},
				{"partitions", testPartitions},
				{"refusals", testRefusals},
				{"one of a batch", testOneOfBatch},
				{"quota", testQuota},
				{"permissions", testPermissions},
				{"sign-in refused", testSignInRefused},
				{"sign-in again", testSignInAgain},
				{"topic again", testTopicAgain},
				{"consume", testConsume},
				{"leaders move", testLeadersMove},
				{"brokers leave a group", testBrokersLeaveAGroup},
				// The last one takes all brokers away.
				{"brokers away", testBrokersAway},
			} {
				t.Run(tc.name, func(t *testing.T) { tc.run(t, c) })
			}
		})
	}
}

// node is the client of a Node.
type node struct {
	messaging.Publisher
	// dials counts its connections.
	dials atomic.Int64

	mu     sync.Mutex
	states []messaging.State
}

// settings returns those of a client that signs in by in to the brokers at port,
// where TLS needs no certificate of the client.
func (c *cluster) settings(port int, in messaging.SignIn) messaging.Producer {
	set := messaging.Producer{
		Connection: messaging.Connection{
			Addresses:        addresses(port),
			Dial:             c.dial,
			ConnectTimeout:   15 * time.Second,
			HandshakeTimeout: 15 * time.Second,
			SignIn:           in,
			Node:             "node-1",
			Clock:            clock.Real(),
		},
		Acks:           v1alpha1.MessagingAcksAll,
		MaxValueBytes:  1 << 20,
		Compression:    v1alpha1.MessagingCompressionNone,
		Partitioner:    v1alpha1.MessagingPartitionerKeyHash,
		Repeats:        2,
		RequestTimeout: 15 * time.Second,
		Timeout:        45 * time.Second,
	}
	if port != openPort {
		set.TLS = func(host string) *tls.Config {
			return &tls.Config{RootCAs: c.ca.Pool(), ServerName: host, MinVersion: tls.VersionTLS12}
		}
	}
	return set
}

// open opens a client, which the end of t closes.
func open(t *testing.T, set messaging.Producer) *node {
	t.Helper()
	n := &node{}
	dial := set.Dial
	set.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err == nil {
			n.dials.Add(1)
		}
		return conn, err
	}
	set.OnState = func(s messaging.State) {
		n.mu.Lock()
		defer n.mu.Unlock()
		n.states = append(n.states, s)
	}
	pub, err := kafka.Open(set)
	if err != nil {
		t.Fatalf("Open = %v", err)
	}
	n.Publisher = pub
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), patience)
		defer cancel()
		pub.Close(ctx)
	})
	return n
}

// told returns the states of the client so far.
func (n *node) told() []messaging.State {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.states)
}

// send publishes m and returns how that ended, once the client has released it.
func (n *node) send(ctx context.Context, m *messaging.Message) (messaging.Receipt, error) {
	released := make(chan struct{})
	at, err := n.Publish(ctx, m, func() { close(released) })
	<-released
	return at, err
}

// must is send for a message that has to arrive.
func (n *node) must(t *testing.T, m *messaging.Message) messaging.Receipt {
	t.Helper()
	at, err := n.send(t.Context(), m)
	if err != nil {
		t.Fatalf("Publish(%s, %q, %.20q) = %v", m.Topic, m.Key, m.Value, err)
	}
	return at
}

// message returns a message; an empty key is none.
func message(topic, key, value string) *messaging.Message {
	m := &messaging.Message{Topic: topic, Value: []byte(value)}
	if key != "" {
		m.Key = []byte(key)
	}
	return m
}

// failed reports an error that is not of that kind and reason.
func failed(t *testing.T, err error, kind resilience.Kind, reason messaging.Reason) {
	t.Helper()
	if e, ok := errors.AsType[*messaging.Error](err); !ok || e.Kind != kind || e.Reason != reason {
		t.Errorf("Publish = %v, want %v with the reason %q", err, kind, reason)
	}
}

// basic returns the sign-in of user by mechanism with password.
func basic(user, password string, mechanism v1alpha1.MessagingMechanism) messaging.SignIn {
	return messaging.SignIn{Basic: &messaging.Basic{Username: user, Password: secret.NewValue([]byte(password)), Mechanism: mechanism}}
}

// token returns an access token of user that holds for so long. Nobody signed it.
func token(user string, holds time.Duration) string {
	part := func(v map[string]any) string {
		b, err := json.Marshal(v)
		if err != nil {
			panic(err)
		}
		return base64.RawURLEncoding.EncodeToString(b)
	}
	now := time.Now()
	return part(map[string]any{"alg": "none"}) + "." +
		part(map[string]any{"sub": user, "iat": now.Unix(), "exp": float64(now.Add(holds).UnixMilli()) / 1000}) + "."
}

// bearer returns the sign-in of user by access tokens that hold for so long, and
// counts them in made.
func bearer(user string, holds time.Duration, made *atomic.Int64) messaging.SignIn {
	return messaging.SignIn{AccessToken: func(context.Context) (string, error) {
		made.Add(1)
		return token(user, holds), nil
	}}
}

// extended returns in with SASL extensions beside its access token.
func extended(in messaging.SignIn, extensions map[string]string) messaging.SignIn {
	in.Extensions = extensions
	return in
}
