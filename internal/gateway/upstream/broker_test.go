// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The protocols of brokers.
const (
	kafka = v1alpha1.UpstreamProtocolKafka
	nats  = v1alpha1.UpstreamProtocolNATS
	mqtt  = v1alpha1.UpstreamProtocolMQTT
)

// events is the name of the broker Upstream of most tests.
const events = "events"

// brokers is a fixture whose Node has a client for every protocol of a broker, all of
// them for one broker in memory.
type brokers struct {
	*fixture
	b      *messagingtest.Broker
	log    *lines
	bodies *body.Budget
	// signIn, when set, is why the broker refuses a client that is opened with p; nil
	// lets it in.
	signIn func(p *messaging.Producer) error
}

func newBrokers(t *testing.T, mods ...func(*Options)) *brokers {
	t.Helper()
	f := &brokers{fixture: newFixture(t), b: messagingtest.NewBroker(), log: &lines{}, bodies: body.NewBudget(16<<20, nil)}
	o := Options{
		Clock: f.clk, Rand: lowSource{}, Dial: f.dial.dial, Status: f.status, Tracer: f.tracer,
		Bodies: f.bodies, Log: f.log.logger(), NodeID: func() string { return "node-a" },
		Brokers: map[v1alpha1.UpstreamProtocol]messaging.Open{kafka: f.open, nats: f.open, mqtt: f.open},
	}
	for _, mod := range mods {
		mod(&o)
	}
	f.m = NewManager(o)
	return f
}

// open opens a client of the broker in memory, which has told its first state when open
// returns: connected, or why it is not.
func (f *brokers) open(p messaging.Producer) (messaging.Publisher, error) {
	var why error
	if f.signIn != nil {
		why = f.signIn(&p)
	}
	if why == nil {
		return f.b.Open(p)
	}
	tell, first := p.OnState, true
	p.OnState = func(s messaging.State) {
		if !first {
			tell(s)
		}
	}
	pub, err := f.b.Open(p)
	first = false
	if c, ok := pub.(*messagingtest.Client); ok {
		c.Say(messaging.State{Err: messaging.Refused(messaging.ReasonSignIn, why)})
	}
	return pub, err
}

// run runs the Manager until the test ends, after its Sets have closed. When it returns the
// Manager closes the clients, and no longer the Sets, which wait for no message.
func (f *brokers) run() {
	f.t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.m.Run(ctx) }()
	f.t.Cleanup(func() {
		stop()
		if err := <-done; err != nil {
			f.t.Errorf("Run = %v", err)
		}
	})
	waitFor(f.t, "Run", f.m.ends.hasRun)
}

// hasRun reports whether a Run closes the clients.
func (e *ends) hasRun() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.running
}

// client returns the only client that the broker has.
func (f *brokers) client() *messagingtest.Client {
	f.t.Helper()
	cs := f.b.Clients()
	if len(cs) != 1 {
		f.t.Fatalf("the broker has %d clients, want 1", len(cs))
	}
	return cs[0]
}

// left returns how many clients are not closed yet.
func (f *brokers) left() int {
	f.m.ends.mu.Lock()
	defer f.m.ends.mu.Unlock()
	return f.m.ends.open
}

// brokerStatus returns what /debug/upstreams tells of the Upstream events.
func (f *brokers) brokerStatus() BrokerStatus {
	f.t.Helper()
	for _, st := range f.m.Status() {
		if st.Name == events && st.Broker != nil {
			return *st.Broker
		}
	}
	f.t.Fatalf("no status of the broker Upstream %q", events)
	return BrokerStatus{}
}

// lines is a process log that keeps its lines, without their time.
type lines struct {
	mu   sync.Mutex
	text strings.Builder
}

// Write implements io.Writer.
func (l *lines) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(b)
}

func (l *lines) logger() *slog.Logger {
	return slog.New(slog.NewTextHandler(l, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey {
			return slog.Attr{}
		}
		return a
	}}))
}

// take returns the lines since the last take.
func (l *lines) take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := strings.Split(strings.TrimSuffix(l.text.String(), "\n"), "\n")
	l.text.Reset()
	if len(out) == 1 && out[0] == "" {
		return nil
	}
	return out
}

// brokerUpstream returns an Upstream of protocol p with the topic orders and two
// addresses on the loopback interface, where credentials need no TLS, changed by mods.
func brokerUpstream(p v1alpha1.UpstreamProtocol, mods ...func(*v1alpha1.UpstreamSpec)) *v1alpha1.Upstream {
	u := newUpstream(events, "127.0.0.1:9092", "127.0.0.1:9093")
	u.Spec.Protocol = p
	u.Spec.Messaging = &v1alpha1.Messaging{Topic: "orders"}
	for _, mod := range mods {
		mod(&u.Spec)
	}
	return u
}

// fileRef returns a reference to the file name below /etc/ruralz.
func fileRef(name string) secret.Ref {
	return secret.Ref{Provider: v1alpha1.SecretProviderFile, Name: "/etc/ruralz/" + name}
}

// fileValue is fileRef as the configuration has it.
func fileValue(name string) *v1alpha1.SecretValue {
	r := fileRef(name)
	return &v1alpha1.SecretValue{SecretRef: v1alpha1.SecretRef{Provider: r.Provider, Name: r.Name}}
}

// password has the Node sign in as gateway with the password in the file password.
func password(s *v1alpha1.UpstreamSpec) {
	s.Messaging.Credentials = &v1alpha1.MessagingCredentials{Basic: &v1alpha1.MessagingBasicCredentials{Username: "gateway", Password: *fileValue("password")}}
}

// turning is a secret.Store whose values change, as those of the resolver do.
type turning struct {
	mu     sync.Mutex
	values map[secret.Ref]string
	watch  map[secret.Ref][]*watcher
}

type watcher struct{ fn func(secret.Value) error }

func newTurning(values map[string]string) *turning {
	s := &turning{values: map[secret.Ref]string{}, watch: map[secret.Ref][]*watcher{}}
	for name, v := range values {
		s.values[fileRef(name)] = v
	}
	return s
}

