// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// source returns the Config of an Upstream that only event sources read.
func source(u *v1alpha1.Upstream) Config { return Config{Upstream: u, Read: true, ReadOnly: true} }

// way returns the way of the event sources to the brokers of the Upstream name.
func (f *brokers) way(s *Set, name string) snapshot.BrokerWay {
	f.t.Helper()
	w, ok := s.SourceWay(name)
	if !ok {
		f.t.Fatalf("no event source reads the Upstream %q", name)
	}
	return w
}

// lease returns what one consumer on the way w connects with, and a function that says how
// often the lease was told of another value since the last call.
func (f *brokers) lease(w snapshot.BrokerWay) (snapshot.BrokerLease, func() int) {
	f.t.Helper()
	var n atomic.Int64
	l, err := w.Lease(func() { n.Add(1) })
	if err != nil {
		f.t.Fatal(err)
	}
	return l, func() int { return int(n.Swap(0)) }
}

// passwordOn returns the password that a consumer with the lease l signs in with.
func passwordOn(l snapshot.BrokerLease) string {
	return string(l.Connection().SignIn.Basic.Password.Reveal())
}

// TestUsesOfABrokerUpstream checks what an Upstream gets for each use: a client that
// publishes, a way for the consumers of event sources, or both. The one that only event
// sources read opens no client, whether it has a topic or not, so a broker that is away is
// no broker_unreachable of it, and a leg to it is an error of the Node.
func TestUsesOfABrokerUpstream(t *testing.T) {
	plain := brokerUpstream(kafka)
	bare := brokerUpstream(kafka, func(s *v1alpha1.UpstreamSpec) { s.Messaging = nil })
	for _, tc := range []struct {
		name             string
		c                Config
		publishes, reads bool
	}{
		{"publishing alone", Config{Upstream: plain}, true, false},
		{"both", Config{Upstream: plain, Read: true}, true, true},
		{"an event source alone", source(plain), false, true},
		{"an event source alone, without messaging", source(bare), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBrokers(t)
			f.b.Stop(nil)
			s := f.compile(nil, tc.c)
			if n := f.left(); (n == 1) != tc.publishes {
				t.Errorf("%d clients publish, want one %t", n, tc.publishes)
			}
			if held := f.status.held(catalog.ReasonBrokerUnreachable, events); held != tc.publishes {
				t.Errorf("with a broker that is away the Node is broker_unreachable %t, want %t", held, tc.publishes)
			}
			if got := f.brokerStatus(); got.NoClient == tc.publishes {
				t.Errorf("/debug/upstreams has the connection %+v of an Upstream that something publishes to: %t", got, tc.publishes)
			}
			if _, ok := s.SourceWay(events); ok != tc.reads {
				t.Errorf("there is a way for event sources: %t, want %t", ok, tc.reads)
			}
			if _, ok := s.SourceWay("absent"); ok {
				t.Error("there is a way to an Upstream that the Revision does not have")
			}
			if !tc.publishes {
				o, _ := f.order("x", nil)
				if _, err := f.upstream(s, events).Leg(t.Context(), o, Target{}); codeOf(err) != codeFault {
					t.Errorf("a leg = %v, want %s", err, codeFault)
				}
			}
		})
	}
}

// TestLeaseConnection checks what a consumer connects with: the addresses, the timeouts and
// the sign-in of its Upstream, and the clock, the random numbers and the name of the Node.
// It is the consumer that says who hears of its state.
func TestLeaseConnection(t *testing.T) {
	f := newBrokers(t)
	s := f.compile(newTurning(map[string]string{"password": "secret\n"}), source(brokerUpstream(nats, password, func(s *v1alpha1.UpstreamSpec) {
		s.ConnectTimeout = dur(3 * time.Second)
		s.TLS = &v1alpha1.UpstreamTLS{HandshakeTimeout: dur(4 * time.Second), SNI: "brokers.internal"}
	})))
	l, _ := f.lease(f.way(s, events))
	defer l.Release()
	c := l.Connection()
	got := fmt.Sprintf("%s connect=%s handshake=%s node=%s", strings.Join(c.Addresses, ","), c.ConnectTimeout, c.HandshakeTimeout, c.Node)
	if want := "127.0.0.1:9092,127.0.0.1:9093 connect=3s handshake=4s node=node-a"; got != want {
		t.Errorf("the consumer connects with %s, want %s", got, want)
	}
	if got, want := saySignIn(t, &c.SignIn), `basic gateway "secret" `; got != want {
		t.Errorf("the consumer signs in with %s, want %s", got, want)
	}
	if c.TLS == nil || c.TLS("broker-1").ServerName != "brokers.internal" {
		t.Error("the consumer does not have the TLS settings of the Upstream")
	}
	if c.Dial == nil || c.Clock != f.m.clk || c.Rand == nil || c.OnState != nil {
		t.Errorf("the consumer has Dial %t, the clock of the Node %t, Rand %t and an OnState %t", c.Dial != nil, c.Clock == f.m.clk, c.Rand != nil, c.OnState != nil)
	}
}

