// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package kafka

import (
	"crypto/tls"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// testRefusals checks the reason of every message that a broker takes from
// nobody.
func testRefusals(t *testing.T, c *cluster) {
	// The topic of the consumer groups is there once somebody asks for one.
	const groups = "__consumer_offsets"
	group := kmsg.NewPtrFindCoordinatorRequest()
	group.CoordinatorKey = "suite"
	until(t, "a topic of Kafka itself", func() bool {
		_, err := c.admin.Request(t.Context(), group)
		return err == nil && c.exists(t, groups)
	})
	n := open(t, c.settings(openPort, messaging.SignIn{}))
	for _, tc := range []struct {
		topic  string
		reason messaging.Reason
	}{
		{"nowhere", messaging.ReasonUnknownTopic},
		{"no name/for a topic", messaging.ReasonUnknownTopic},
		{groups, messaging.ReasonNotAllowed},
	} {
		t.Run(tc.topic, func(t *testing.T) {
			_, err := n.send(t.Context(), message(tc.topic, "key", "a value"))
			failed(t, err, resilience.KindRefused, tc.reason)
		})
	}

	t.Run("no topic created", func(t *testing.T) {
		if c.exists(t, "nowhere") {
			t.Error("the client made the broker create the topic")
		}
		// The brokers would, for a client that asks in the usual way.
		wanted := about("wanted")
		wanted.AllowAutoTopicCreation = true
		until(t, "the broker creates a topic", func() bool {
			_, err := c.admin.Request(t.Context(), wanted)
			return err == nil && c.exists(t, "wanted")
		})
	})
}

// testOneOfBatch checks that one message that the broker never takes ends alone,
// while all the others that came with it arrive.
func testOneOfBatch(t *testing.T, c *cluster) {
	c.topic(t, "small", 1, 3, "max.message.bytes=2000")
	c.topic(t, "compacted", 1, 3, "cleanup.policy=compact")
	for _, tc := range []struct {
		topic  string
		bad    *messaging.Message
		reason messaging.Reason
	}{
		{"small", message("small", "key", strings.Repeat("x", 3000)), messaging.ReasonTooLarge},
		{"compacted", message("compacted", "", "no key"), messaging.ReasonInvalid},
	} {
		t.Run(tc.topic, func(t *testing.T) {
			// The client is not connected yet, so that they all go out together.
			n := open(t, c.settings(openPort, messaging.SignIn{}))
			var (
				all  sync.WaitGroup
				want []string
			)
			for i := range 20 {
				if i == 7 {
					all.Go(func() {
						_, err := n.send(t.Context(), tc.bad)
						failed(t, err, resilience.KindRefused, tc.reason)
					})
				}
				value := fmt.Sprintf("%03d%s", i, strings.Repeat("-", 200))
				want = append(want, value)
				all.Go(func() {
					if _, err := n.send(t.Context(), message(tc.topic, fmt.Sprint(i), value)); err != nil {
						t.Errorf("Publish(%d) = %v", i, err)
					}
				})
			}
			all.Wait()
			var got []string
			for _, r := range c.stored(t, tc.topic) {
				got = append(got, string(r.Value))
			}
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Errorf("the topic has %d records, want the %d good ones", len(got), len(want))
			}
		})
	}
}

// testQuota checks that a message fails with the quota as its reason while a
// broker holds the Node back, and that one which may go elsewhere does.
func testQuota(t *testing.T, c *cluster) {
	const user = "quota"
	c.user(t, user)
	c.topic(t, "quota", 3, 1)
	c.allow(t, user, kmsg.ACLOperationWrite, "quota")
	c.quota(t, user, taken, 1000)
	set := c.settings(securePort, basic(user, passwordOf(user), v1alpha1.MessagingMechanismSCRAMSHA256))
	set.ConnectTimeout = 5 * time.Second
	n := open(t, set)
	at := n.must(t, message("quota", "key", "a value"))
	var err error
	until(t, "a broker holds the client back", func() bool {
		_, err = n.send(t.Context(), message("quota", "key", strings.Repeat("x", 50_000)))
		return err != nil
	})
	failed(t, err, resilience.KindRefused, messaging.ReasonQuota)
	if other := n.must(t, message("quota", "", "a value")); other.Partition == at.Partition {
		t.Errorf("a message for any partition went to %d, whose broker takes none", other.Partition)
	}
}