// Get implements secret.Store.
func (s *turning) Get(r secret.Ref) (secret.Value, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.values[r]
	if !ok {
		return secret.Value{}, false
	}
	return secret.NewValue([]byte(v)), true
}

// Watch implements secret.Store.
func (s *turning) Watch(r secret.Ref, fn func(secret.Value) error) func() {
	w := &watcher{fn: fn}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.watch[r] = append(s.watch[r], w)
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.watch[r] = slices.DeleteFunc(s.watch[r], func(o *watcher) bool { return o == w })
	}
}

// watchers returns how many watch a value.
func (s *turning) watchers() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, ws := range s.watch {
		n += len(ws)
	}
	return n
}

// turn gives the file name a new value and tells its watchers, whose errors it returns.
func (s *turning) turn(name, value string) error {
	r := fileRef(name)
	s.mu.Lock()
	s.values[r] = value
	ws := slices.Clone(s.watch[r])
	s.mu.Unlock()
	var errs []error
	for _, w := range ws {
		errs = append(errs, w.fn(secret.NewValue([]byte(value))))
	}
	return errors.Join(errs...)
}

// passwordOf returns the password that a client signs in with.
func passwordOf(c *messagingtest.Client) string {
	if b := c.Producer.SignIn.Basic; b != nil {
		return string(b.Password.Reveal())
	}
	return ""
}

// TestBrokerProtocolWithoutClient checks a Node that lacks the client of one protocol: an
// Upstream of it cannot be served, which Check and Compile say as for any protocol that
// the Node does not have. Check opens no client of the others.
func TestBrokerProtocolWithoutClient(t *testing.T) {
	f := newBrokers(t, func(o *Options) { delete(o.Brokers, nats) })
	c := Config{Upstream: brokerUpstream(nats)}
	if err := f.m.Check(&c, nil); codeOf(err) != codeUnserved {
		t.Errorf("Check = %v, want %s", err, codeUnserved)
	}
	if _, err := f.m.Compile(t.Context(), Input{Upstreams: []Config{c}}); codeOf(err) != codeUnserved {
		t.Errorf("Compile = %v, want %s", err, codeUnserved)
	}
	c.Upstream = brokerUpstream(mqtt)
	if err := f.m.Check(&c, nil); err != nil {
		t.Errorf("Check of a protocol with a client = %v", err)
	}
	if n := f.left(); n != 0 {
		t.Errorf("Check opened %d clients", n)
	}
}

// sayProducer writes the settings of a client, all but its functions.
func sayProducer(p *messaging.Producer) string {
	return fmt.Sprintf("%s acks=%s max=%d compression=%s partitioner=%s stream=%q retain=%t repeats=%d request=%s timeout=%s connect=%s handshake=%s node=%s",
		strings.Join(p.Addresses, ","), p.Acks, p.MaxValueBytes, p.Compression, p.Partitioner, p.Stream, p.Retain,
		p.Repeats, p.RequestTimeout, p.Timeout, p.ConnectTimeout, p.HandshakeTimeout, p.Node)
}

// TestBrokerProducer checks what a client is opened with: the fields of its Upstream,
// their defaults where they are absent, and for kafka alone the retries and the timeout,
// since its client repeats by itself.
func TestBrokerProducer(t *testing.T) {
	retries := func(s *v1alpha1.UpstreamSpec) {
		s.ConnectTimeout, s.Timeout = dur(3*time.Second), dur(9*time.Second)
		s.Retries = &v1alpha1.Retries{Attempts: ptr(int32(4)), PerTryTimeout: dur(2 * time.Second)}
	}
	const both = "127.0.0.1:9092,127.0.0.1:9093 "
	for _, tc := range []struct {
		name string
		u    *v1alpha1.Upstream
		want string
	}{
		{
			"kafka with the defaults", brokerUpstream(kafka),
			both + `acks=all max=1048576 compression=none partitioner=key-hash stream="" retain=false repeats=1 request=0s timeout=0s connect=1s handshake=2s node=node-a`,
		},
		{
			"kafka with every field", brokerUpstream(kafka, retries, func(s *v1alpha1.UpstreamSpec) {
				m := s.Messaging
				m.Acks, m.MaxValueBytes = ptr(v1alpha1.MessagingAcksLeader), ptr(v1alpha1.ByteSize(2048))
				m.Compression, m.Partitioner = ptr(v1alpha1.MessagingCompressionZstd), ptr(v1alpha1.MessagingPartitionerRoundRobin)
				s.TLS = &v1alpha1.UpstreamTLS{HandshakeTimeout: dur(4 * time.Second)}
			}),
			both + `acks=leader max=2048 compression=zstd partitioner=round-robin stream="" retain=false repeats=4 request=2s timeout=9s connect=3s handshake=4s node=node-a`,
		},
		{
			"nats", brokerUpstream(nats, retries, func(s *v1alpha1.UpstreamSpec) { s.Messaging.Stream = "ORDERS" }),
			both + `acks=all max=1048576 compression=none partitioner=key-hash stream="ORDERS" retain=false repeats=0 request=0s timeout=0s connect=3s handshake=2s node=node-a`,
		},
		{
			"mqtt", brokerUpstream(mqtt, retries, func(s *v1alpha1.UpstreamSpec) {
				s.Messaging.Acks, s.Messaging.Retain = ptr(v1alpha1.MessagingAcksNone), ptr(true)
			}),
			both + `acks=none max=1048576 compression=none partitioner=key-hash stream="" retain=true repeats=0 request=0s timeout=0s connect=3s handshake=2s node=node-a`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBrokers(t)
			f.compile(nil, Config{Upstream: tc.u})
			p := &f.client().Producer
			if got := sayProducer(p); got != tc.want {
				t.Errorf("the client is opened with\n%s, want\n%s", got, tc.want)
			}
			if p.Dial == nil || p.OnState == nil || p.OnFault == nil || p.Clock == nil || p.Rand == nil || (p.TLS != nil) != (tc.u.Spec.TLS != nil) {
				t.Errorf("the client has Dial %t, OnState %t, OnFault %t, Clock %t, Rand %t and TLS %t", p.Dial != nil, p.OnState != nil, p.OnFault != nil, p.Clock != nil, p.Rand != nil, p.TLS != nil)
			}
		})
	}
}