// TestLeaseFault checks that a panic on the goroutine which opens the connections of a
// consumer is one of the Node: it goes on in Run.
func TestLeaseFault(t *testing.T) {
	f := newBrokers(t)
	ended := runUntil(t, f.m)
	l, _ := f.lease(f.way(f.compile(nil, source(brokerUpstream(kafka))), events))
	defer l.Release()
	l.Connection().OnFault(*goroutinetest.Caught(goroutinetest.Panic))
	goroutinetest.Check(t, <-ended)
}

// TestLeaseDial checks the connections of a consumer, which go through the egress guard,
// to loopback addresses alone where the Node signs in without TLS, and count as those of
// the Upstream until they are closed.
func TestLeaseDial(t *testing.T) {
	guard, err := egress.ParseAllow("127.0.0.0/8")
	if err != nil {
		t.Fatal(err)
	}
	srv := newServer(t, status(200, ""))
	f := newBrokers(t, func(o *Options) { o.Dial, o.Guard = nil, guard })
	met := newMetrics()
	c := source(brokerUpstream(kafka, password, addresses(srv.addr)))
	c.Metrics = met.m
	s := f.compile(newTurning(map[string]string{"password": "secret"}), c)
	l, _ := f.lease(f.way(s, events))
	defer l.Release()
	dial, active := l.Connection().Dial, met.pool[emit.PoolActive]
	conn, err := dial(t.Context(), "tcp", srv.addr)
	if err != nil {
		t.Fatal(err)
	}
	if n := active.get(); n != 1 {
		t.Errorf("%d active connections of the Upstream, want that of the consumer", n)
	}
	_, _ = conn.Close(), conn.Close()
	if n := active.get(); n != 0 {
		t.Errorf("%d active connections after the consumer closed its one twice", n)
	}
	f.log.take()
	if c, err := dial(t.Context(), "tcp", "192.0.2.7:9092"); c != nil || !errors.Is(err, egress.ErrNotLoopback) {
		t.Errorf("a connection to a broker elsewhere = %v, %v, want none", c, err)
	}
	if got := f.log.take(); len(got) != 1 || !strings.Contains(got[0], msgBrokerNotDialed) || !strings.Contains(got[0], "upstream=events") {
		t.Errorf("the log says %q, want why the Node does not connect", got)
	}
}