// testPermissions checks which permissions the user of a Node needs
// (docs/architecture/07-multi-protocol.md "Kafka, NATS JetStream and MQTT").
func testPermissions(t *testing.T, c *cluster) {
	const write, describe = kmsg.ACLOperationWrite, kmsg.ACLOperationDescribe
	c.topic(t, "elsewhere", 1, 1)
	for i, tc := range []struct {
		name string
		// here are the operations on the topic, and there those on another one.
		here, there []kmsg.ACLOperation
		acks        v1alpha1.MessagingAcks
		ok          bool
	}{
		{"none", nil, nil, v1alpha1.MessagingAcksAll, false},
		{"none, acks leader", nil, nil, v1alpha1.MessagingAcksLeader, false},
		{"Describe", []kmsg.ACLOperation{describe}, nil, v1alpha1.MessagingAcksAll, false},
		{"Describe, acks leader", []kmsg.ACLOperation{describe}, nil, v1alpha1.MessagingAcksLeader, false},
		{"Describe and Write elsewhere", []kmsg.ACLOperation{describe}, []kmsg.ACLOperation{write}, v1alpha1.MessagingAcksAll, false},
		{"Write", []kmsg.ACLOperation{write}, nil, v1alpha1.MessagingAcksAll, true},
		{"Write, acks leader", []kmsg.ACLOperation{write}, nil, v1alpha1.MessagingAcksLeader, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := fmt.Sprint("permissions-", i)
			c.user(t, name)
			c.topic(t, name, 1, 1)
			for _, op := range tc.here {
				c.allow(t, name, op, name)
			}
			for _, op := range tc.there {
				c.allow(t, name, op, "elsewhere")
			}
			set := c.settings(securePort, basic(name, passwordOf(name), v1alpha1.MessagingMechanismSCRAMSHA512))
			set.Acks = tc.acks
			n := open(t, set)
			m := message(name, "key", "a value")
			if tc.ok {
				n.must(t, m)
				return
			}
			_, err := n.send(t.Context(), m)
			failed(t, err, resilience.KindRefused, messaging.ReasonNotAllowed)
			if got := c.stored(t, name); len(got) != 0 {
				t.Errorf("the topic has %d records, want none", len(got))
			}
			if all := n.told(); len(all) != 1 || !all[0].Connected {
				t.Errorf("the states are %v, want connected alone", all)
			}
		})
	}

	t.Run("later", func(t *testing.T) {
		const name = "permissions-later"
		c.user(t, name)
		c.topic(t, name, 1, 1)
		n := open(t, c.settings(securePort, basic(name, passwordOf(name), v1alpha1.MessagingMechanismSCRAMSHA512)))
		for range 2 {
			_, err := n.send(t.Context(), message(name, "key", "a value"))
			failed(t, err, resilience.KindRefused, messaging.ReasonNotAllowed)
			c.allow(t, name, write, name)
			until(t, "the client may publish", func() bool {
				_, err := n.send(t.Context(), message(name, "key", "a value"))
				return err == nil
			})
			c.forbid(t, name, write, name)
			until(t, "the client may not publish", func() bool {
				_, err := n.send(t.Context(), message(name, "key", "a value"))
				return err != nil
			})
		}
	})
}