// TestBrokerSettingsRefused checks the shapes of a broker Upstream that validation
// rejects first.
func TestBrokerSettingsRefused(t *testing.T) {
	for _, tc := range []struct {
		name string
		mod  func(*v1alpha1.UpstreamSpec)
		x    *Messaging
		code string
	}{
		{"no endpoints", func(s *v1alpha1.UpstreamSpec) { s.Endpoints = nil }, nil, "RZ-CFG-005"},
		{"an address without a port", func(s *v1alpha1.UpstreamSpec) { s.Endpoints[0].Address = "broker" }, nil, "RZ-CFG-005"},
		{"discovery", func(s *v1alpha1.UpstreamSpec) { s.Endpoints, s.Discovery = nil, &v1alpha1.Discovery{} }, nil, "RZ-CFG-005"},
		{"two topics", func(*v1alpha1.UpstreamSpec) {}, &Messaging{Topic: message(t, "topicExpression", `"orders"`)}, "RZ-CFG-005"},
		{"a secret that the Revision lacks", password, nil, "RZ-CFG-026"},
		{"a certificate that the Revision lacks", func(s *v1alpha1.UpstreamSpec) { s.TLS = &v1alpha1.UpstreamTLS{CACertificate: fileValue("ca")} }, nil, "RZ-CFG-026"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBrokers(t)
			c := Config{Upstream: brokerUpstream(nats, tc.mod), Messaging: tc.x}
			if err := f.m.Check(&c, secretStore{}); codeOf(err) != tc.code {
				t.Errorf("Check = %v, want %s", err, tc.code)
			}
			if _, err := f.m.Compile(t.Context(), Input{Upstreams: []Config{c}, Secrets: secretStore{}}); codeOf(err) != tc.code {
				t.Errorf("Compile = %v, want %s", err, tc.code)
			}
			if names := statusNames(f.m); len(names) != 0 || f.left() != 0 {
				t.Errorf("a refused Upstream leaves the runtimes %v and %d clients", names, f.left())
			}
		})
	}
}

// addresses gives an Upstream these Endpoints.
func addresses(of ...string) func(*v1alpha1.UpstreamSpec) {
	return func(s *v1alpha1.UpstreamSpec) {
		s.Endpoints = nil
		for _, a := range of {
			s.Endpoints = append(s.Endpoints, v1alpha1.Endpoint{Address: a})
		}
	}
}

// TestBrokerCleartext checks the credentials of an Upstream without tls: unless every
// Endpoint is a loopback address, the Node does not serve it.
func TestBrokerCleartext(t *testing.T) {
	over := func(s *v1alpha1.UpstreamSpec) { s.TLS = &v1alpha1.UpstreamTLS{} }
	for _, tc := range []struct {
		name string
		mods []func(*v1alpha1.UpstreamSpec)
		code string
	}{
		{"a private address", []func(*v1alpha1.UpstreamSpec){password, addresses("10.0.0.7:4222")}, codeCleartext},
		{"a name", []func(*v1alpha1.UpstreamSpec){password, addresses("broker.internal:4222")}, codeCleartext},
		{"a name that ends like localhost", []func(*v1alpha1.UpstreamSpec){password, addresses("broker.localhost:4222")}, codeCleartext},
		{"a mapped address of another host", []func(*v1alpha1.UpstreamSpec){password, addresses("[::ffff:10.0.0.7]:4222")}, codeCleartext},
		{"one Endpoint of two elsewhere", []func(*v1alpha1.UpstreamSpec){password, addresses("127.0.0.1:4222", "10.0.0.7:4222")}, codeCleartext},
		{"only an event source", []func(*v1alpha1.UpstreamSpec){password, addresses("10.0.0.7:4222"), func(s *v1alpha1.UpstreamSpec) { s.Messaging.Topic = "" }}, codeCleartext},
		{"127.0.0.0/8", []func(*v1alpha1.UpstreamSpec){password, addresses("127.0.0.1:4222", "127.1.2.3:4222")}, ""},
		{"::1", []func(*v1alpha1.UpstreamSpec){password, addresses("[::1]:4222")}, ""},
		{"a mapped loopback address", []func(*v1alpha1.UpstreamSpec){password, addresses("[::ffff:127.0.0.1]:4222")}, ""},
		{"localhost", []func(*v1alpha1.UpstreamSpec){password, addresses("localhost:4222")}, ""},
		{"tls", []func(*v1alpha1.UpstreamSpec){password, addresses("10.0.0.7:4222", "broker.internal:4222"), over}, ""},
		{"no credentials", []func(*v1alpha1.UpstreamSpec){addresses("10.0.0.7:4222", "broker.internal:4222")}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBrokers(t)
			c, secrets := Config{Upstream: brokerUpstream(nats, tc.mods...)}, newTurning(map[string]string{"password": "secret"})
			if err := f.m.Check(&c, secrets); codeOf(err) != tc.code {
				t.Errorf("Check = %v, want %q", err, tc.code)
			}
			s, err := f.m.Compile(t.Context(), Input{Upstreams: []Config{c}, Secrets: secrets})
			if codeOf(err) != tc.code {
				t.Errorf("Compile = %v, want %q", err, tc.code)
			}
			if err == nil {
				_ = s.Close()
			} else if f.left() != 0 {
				t.Errorf("%d clients are open", f.left())
			}
		})
	}
}