// TestLeaseKept checks which changes of an Upstream let a consumer go on: all but those of
// its addresses, tls, credentials and timeouts, where nothing of the producer settings
// counts.
func TestLeaseKept(t *testing.T) {
	messages := func(mod func(*v1alpha1.Messaging)) func(*v1alpha1.UpstreamSpec) {
		return func(s *v1alpha1.UpstreamSpec) { mod(s.Messaging) }
	}
	for _, tc := range []struct {
		name     string
		protocol v1alpha1.UpstreamProtocol
		mod      func(*v1alpha1.UpstreamSpec)
		keeps    bool
	}{
		{"nothing", kafka, func(*v1alpha1.UpstreamSpec) {}, true},
		{"the order of the addresses", kafka, func(s *v1alpha1.UpstreamSpec) { slices.Reverse(s.Endpoints) }, true},
		{"the topic", kafka, messages(func(m *v1alpha1.Messaging) { m.Topic = "payments" }), true},
		{"acks", kafka, messages(func(m *v1alpha1.Messaging) { m.Acks = ptr(v1alpha1.MessagingAcksLeader) }), true},
		{"maxValueBytes", nats, messages(func(m *v1alpha1.Messaging) { m.MaxValueBytes = ptr(v1alpha1.ByteSize(10)) }), true},
		{"retain", mqtt, messages(func(m *v1alpha1.Messaging) { m.Retain = ptr(true) }), true},
		{"timeout", kafka, func(s *v1alpha1.UpstreamSpec) { s.Timeout = dur(time.Second) }, true},
		{"retries", kafka, func(s *v1alpha1.UpstreamSpec) { s.Retries = &v1alpha1.Retries{Attempts: ptr(int32(3))} }, true},
		{"endpoints", kafka, func(s *v1alpha1.UpstreamSpec) { s.Endpoints = s.Endpoints[:1] }, false},
		{"connectTimeout", nats, func(s *v1alpha1.UpstreamSpec) { s.ConnectTimeout = dur(2 * time.Second) }, false},
		{"tls", mqtt, func(s *v1alpha1.UpstreamSpec) { s.TLS = &v1alpha1.UpstreamTLS{} }, false},
		{"credentials", nats, func(s *v1alpha1.UpstreamSpec) { s.Messaging.Credentials.Basic.Username = "other" }, false},
		{"no credentials", nats, func(s *v1alpha1.UpstreamSpec) { s.Messaging.Credentials = nil }, false},
		{"the secret of the password", nats, func(s *v1alpha1.UpstreamSpec) { s.Messaging.Credentials.Basic.Password = *fileValue("same") }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBrokers(t)
			secrets := newTurning(map[string]string{"password": "secret", "same": "secret"})
			signed := func(mods ...func(*v1alpha1.UpstreamSpec)) Config {
				return source(brokerUpstream(tc.protocol, append([]func(*v1alpha1.UpstreamSpec){password}, mods...)...))
			}
			old := f.compile(secrets, signed())
			l, _ := f.lease(f.way(old, events))
			defer l.Release()
			next := f.way(f.compile(secrets, signed(tc.mod)), events)
			if kept := next.Keep(l); kept != tc.keeps {
				t.Errorf("the consumer goes on: %t, want %t", kept, tc.keeps)
			}
		})
	}
	t.Run("the settings of tls", func(t *testing.T) {
		f := newBrokers(t)
		with := func(c v1alpha1.UpstreamTLS) snapshot.BrokerWay {
			return f.way(f.compile(nil, source(brokerUpstream(kafka, func(s *v1alpha1.UpstreamSpec) { s.TLS = &c }))), events)
		}
		l, _ := f.lease(with(v1alpha1.UpstreamTLS{}))
		defer l.Release()
		if with(v1alpha1.UpstreamTLS{SNI: "brokers.internal"}).Keep(l) || with(v1alpha1.UpstreamTLS{HandshakeTimeout: dur(time.Second)}).Keep(l) {
			t.Error("the consumer goes on with other settings of tls")
		}
		if !with(v1alpha1.UpstreamTLS{}).Keep(l) {
			t.Error("the consumer does not go on with the same settings")
		}
	})
	t.Run("another protocol", func(t *testing.T) {
		f := newBrokers(t)
		l, _ := f.lease(f.way(f.compile(nil, source(brokerUpstream(nats))), events))
		defer l.Release()
		if f.way(f.compile(nil, source(brokerUpstream(mqtt))), events).Keep(l) {
			t.Error("the consumer of a NATS server goes on at an MQTT broker")
		}
	})
}

// TestLeaseRotation checks a secret that gets a new value: who has a lease with another
// one is told, and may not go on with it, until the value comes back. The lease itself
// keeps its value.
func TestLeaseRotation(t *testing.T) {
	f := newBrokers(t)
	secrets := newTurning(map[string]string{"password": "one"})
	w := f.way(f.compile(secrets, source(brokerUpstream(nats, password))), events)
	first, told := f.lease(w)
	defer first.Release()
	turn := func(value string) {
		t.Helper()
		if err := secrets.turn("password", value); err != nil {
			t.Errorf("the store hears %v of the value %s", err, value)
		}
	}
	turn("one")
	if n := told(); n != 0 || !w.Keep(first) {
		t.Errorf("with the same value again the consumer is told %d times, and goes on %t", n, w.Keep(first))
	}
	turn("two")
	if n := told(); n != 1 || w.Keep(first) {
		t.Errorf("with a new value the consumer is told %d times, and goes on %t", n, w.Keep(first))
	}
	second, toldSecond := f.lease(w)
	defer second.Release()
	if a, b := passwordOn(first), passwordOn(second); a != "one" || b != "two" {
		t.Errorf("the consumers sign in with %q and %q, want each the value that it began with", a, b)
	}
	turn("three")
	if a, b := told(), toldSecond(); a != 1 || b != 1 {
		t.Errorf("with a third value the consumers are told %d and %d times, want once each", a, b)
	}
	turn("one")
	if a, b := told(), toldSecond(); a != 0 || b != 1 || !w.Keep(first) || w.Keep(second) {
		t.Errorf("with the first value again the consumers are told %d and %d times, and go on %t and %t", a, b, w.Keep(first), w.Keep(second))
	}
}