// testSignInRefused checks what a client says that gets no connection because of
// how it signs in: to its messages, and as its state.
func testSignInRefused(t *testing.T, c *cluster) {
	const user, wrong = "refused", "a wrong one that nobody may read"
	c.user(t, user)
	other, err := pki.NewCA(pki.CAOptions{CommonName: "another CA"})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := c.ca.Client(user)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := leaf.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	var tokens atomic.Int64
	for _, tc := range []struct {
		name   string
		port   int
		in     messaging.SignIn
		change func(set *messaging.Producer)
		kind   resilience.Kind
		reason messaging.Reason
	}{
		{"PLAIN", securePort, basic(plainUser, wrong, v1alpha1.MessagingMechanismPlain), nil, resilience.KindRefused, messaging.ReasonSignIn},
		{"SCRAM-SHA-256", securePort, basic(user, wrong, v1alpha1.MessagingMechanismSCRAMSHA256), nil, resilience.KindRefused, messaging.ReasonSignIn},
		{"SCRAM-SHA-512", securePort, basic(user, wrong, v1alpha1.MessagingMechanismSCRAMSHA512), nil, resilience.KindRefused, messaging.ReasonSignIn},
		{"no such user", securePort, basic("nobody", wrong, v1alpha1.MessagingMechanismSCRAMSHA512), nil, resilience.KindRefused, messaging.ReasonSignIn},
		{"old token", securePort, bearer(user, -time.Minute, &tokens), nil, resilience.KindRefused, messaging.ReasonSignIn},
		// A Bundle can have neither of these extensions, since no broker reads them.
		{"extension with a digit in its name", securePort, extended(bearer(user, time.Hour, &tokens), map[string]string{"x1": "v"}), nil, resilience.KindRefused, messaging.ReasonSignIn},
		{"extension without a value", securePort, extended(bearer(user, time.Hour, &tokens), map[string]string{"x": ""}), nil, resilience.KindRefused, messaging.ReasonSignIn},
		{"SASL where there is none", mutualPort, basic(user, passwordOf(user), v1alpha1.MessagingMechanismSCRAMSHA512), func(set *messaging.Producer) {
			trust := set.TLS
			set.TLS = func(host string) *tls.Config {
				cfg := trust(host)
				cfg.Certificates = []tls.Certificate{cert}
				return cfg
			}
		}, resilience.KindRefused, messaging.ReasonSignIn},
		{"no certificate", mutualPort, messaging.SignIn{}, nil, resilience.KindTLS, messaging.ReasonNone},
		{"another CA", securePort, basic(user, passwordOf(user), v1alpha1.MessagingMechanismSCRAMSHA512), func(set *messaging.Producer) {
			set.TLS = func(host string) *tls.Config {
				return &tls.Config{RootCAs: other.Pool(), ServerName: host, MinVersion: tls.VersionTLS12}
			}
		}, resilience.KindTLS, messaging.ReasonNone},
		{"no SASL", securePort, messaging.SignIn{}, nil, resilience.KindConnect, messaging.ReasonNone},
		{"no TLS", securePort, messaging.SignIn{}, func(set *messaging.Producer) { set.TLS = nil }, resilience.KindConnect, messaging.ReasonNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set := c.settings(tc.port, tc.in)
			set.ConnectTimeout = 2 * time.Second
			if tc.change != nil {
				tc.change(&set)
			}
			n := open(t, set)
			until(t, "the client says how it stands", func() bool { return len(n.told()) > 0 })
			_, err := n.send(t.Context(), message("nowhere", "", "a value"))
			failed(t, err, tc.kind, tc.reason)
			t.Logf("Publish = %v", err)
			states := n.told()
			if len(states) != 1 || states[0].Connected || states[0].Err == nil || states[0].Err.Kind != tc.kind || states[0].Err.Reason != tc.reason {
				t.Errorf("the states are %v, want %v with the reason %q alone", states, tc.kind, tc.reason)
			}
			for _, what := range []any{err, errors.Unwrap(err), states} {
				if text := fmt.Sprintf("%v %+v", what, what); strings.Contains(text, wrong) || strings.Contains(text, passwordOf(user)) {
					t.Errorf("%q shows the password", text)
				}
			}
		})
	}
}