// TestBrokerClientOfARevision checks when a client begins and ends: it is opened, and may
// connect, while the Revision is compiled, and it is closed with a Revision that never
// serves.
func TestBrokerClientOfARevision(t *testing.T) {
	f := newBrokers(t)
	s, err := f.m.Compile(t.Context(), Input{Upstreams: []Config{{Upstream: brokerUpstream(kafka)}}})
	if err != nil {
		t.Fatal(err)
	}
	f.client()
	if st := f.m.Status(); len(st) != 1 || st[0].Live {
		t.Errorf("status before the Revision serves = %+v, want one that is not live", st)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if n := f.left(); n != 0 || len(f.m.Status()) != 0 {
		t.Errorf("%d clients and %d runtimes are left of a Revision that never served", n, len(f.m.Status()))
	}
}

// TestBrokerClientRefusesSettings checks a client that takes no settings such as those of
// its Upstream: the Revision fails with an error for each of them, with the code of a
// secret where the Upstream signs in, or with that of the client, and leaves neither a
// client nor a runtime. What serves already stays.
func TestBrokerClientRefusesSettings(t *testing.T) {
	cause := errors.New("no such thing")
	f := newBrokers(t, func(o *Options) {
		o.Brokers[nats] = func(p messaging.Producer) (messaging.Publisher, error) {
			if p.Stream != "" {
				return nil, errcode.Wrap("RZ-CFG-040", cause)
			}
			return nil, cause
		}
	})
	named := func(name string, u *v1alpha1.Upstream) Config {
		u.Metadata.Name = name
		return Config{Upstream: u}
	}
	kept := named("kept", brokerUpstream(kafka))
	f.compile(nil, kept)
	was := f.client()
	_, err := f.m.Compile(t.Context(), Input{
		Upstreams: []Config{
			kept, named("plain", brokerUpstream(nats)), named("fine", brokerUpstream(mqtt)), named("signed", brokerUpstream(nats, password)),
			named("unserved", brokerUpstream(nats, func(s *v1alpha1.UpstreamSpec) { s.Messaging.Stream = "ORDERS" })),
		},
		Secrets: newTurning(map[string]string{"password": "secret"}),
	})
	var all interface{ Unwrap() []error }
	if !errors.As(err, &all) {
		t.Fatalf("Compile = %v, want an error for each Upstream", err)
	}
	var got []string
	for _, e := range all.Unwrap() {
		var r *RefusedError
		if !errors.As(e, &r) || !errors.Is(e, cause) {
			t.Fatalf("Compile has the error %v, want a RefusedError with the cause", e)
		}
		got = append(got, r.Upstream+" "+codeOf(r))
	}
	if want := []string{"plain RZ-CFG-005", "signed RZ-CFG-026", "unserved RZ-CFG-040"}; !slices.Equal(got, want) {
		t.Errorf("Compile refuses %v, want %v", got, want)
	}
	if f.client() != was || f.left() != 1 || !slices.Equal(statusNames(f.m), []string{"kept"}) {
		t.Errorf("a refused Revision leaves %d clients and the runtimes %v, want those of the one that serves", f.left(), statusNames(f.m))
	}
}

// TestBrokerHotReload checks which changes of an Upstream keep its client and which open
// another one, which serves beside the first until the older snapshot is gone.
func TestBrokerHotReload(t *testing.T) {
	messages := func(mod func(*v1alpha1.Messaging)) func(*v1alpha1.UpstreamSpec) {
		return func(s *v1alpha1.UpstreamSpec) { mod(s.Messaging) }
	}
	secure := func(s *v1alpha1.UpstreamSpec) { s.TLS = &v1alpha1.UpstreamTLS{} }
	for _, tc := range []struct {
		name     string
		protocol v1alpha1.UpstreamProtocol
		mod      func(*v1alpha1.UpstreamSpec)
		keeps    bool
	}{
		{"nothing", kafka, func(*v1alpha1.UpstreamSpec) {}, true},
		{"the topic", kafka, messages(func(m *v1alpha1.Messaging) { m.Topic = "payments" }), true},
		{"the order of the addresses", kafka, func(s *v1alpha1.UpstreamSpec) { slices.Reverse(s.Endpoints) }, true},
		{"circuitBreaker", kafka, func(s *v1alpha1.UpstreamSpec) {
			s.CircuitBreaker = &v1alpha1.CircuitBreaker{OpenDuration: dur(time.Minute)}
		}, true},
		{"a default that is written out", kafka, messages(func(m *v1alpha1.Messaging) { m.Acks = ptr(v1alpha1.MessagingAcksAll) }), true},
		{"timeout of nats", nats, func(s *v1alpha1.UpstreamSpec) { s.Timeout = dur(time.Second) }, true},
		{"retries of nats", nats, func(s *v1alpha1.UpstreamSpec) { s.Retries = &v1alpha1.Retries{Attempts: ptr(int32(3))} }, true},
		{"endpoints", kafka, func(s *v1alpha1.UpstreamSpec) { s.Endpoints = s.Endpoints[:1] }, false},
		{"connectTimeout", kafka, func(s *v1alpha1.UpstreamSpec) { s.ConnectTimeout = dur(2 * time.Second) }, false},
		{"tls", kafka, secure, false},
		{"credentials", nats, password, false},
		{"acks", kafka, messages(func(m *v1alpha1.Messaging) { m.Acks = ptr(v1alpha1.MessagingAcksLeader) }), false},
		{"maxValueBytes", kafka, messages(func(m *v1alpha1.Messaging) { m.MaxValueBytes = ptr(v1alpha1.ByteSize(10)) }), false},
		{"compression", kafka, messages(func(m *v1alpha1.Messaging) { m.Compression = ptr(v1alpha1.MessagingCompressionLZ4) }), false},
		{"partitioner", kafka, messages(func(m *v1alpha1.Messaging) { m.Partitioner = ptr(v1alpha1.MessagingPartitionerRoundRobin) }), false},
		{"stream", nats, messages(func(m *v1alpha1.Messaging) { m.Stream = "ORDERS" }), false},
		{"retain", mqtt, messages(func(m *v1alpha1.Messaging) { m.Retain = ptr(true) }), false},
		{"timeout of kafka", kafka, func(s *v1alpha1.UpstreamSpec) { s.Timeout = dur(time.Second) }, false},
		{"retries.attempts of kafka", kafka, func(s *v1alpha1.UpstreamSpec) { s.Retries = &v1alpha1.Retries{Attempts: ptr(int32(3))} }, false},
		{"retries.perTryTimeout of kafka", kafka, func(s *v1alpha1.UpstreamSpec) { s.Retries = &v1alpha1.Retries{PerTryTimeout: dur(time.Second)} }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBrokers(t)
			f.run()
			secrets := newTurning(map[string]string{"password": "secret"})
			old := f.compile(secrets, Config{Upstream: brokerUpstream(tc.protocol)})
			first := f.client()
			f.compile(secrets, Config{Upstream: brokerUpstream(tc.protocol, tc.mod)})
			if tc.keeps {
				if f.client() != first {
					t.Error("the Hot Reload opened another client")
				}
				_ = old.Close()
				if f.client() != first || f.left() != 1 {
					t.Error("the client ended with the older snapshot")
				}
				return
			}
			if cs := f.b.Clients(); len(cs) != 2 || cs[0] != first {
				t.Fatalf("the broker has %d clients after the Hot Reload, want the first and another one", len(cs))
			}
			_ = old.Close()
			waitFor(t, "the end of the first client", func() bool { return f.left() == 1 })
			if f.client() == first {
				t.Error("the first client outlives its snapshot")
			}
		})
	}
	t.Run("the settings of tls", func(t *testing.T) {
		f := newBrokers(t)
		for _, mod := range []func(*v1alpha1.UpstreamTLS){
			func(*v1alpha1.UpstreamTLS) {},
			func(c *v1alpha1.UpstreamTLS) { c.SNI = "brokers.internal" },
			func(c *v1alpha1.UpstreamTLS) { c.HandshakeTimeout = dur(time.Second) },
		} {
			c := &v1alpha1.UpstreamTLS{}
			mod(c)
			f.compile(nil, Config{Upstream: brokerUpstream(kafka, secure, func(s *v1alpha1.UpstreamSpec) { s.TLS = c })})
		}
		if n := len(f.b.Clients()); n != 3 {
			t.Errorf("three settings of tls have %d clients, want one each", n)
		}
	})
}