// TestLeaseRotationRefused checks a value that no broker could take: the store hears of
// it, no consumer is told, and no other one can begin with it.
func TestLeaseRotationRefused(t *testing.T) {
	f := newBrokers(t)
	secrets := newTurning(map[string]string{"aws": "key"})
	w := f.way(f.compile(secrets, source(brokerUpstream(kafka, func(s *v1alpha1.UpstreamSpec) {
		s.Messaging.Credentials = &v1alpha1.MessagingCredentials{SigV4: &v1alpha1.AISigV4{
			Region: "eu-west-1", Source: v1alpha1.SigV4CredentialsStatic, AccessKeyID: "AKIA1", SecretAccessKey: fileValue("aws"),
		}}
	}))), events)
	l, told := f.lease(w)
	defer l.Release()
	if err := secrets.turn("aws", " \n"); codeOf(err) != codeUnresolved {
		t.Errorf("for an empty key the store hears %v, want %s", err, codeUnresolved)
	}
	if n := told(); n != 0 || w.Keep(l) {
		t.Errorf("the consumer is told %d times and goes on %t", n, w.Keep(l))
	}
	if _, err := w.Lease(func() {}); codeOf(err) != codeUnresolved || !strings.Contains(err.Error(), events) {
		t.Errorf("Lease = %v, want %s with the name of the Upstream", err, codeUnresolved)
	}
	if n := f.left(); n != 1 {
		t.Errorf("%d consumers are open, want 1", n)
	}
}

// TestLeaseBelongsToASnapshot checks which secrets count for a consumer: those of the
// snapshot that kept it last, and no more those of the one that it came from. It outlives
// both, and then nobody watches their secrets any more.
func TestLeaseBelongsToASnapshot(t *testing.T) {
	f := newBrokers(t)
	older, newer := newTurning(map[string]string{"password": "one"}), newTurning(map[string]string{"password": "one"})
	s := f.compile(older, source(brokerUpstream(nats, password)))
	l, told := f.lease(f.way(s, events))
	next := f.compile(newer, source(brokerUpstream(nats, password)))
	w := f.way(next, events)
	if !w.Keep(l) {
		t.Fatal("the consumer does not go on with the newer snapshot")
	}
	if !w.Keep(l) {
		t.Fatal("the consumer does not go on with the snapshot that it belongs to already")
	}
	_ = older.turn("password", "older")
	if n := told(); n != 0 {
		t.Errorf("the consumer is told %d times of a value of the older snapshot", n)
	}
	_ = newer.turn("password", "newer")
	if n := told(); n != 1 {
		t.Errorf("the consumer is told %d times of a value of the snapshot that it belongs to, want once", n)
	}
	_ = s.Close()
	if got := passwordOn(l); got != "one" {
		t.Errorf("the consumer signs in with %q after the snapshot that it began with is gone", got)
	}
	_ = next.Close()
	if a, b := older.watchers(), newer.watchers(); a != 0 || b != 0 {
		t.Errorf("%d and %d watch the secrets of snapshots that are gone", a, b)
	}
	if names := statusNames(f.m); !slices.Equal(names, []string{events}) {
		t.Errorf("the runtimes are %v while the consumer is open, want its Upstream", names)
	}
	ended := make(chan error, 1)
	go func() { ended <- f.m.AwaitBrokers(t.Context()) }()
	l.Release()
	if err := <-ended; err != nil {
		t.Errorf("AwaitBrokers = %v after the last consumer is closed", err)
	}
	if names := statusNames(f.m); len(names) != 0 || f.left() != 0 {
		t.Errorf("the runtimes %v and %d clients are left", names, f.left())
	}
	if _, err := s.ups[events].sources.Lease(func() {}); !errors.Is(err, errSourceLeft) {
		t.Errorf("Lease of a snapshot that is gone = %v, want %v", err, errSourceLeft)
	}
}

// TestLeaseCertificates checks the certificates of a consumer, which has those of the
// snapshot that it belongs to. Other ones are a new value like that of a secret.
func TestLeaseCertificates(t *testing.T) {
	srv := newTLSServer(t, status(200, ""))
	host, _, err := net.SplitHostPort(srv.addr)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	other := string(ca.CertPEM)
	f := newBrokers(t)
	secrets := newTurning(map[string]string{"ca": other})
	upstream := source(brokerUpstream(kafka, func(s *v1alpha1.UpstreamSpec) { s.TLS = &v1alpha1.UpstreamTLS{CACertificate: fileValue("ca")} }))
	first := f.compile(secrets, upstream)
	l, told := f.lease(f.way(first, events))
	defer l.Release()
	c := l.Connection()
	shakes := func() error {
		t.Helper()
		conn, err := c.Dial(t.Context(), "tcp", srv.addr)
		if err != nil {
			t.Fatal(err)
		}
		s := tls.Client(conn, c.TLS(host))
		defer func() { _ = s.Close() }()
		return s.HandshakeContext(t.Context())
	}
	if shakes() == nil {
		t.Error("the handshake succeeds with the CA of another server")
	}
	if err := secrets.turn("ca", pemOf(srv.Server)); err != nil {
		t.Fatal(err)
	}
	if n := told(); n != 1 || f.way(first, events).Keep(l) {
		t.Errorf("with another CA bundle the consumer is told %d times, and goes on %t", n, f.way(first, events).Keep(l))
	}
	if err := shakes(); err != nil {
		t.Errorf("the handshake with the newest CA bundle = %v", err)
	}
	if err := secrets.turn("ca", other); err != nil {
		t.Fatal(err)
	}
	if !f.way(f.compile(secrets, upstream), events).Keep(l) {
		t.Error("the consumer does not go on with the certificates that it began with")
	}
}

// TestLeaseMovesToAnotherName checks an Upstream that gets another name and stays as it is
// in everything else: the consumer goes on, and its connections are those of the new name.
func TestLeaseMovesToAnotherName(t *testing.T) {
	f := newBrokers(t)
	srv := newServer(t, status(200, ""))
	named := func(name string) (Config, *metrics) {
		met := newMetrics()
		u := brokerUpstream(kafka, addresses(srv.addr))
		u.Metadata.Name = name
		c := source(u)
		c.Metrics = met.m
		return c, met
	}
	before, old := named("before")
	s := f.compile(nil, before)
	l, _ := f.lease(f.way(s, "before"))
	dial := l.Connection().Dial
	var conns []net.Conn
	for range 2 {
		c, err := dial(t.Context(), "tcp", srv.addr)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}
	after, now := named("after")
	if next := f.compile(nil, after); !f.way(next, "after").Keep(l) {
		t.Fatal("the consumer does not go on")
	}
	_ = s.Close()
	a, b := old.pool[emit.PoolActive], now.pool[emit.PoolActive]
	if a.get() != 0 || b.get() != 2 || !slices.Equal(statusNames(f.m), []string{"after"}) {
		t.Errorf("the old name has %d connections, the new one %d, and the runtimes are %v", a.get(), b.get(), statusNames(f.m))
	}
	for _, c := range conns {
		_ = c.Close()
	}
	if a.get() != 0 || b.get() != 0 {
		t.Errorf("after their end the old name has %d connections and the new one %d", a.get(), b.get())
	}
	l.Release()
}