// kept has f's broker hold on to a message of u beyond its leg: the broker confirms
// nothing until Mute(false). It returns how the leg ended.
func (f *brokers) kept(u *Upstream) outcome {
	f.t.Helper()
	f.b.Mute(true)
	f.b.Keep(true)
	o, _ := f.order("kept", nil)
	o.Deadline = f.clk.Now().Add(time.Second)
	got := f.start(f.t.Context(), u, o)
	if err := f.clk.BlockUntilDue(f.t.Context(), o.Deadline); err != nil {
		f.t.Fatal(err)
	}
	waitFor(f.t, "the message at the broker", func() bool { return len(f.b.Received()) > 0 })
	f.clk.Advance(time.Second)
	return <-got
}

// TestBrokerOldClientEnds checks the client of a snapshot that is gone while it still has
// a message: it is closed once the broker confirms the message, and at the latest when the
// grace period of the snapshot is over, which began with the next one.
func TestBrokerOldClientEnds(t *testing.T) {
	for _, confirmed := range []bool{true, false} {
		t.Run(fmt.Sprintf("confirmed %t", confirmed), func(t *testing.T) {
			f := newBrokers(t, func(o *Options) { o.Grace = 20 * time.Second })
			f.run()
			old := f.compile(nil, Config{Upstream: brokerUpstream(kafka)})
			if got := f.kept(f.upstream(old, events)); codeOf(got.err) != "RZ-UP-003" {
				t.Fatalf("the leg ended with %v, want RZ-UP-003", got.err)
			}
			f.compile(nil, Config{Upstream: brokerUpstream(kafka, func(s *v1alpha1.UpstreamSpec) { s.ConnectTimeout = dur(3 * time.Second) })})
			over := f.clk.Now().Add(20 * time.Second)
			f.clk.Advance(5 * time.Second)
			_ = old.Close()
			if err := f.clk.BlockUntilDue(t.Context(), over); err != nil {
				t.Fatal(err)
			}
			if st := f.brokerStatus(); st.Unconfirmed != 1 || f.left() != 2 || len(f.b.Clients()) != 1 {
				t.Fatalf("%d messages wait and %d clients are left, %d of them taking messages; want 1, 2 and 1", st.Unconfirmed, f.left(), len(f.b.Clients()))
			}
			if confirmed {
				f.b.Mute(false)
			} else {
				f.clk.Set(over)
			}
			waitFor(t, "the end of the first client", func() bool { return f.left() == 1 })
			if st := f.brokerStatus(); st.Unconfirmed != 0 {
				t.Errorf("%d messages wait after the end of their client", st.Unconfirmed)
			}
		})
	}
}

// TestBrokerLastClientEnds checks a Revision without the Upstream: its runtime and its
// gauge stay until the last message that waits is confirmed.
func TestBrokerLastClientEnds(t *testing.T) {
	f := newBrokers(t)
	f.run()
	met := newMetrics()
	old := f.compile(nil, Config{Upstream: brokerUpstream(kafka), Metrics: met.m})
	f.kept(f.upstream(old, events))
	f.compile(nil)
	_ = old.Close()
	if st := f.brokerStatus(); st.Unconfirmed != 1 || met.unconfirmed.get() != 1 {
		t.Errorf("%d messages wait and the gauge has %d, want 1 and 1", st.Unconfirmed, met.unconfirmed.get())
	}
	f.b.Mute(false)
	waitFor(t, "the end of the runtime", func() bool { return len(f.m.Status()) == 0 })
	if n := met.unconfirmed.get(); n != 0 {
		t.Errorf("the gauge has %d in the end, want 0", n)
	}
}

// TestBrokerClientsWithoutRun checks that nothing waits for a client while the Manager
// does not run, as when a Node ends: what it still has fails at once.
func TestBrokerClientsWithoutRun(t *testing.T) {
	f := newBrokers(t)
	s := f.compile(nil, Config{Upstream: brokerUpstream(kafka)})
	f.kept(f.upstream(s, events))
	_ = s.Close()
	if f.left() != 0 || len(f.m.Status()) != 0 {
		t.Errorf("%d clients and %d runtimes are left", f.left(), len(f.m.Status()))
	}
	if err := f.m.AwaitBrokers(t.Context()); err != nil {
		t.Errorf("AwaitBrokers without a client = %v", err)
	}
}

// failing is a client of the broker in memory with a fault that shows while it closes.
type failing struct{ messaging.Publisher }

// Close implements messaging.Publisher.
func (c failing) Close(ctx context.Context) {
	c.Publisher.Close(ctx)
	panic("orders/7 is not in the table")
}

// TestBrokerClientPanicsAtItsEnd checks a client that panics while it closes, on a
// goroutine of Run and on that of the snapshot which leaves it: it counts as closed, so no
// Drain waits for it and its runtime is gone, and the next clients end as well. The log has
// the type of the panic with its stack, and not the value.
func TestBrokerClientPanicsAtItsEnd(t *testing.T) {
	for _, running := range []bool{true, false} {
		t.Run(fmt.Sprintf("running %t", running), func(t *testing.T) {
			f := newBrokers(t, func(o *Options) {
				open := o.Brokers[kafka]
				o.Brokers[kafka] = func(p messaging.Producer) (messaging.Publisher, error) {
					pub, err := open(p)
					return failing{pub}, err
				}
			})
			if running {
				f.run()
			}
			for range 2 {
				s := f.compile(nil, Config{Upstream: brokerUpstream(kafka)})
				f.log.take()
				_ = s.Close()
				if err := f.m.AwaitBrokers(t.Context()); err != nil || f.left() != 0 || len(f.m.Status()) != 0 {
					t.Fatalf("AwaitBrokers = %v with %d clients and %d runtimes left", err, f.left(), len(f.m.Status()))
				}
				got := f.log.take()
				if len(got) != 1 || !strings.HasPrefix(got[0], `level=ERROR msg="message broker client panic recovered" upstream=events panic_type=string stack=`) ||
					!strings.Contains(got[0], "failing.Close") || strings.Contains(got[0], "orders/7") {
					t.Errorf("the log says\n%s\nwant one line with the type of the panic and its stack", strings.Join(got, "\n"))
				}
			}
		})
	}
}

// TestBrokerDrain checks AwaitBrokers, for which a Drain waits after the last request: it
// returns once every client is closed, with the last confirmation or with the end of the
// time that the Drain has.
func TestBrokerDrain(t *testing.T) {
	f := newBrokers(t)
	f.run()
	s := f.compile(nil, Config{Upstream: brokerUpstream(kafka)})
	f.kept(f.upstream(s, events))
	_ = s.Close()
	over := errors.New("the time is over")
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(over)
	if err := f.m.AwaitBrokers(ctx); !errors.Is(err, over) {
		t.Errorf("AwaitBrokers at the end of its time = %v, want the cause", err)
	}
	done := make(chan error, 1)
	go func() { done <- f.m.AwaitBrokers(t.Context()) }()
	f.b.Mute(false)
	if err := <-done; err != nil || f.left() != 0 {
		t.Errorf("AwaitBrokers = %v with %d clients left", err, f.left())
	}
}

// TestBrokerProtocolChanges checks a name whose Upstream changes from HTTP to a broker and
// back: each has a runtime of its own, so that the older snapshot goes on with its own,
// and only that of the newest writes the gauges and the reasons of the name.
func TestBrokerProtocolChanges(t *testing.T) {
	f := newBrokers(t)
	f.run()
	srv := newServer(t, status(200, "ok"))
	met := newMetrics()
	web := newUpstream(events, srv.addr)
	first := f.compile(nil, Config{Upstream: web, Metrics: met.m})
	f.b.Stop(nil)
	second := f.compile(nil, Config{Upstream: brokerUpstream(kafka), Metrics: met.m})
	if !f.status.held(catalog.ReasonBrokerUnreachable, events) || met.degraded[emit.UpDegradedBrokerUnreachable].get() != 1 {
		t.Error("a broker that does not answer degrades nothing")
	}
	if r, err := f.upstream(first, events).Leg(t.Context(), outbound(exchange("GET", "/"), nil), Target{}); err != nil || r.Status != 200 {
		t.Errorf("a leg of the older snapshot = %v, %v", r, err)
	}
	if n := len(f.m.Status()); n != 2 {
		t.Errorf("%d runtimes while both snapshots live, want 2", n)
	}
	f.compile(nil, Config{Upstream: web, Metrics: met.m})
	if f.status.held(catalog.ReasonBrokerUnreachable, events) || met.degraded[emit.UpDegradedBrokerUnreachable].get() != 0 {
		t.Error("the reason stays after the Upstream has another protocol")
	}
	_, _ = first.Close(), second.Close()
	waitFor(t, "the end of the client", func() bool { return f.left() == 0 })
	if st := f.m.Status(); len(st) != 1 || st[0].Broker != nil {
		t.Errorf("status in the end = %+v, want that of the HTTP Upstream", st)
	}
}

// TestBrokerRotation checks a secret that gets a new value: a client that signs in with it
// opens beside the first, takes the messages once it is connected, and the first one ends
// after its messages.
func TestBrokerRotation(t *testing.T) {
	f := newBrokers(t)
	f.run()
	secrets := newTurning(map[string]string{"password": "one"})
	s := f.compile(secrets, Config{Upstream: brokerUpstream(nats, password)})
	u := f.upstream(s, events)
	f.b.Mute(true)
	o, _ := f.order("first", nil)
	first := f.start(t.Context(), u, o)
	waitFor(t, "the first message", func() bool { return len(f.b.Received()) == 1 })
	old := f.client()
	if err := secrets.turn("password", "two"); err != nil {
		t.Fatal(err)
	}
	cs := f.b.Clients()
	if len(cs) != 2 || cs[0] != old || passwordOf(cs[1]) != "two" {
		t.Fatalf("after the new value the broker has %d clients, want the old one, which has a message, and one with the new value", len(cs))
	}
	o, _ = f.order("second", nil)
	second := f.start(t.Context(), u, o)
	waitFor(t, "the second message", func() bool { return len(f.b.Received()) == 2 })
	f.b.Mute(false)
	for i, got := range []<-chan outcome{first, second} {
		if r := <-got; r.err != nil || r.resp.Status != 202 {
			t.Errorf("message %d = %v, %v", i+1, r.resp, r.err)
		}
	}
	waitFor(t, "the end of the old client", func() bool { return f.left() == 1 })
	if c := f.client(); c != cs[1] {
		t.Error("the client with the old value stays")
	}
	if f.status.held(catalog.ReasonBrokerUnreachable, events) {
		t.Error("the rotation degrades the Node")
	}
}