// TestLeaseBesideThePublisher checks an Upstream that the Node publishes to and reads from:
// a new value replaces the client that publishes and tells the consumer, and the end of
// the one is not that of the other.
func TestLeaseBesideThePublisher(t *testing.T) {
	f := newBrokers(t)
	f.run()
	secrets := newTurning(map[string]string{"password": "one"})
	c := Config{Upstream: brokerUpstream(nats, password), Read: true}
	s := f.compile(secrets, c)
	l, told := f.lease(f.way(s, events))
	if n := f.left(); n != 2 {
		t.Errorf("%d clients are open, want one that publishes and the consumer", n)
	}
	if err := secrets.turn("password", "two"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the end of the client with the old value", func() bool { return f.left() == 2 })
	if n := told(); n != 1 || passwordOf(f.client()) != "two" || passwordOn(l) != "one" {
		t.Errorf("the consumer is told %d times, and the client publishes as %q", n, passwordOf(f.client()))
	}
	next := f.compile(secrets, source(brokerUpstream(nats, password)))
	_ = s.Close()
	waitFor(t, "the end of the client that publishes", func() bool { return f.left() == 1 })
	if f.way(next, events).Keep(l) {
		t.Error("the consumer goes on with the old value")
	}
	l.Release()
	if f.left() != 0 {
		t.Errorf("%d clients are left", f.left())
	}
}

// TestLeaseTogether has many leases come, go, dial and move between snapshots while the
// secret turns, under the race detector: nothing of them is left.
func TestLeaseTogether(t *testing.T) {
	f := newBrokers(t, func(o *Options) {
		o.Dial = func(context.Context, string, string) (net.Conn, error) {
			a, b := net.Pipe()
			_ = b.Close()
			return a, nil
		}
	})
	met := newMetrics()
	secrets := newTurning(map[string]string{"password": "0"})
	c := source(brokerUpstream(nats, password))
	c.Metrics = met.m
	ways := []snapshot.BrokerWay{f.way(f.compile(secrets, c), events), f.way(f.compile(secrets, c), events)}
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			for n := range 50 {
				l, err := ways[(i+n)%2].Lease(func() {})
				if err != nil {
					t.Error(err)
					return
				}
				conn, err := l.Connection().Dial(t.Context(), "tcp", "127.0.0.1:4222")
				if err != nil {
					t.Error(err)
				}
				ways[(i+n+1)%2].Keep(l)
				_ = conn.Close()
				l.Release()
			}
		})
	}
	wg.Go(func() {
		for n := range 50 {
			_ = secrets.turn("password", fmt.Sprint(n%2))
		}
	})
	wg.Wait()
	if n, active := f.left(), met.pool[emit.PoolActive].get(); n != 0 || active != 0 {
		t.Errorf("%d consumers and %d connections are left", n, active)
	}
	for _, w := range ways {
		if n := len(w.(*sourceWay).leases); n != 0 {
			t.Errorf("a snapshot has %d leases left", n)
		}
	}
}

// strange is a lease of somebody else.
type strange struct{}

func (strange) Connection() messaging.Connection { return messaging.Connection{} }
func (strange) Release()                         {}

// TestLeaseOfSomebodyElse checks that no snapshot keeps what it has never given.
func TestLeaseOfSomebodyElse(t *testing.T) {
	f := newBrokers(t)
	if f.way(f.compile(nil, source(brokerUpstream(nats))), events).Keep(strange{}) {
		t.Error("the snapshot keeps it")
	}
}

// TestLeaseAccessRefused checks credentials that a snapshot cannot lend: it does not
// compile, as for an Upstream that the Node publishes to, and leaves nothing.
func TestLeaseAccessRefused(t *testing.T) {
	f := newBrokers(t)
	for name, c := range map[string]Config{
		"an event source alone": source(brokerUpstream(nats, password)),
		"both":                  {Upstream: brokerUpstream(nats, password), Read: true},
	} {
		if _, err := f.m.Compile(t.Context(), Input{Upstreams: []Config{c}, Secrets: newTurning(nil)}); codeOf(err) != codeUnresolved {
			t.Errorf("%s: Compile = %v, want %s", name, err, codeUnresolved)
		}
	}
	// What the client that publishes has got by then goes back when the way of the
	// event sources cannot be made.
	n := 0
	once := onceStore{turning: newTurning(map[string]string{"password": "secret"}), n: &n}
	if _, err := f.m.Compile(t.Context(), Input{Upstreams: []Config{{Upstream: brokerUpstream(nats, password), Read: true}}, Secrets: once}); codeOf(err) != codeUnresolved {
		t.Errorf("Compile = %v, want %s", err, codeUnresolved)
	}
	if names := statusNames(f.m); len(names) != 0 || f.left() != 0 || once.watchers() != 0 {
		t.Errorf("the runtimes %v, %d clients and %d watchers are left", names, f.left(), once.watchers())
	}
}

// onceStore gives each value once.
type onceStore struct {
	*turning
	n *int
}

func (s onceStore) Get(r secret.Ref) (secret.Value, bool) {
	if *s.n++; *s.n > 1 {
		return secret.Value{}, false
	}
	return s.turning.Get(r)
}