// refuses has the broker refuse the password given.
func (f *brokers) refuses(text string) {
	f.signIn = func(p *messaging.Producer) error {
		if string(p.SignIn.Basic.Password.Reveal()) == text {
			return errors.New("wrong password")
		}
		return nil
	}
}

// say gives the client c a state of its own.
func say(c *messagingtest.Client, kind resilience.Kind) {
	if kind == resilience.KindNone {
		c.Say(messaging.State{Connected: true})
		return
	}
	c.Say(messaging.State{Err: &messaging.Error{Kind: kind, Err: errors.New("gone")}})
}

// TestBrokerRotationBeforeTheBroker checks a new value that the broker does not know yet:
// the client with the old one goes on, and nothing is degraded, until the broker takes the
// new value or the connection with the old one is lost.
func TestBrokerRotationBeforeTheBroker(t *testing.T) {
	for _, tc := range []struct {
		name string
		then func(old, next *messagingtest.Client)
		// held says that the Node has no connection afterwards.
		held bool
	}{
		{"the broker learns it", func(_, next *messagingtest.Client) { say(next, resilience.KindNone) }, false},
		{"the old connection is lost", func(old, _ *messagingtest.Client) { say(old, resilience.KindReset) }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBrokers(t)
			f.run()
			secrets := newTurning(map[string]string{"password": "one"})
			s := f.compile(secrets, Config{Upstream: brokerUpstream(nats, password)})
			u, old := f.upstream(s, events), f.client()
			f.refuses("two")
			if err := secrets.turn("password", "two"); err != nil {
				t.Fatal(err)
			}
			f.clk.Advance(time.Hour)
			cs := f.b.Clients()
			if len(cs) != 2 || cs[0] != old || f.status.held(catalog.ReasonBrokerUnreachable, events) || !f.brokerStatus().Connected {
				t.Fatalf("with a value that the broker refuses it has %d clients, degraded %t", len(cs), f.status.held(catalog.ReasonBrokerUnreachable, events))
			}
			o, _ := f.order("with the old value", nil)
			o.Deadline = time.Time{}
			if r, err := u.Leg(t.Context(), o, Target{}); err != nil || r.Status != 202 {
				t.Fatalf("a message meanwhile = %v, %v", r, err)
			}
			tc.then(old, cs[1])
			waitFor(t, "the end of the old client", func() bool { return f.left() == 1 })
			if f.client() != cs[1] || f.status.held(catalog.ReasonBrokerUnreachable, events) != tc.held {
				t.Errorf("afterwards the Node is degraded: %t, want %t", f.status.held(catalog.ReasonBrokerUnreachable, events), tc.held)
			}
			say(cs[1], resilience.KindNone)
			if f.status.held(catalog.ReasonBrokerUnreachable, events) {
				t.Error("the Node stays degraded with a connection")
			}
		})
	}
}

// TestBrokerRotationAgain checks further values while the client with a new one still
// tries: each takes the place of the one before, and the value that the first client has
// ends the try.
func TestBrokerRotationAgain(t *testing.T) {
	f := newBrokers(t)
	f.run()
	secrets := newTurning(map[string]string{"password": "one"})
	f.compile(secrets, Config{Upstream: brokerUpstream(nats, password)})
	old := f.client()
	f.signIn = func(*messaging.Producer) error { return errors.New("not yet") }
	passwords := func() (out []string) {
		for _, c := range f.b.Clients() {
			out = append(out, passwordOf(c))
		}
		return out
	}
	for _, step := range []struct {
		value string
		want  []string
	}{
		{"two", []string{"one", "two"}},
		{"two", []string{"one", "two"}},
		{"three", []string{"one", "three"}},
		{"one", []string{"one"}},
	} {
		if err := secrets.turn("password", step.value); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the clients of "+step.value, func() bool { return f.left() == len(step.want) })
		if got := passwords(); !slices.Equal(got, step.want) || f.b.Clients()[0] != old {
			t.Errorf("after the value %s the clients have %v, want %v", step.value, got, step.want)
		}
	}
}

// TestBrokerRotationOfTheNewestSnapshot checks which secrets count while two snapshots
// share a client: those of the newest, and those of the older one again when the newest
// never serves. Nobody watches them once both are gone.
func TestBrokerRotationOfTheNewestSnapshot(t *testing.T) {
	f := newBrokers(t)
	f.run()
	older, newer := newTurning(map[string]string{"password": "one"}), newTurning(map[string]string{"password": "one"})
	s := f.compile(older, Config{Upstream: brokerUpstream(nats, password)})
	next, err := f.m.Compile(t.Context(), Input{Upstreams: []Config{{Upstream: brokerUpstream(nats, password)}}, Secrets: newer})
	if err != nil {
		t.Fatal(err)
	}
	first := f.client()
	if err := older.turn("password", "older"); err != nil {
		t.Fatal(err)
	}
	if f.client() != first {
		t.Error("a value of the older snapshot opened a client")
	}
	if err := newer.turn("password", "newer"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the client with the value of the newest", func() bool { return f.left() == 1 && passwordOf(f.client()) == "newer" })
	_ = next.Close()
	waitFor(t, "the client with the value of the older", func() bool { return f.left() == 1 && passwordOf(f.client()) == "older" })
	_ = s.Close()
	waitFor(t, "the end", func() bool { return f.left() == 0 })
	if a, b := older.watchers(), newer.watchers(); a != 0 || b != 0 {
		t.Errorf("%d and %d watch the secrets of snapshots that are gone", a, b)
	}
}

// TestBrokerRotationRefused checks a new value that no broker could take: the client with
// the old one goes on, and the store hears of it.
func TestBrokerRotationRefused(t *testing.T) {
	cause := errors.New("no seed of an nkey")
	var f *brokers
	f = newBrokers(t, func(o *Options) {
		o.Brokers[nats] = func(p messaging.Producer) (messaging.Publisher, error) {
			if passwordIs(&p, "bad") {
				return nil, cause
			}
			return f.b.Open(p)
		}
	})
	secrets := newTurning(map[string]string{"password": "good"})
	f.compile(secrets, Config{Upstream: brokerUpstream(nats, password)})
	first := f.client()
	if err := secrets.turn("password", "bad"); !errors.Is(err, cause) || codeOf(err) != codeUnresolved {
		t.Errorf("the store hears %v, want %s with the cause", err, codeUnresolved)
	}
	if f.client() != first || f.left() != 1 {
		t.Error("the client did not stay")
	}

	f = newBrokers(t)
	secrets = newTurning(map[string]string{"aws": "key"})
	f.compile(secrets, Config{Upstream: brokerUpstream(kafka, func(s *v1alpha1.UpstreamSpec) {
		s.Messaging.Credentials = &v1alpha1.MessagingCredentials{SigV4: &v1alpha1.AISigV4{
			Region: "eu-west-1", Source: v1alpha1.SigV4CredentialsStatic, AccessKeyID: "AKIA1", SecretAccessKey: fileValue("aws"),
		}}
	})})
	if err := secrets.turn("aws", " \n"); codeOf(err) != codeUnresolved || f.left() != 1 {
		t.Errorf("for an empty key the store hears %v, want %s, and the client stays", err, codeUnresolved)
	}
}

// passwordIs reports whether p signs in with the password text.
func passwordIs(p *messaging.Producer, text string) bool {
	return p.SignIn.Basic != nil && string(p.SignIn.Basic.Password.Reveal()) == text
}

// TestBrokerUnreachable checks the degraded reason and the status through the life of a
// connection: nothing is said while the first try is under way, a broker that is away or
// refuses the sign-in is, and the reason goes with the next connection, or with the
// Upstream.
func TestBrokerUnreachable(t *testing.T) {
	f := newBrokers(t)
	f.b.Stop(&messaging.Error{Kind: resilience.KindTLS, Err: errors.New("unknown authority")})
	met := newMetrics()
	s := f.compile(nil, Config{Upstream: brokerUpstream(kafka), Metrics: met.m})
	for _, step := range []struct {
		name string
		do   func()
		want BrokerStatus
		held bool
	}{
		{"away from the start", func() {}, BrokerStatus{Kind: "tls"}, true},
		{"there", f.b.Start, BrokerStatus{Connected: true}, false},
		{"away", func() { f.b.Stop(errors.New("EOF")) }, BrokerStatus{Kind: "reset"}, true},
		{"refusing the sign-in", func() { f.b.RefuseSignIn(errors.New("who are you")); f.b.Start() }, BrokerStatus{Kind: "refused", Reason: "the broker refused the sign-in of the Node"}, true},
		{"there again", func() { f.b.RefuseSignIn(nil) }, BrokerStatus{Connected: true}, false},
		{"gone for good", func() { f.b.Stop(nil) }, BrokerStatus{Kind: "connect"}, true},
	} {
		step.do()
		if got := f.brokerStatus(); got != step.want {
			t.Errorf("%s: status %+v, want %+v", step.name, got, step.want)
		}
		if held, g := f.status.held(catalog.ReasonBrokerUnreachable, events), met.degraded[emit.UpDegradedBrokerUnreachable].get(); held != step.held || (g == 1) != step.held {
			t.Errorf("%s: degraded %t and the gauge %d, want %t", step.name, held, g, step.held)
		}
	}
	f.compile(nil)
	_ = s.Close()
	if f.status.held(catalog.ReasonBrokerUnreachable, events) {
		t.Error("the reason outlives the Upstream")
	}
}

// TestBrokerFirstTry checks that a client whose first try has not ended says nothing, and
// that a Hot Reload to one keeps what the client before it said.
func TestBrokerFirstTry(t *testing.T) {
	quiet := true
	var tell func(messaging.State)
	f := newBrokers(t, func(o *Options) {
		open := o.Brokers[kafka]
		o.Brokers[kafka] = func(p messaging.Producer) (messaging.Publisher, error) {
			if quiet {
				tell = p.OnState
				p.OnState = nil
			}
			return open(p)
		}
	})
	s := f.compile(nil, Config{Upstream: brokerUpstream(kafka)})
	if got := f.brokerStatus(); got != (BrokerStatus{}) || f.status.held(catalog.ReasonBrokerUnreachable, events) {
		t.Errorf("status during the first try = %+v", got)
	}
	tell(messaging.State{Err: &messaging.Error{Kind: resilience.KindConnect}})
	f.compile(nil, Config{Upstream: brokerUpstream(kafka, func(s *v1alpha1.UpstreamSpec) { s.ConnectTimeout = dur(5 * time.Second) })})
	_ = s.Close()
	if !f.status.held(catalog.ReasonBrokerUnreachable, events) {
		t.Error("the next client cleared the reason before its first try has ended")
	}
	tell(messaging.State{Connected: true})
	if f.status.held(catalog.ReasonBrokerUnreachable, events) {
		t.Error("the reason stays although the client is connected")
	}
}

// TestBrokerUpstreamWithoutTopic checks an Upstream that only event sources read from: no
// client publishes for it, and a leg to it is an error of the Node.
func TestBrokerUpstreamWithoutTopic(t *testing.T) {
	f := newBrokers(t)
	s := f.compile(nil, Config{Upstream: brokerUpstream(kafka, func(s *v1alpha1.UpstreamSpec) { s.Messaging.Topic = "" })})
	if f.left() != 0 {
		t.Error("a client is open that nothing publishes with")
	}
	o, _ := f.order("x", nil)
	if _, err := f.upstream(s, events).Leg(t.Context(), o, Target{}); codeOf(err) != codeFault {
		t.Errorf("a leg = %v, want %s", err, codeFault)
	}
	if got := f.brokerStatus(); got != (BrokerStatus{NoClient: true}) {
		t.Errorf("status = %+v, want that of an Upstream without a client", got)
	}
}
