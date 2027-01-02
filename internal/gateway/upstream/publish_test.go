// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// message compiles src as the expression messaging.<field>.
func message(t *testing.T, field, src string) expr.Program {
	t.Helper()
	places := map[string]expr.PlaceID{
		"topicExpression": expr.PlaceMessagingTopic, "key": expr.PlaceMessagingKey,
		"headers": expr.PlaceMessagingHeaders, "messageId": expr.PlaceMessagingID,
	}
	return celtest.Program(t, celtest.At(places[field]), src)
}

// order returns the request POST /orders with the body text, whole in memory as the gate
// of its Route leaves it, and a deadline in 15 s. The body holds its memory until Reset.
func (f *brokers) order(text string, h snapshot.LegHooks) (*snapshot.Outbound, *body.Request) {
	f.t.Helper()
	q := &body.Request{}
	if err := q.Prepare(f.t.Context(), strings.NewReader(text), int64(len(text)), true, 1<<20, f.bodies, 0); err != nil {
		f.t.Fatal(err)
	}
	o := outbound(exchange(http.MethodPost, "/orders"), h)
	o.Body, o.Deadline = q, f.clk.Now().Add(15*time.Second)
	o.Trace = &emit.Decision{TraceID: [16]byte{0: 0xab, 15: 0x01}, ServerSpanID: [8]byte{0: 0xcd, 7: 0x02}}
	return o, q
}

// orderID is the ID of the message of an order that has none of its own.
const orderID = "ab000000000000000000000000000001-cd00000000000002"

// outcome is how a leg ended.
type outcome struct {
	resp *snapshot.UpstreamResponse
	err  error
}

// start runs a leg of u on a goroutine of its own.
func (f *brokers) start(ctx context.Context, u *Upstream, o *snapshot.Outbound) <-chan outcome {
	got := make(chan outcome, 1)
	go func() {
		r, err := u.Leg(ctx, o, Target{})
		got <- outcome{r, err}
	}()
	return got
}

// serve compiles an Upstream of protocol p with the expressions x and returns it.
func (f *brokers) serve(p v1alpha1.UpstreamProtocol, x *Messaging, met *metrics, mods ...func(*v1alpha1.UpstreamSpec)) *Upstream {
	f.t.Helper()
	c := Config{Upstream: brokerUpstream(p, mods...), Messaging: x}
	if met != nil {
		c.Metrics = met.m
	}
	return f.upstream(f.compile(newTurning(map[string]string{"password": "secret"}), c), events)
}

// attemptsOf sets retries.attempts.
func attemptsOf(n int32) func(*v1alpha1.UpstreamSpec) {
	return func(s *v1alpha1.UpstreamSpec) { s.Retries = &v1alpha1.Retries{Attempts: ptr(n)} }
}

// sayMessage writes a message as the broker got it.
func sayMessage(m *messaging.Message) string {
	var b strings.Builder
	b.WriteString(m.Topic + " key=" + string(m.Key) + " value=" + string(m.Value) + " id=" + m.ID)
	for _, h := range m.Headers {
		b.WriteString(" " + h.Name + ":" + h.Value)
	}
	return b.String()
}

// TestPublishMessage checks what becomes of a request: the topic, the key and the headers,
// those in the order of their names and the trace context of the attempt after them, the
// ID, and as the value the bytes of the body, of which nobody makes a copy. Nothing else
// of the request goes along.
func TestPublishMessage(t *testing.T) {
	trace := " traceparent:" + injected
	for _, tc := range []struct {
		name  string
		x     *Messaging
		mod   func(*v1alpha1.UpstreamSpec)
		value string
		want  string
	}{
		{"a topic alone", nil, nil, `{"id":7}`, `orders key= value={"id":7} id=` + orderID + trace},
		{"no content", nil, nil, "", `orders key= value= id=` + orderID + trace},
		{
			"every expression",
			&Messaging{
				Topic: message(t, "topicExpression", `"orders." + request.headers["region"]`),
				Key:   message(t, "key", `request.method + request.path`), MessageID: message(t, "messageId", `request.headers["idempotency-key"]`),
				Headers: map[string]expr.Program{"z-last": message(t, "headers", `"z"`), "a-first": message(t, "headers", `request.headers["region"]`)},
			},
			func(s *v1alpha1.UpstreamSpec) { s.Messaging.Topic = "" }, "x",
			`orders.eu key=POST/orders value=x id=i-1 a-first:eu z-last:z` + trace,
		},
		{
			"an empty key and an empty ID",
			&Messaging{Key: message(t, "key", `""`), MessageID: message(t, "messageId", `""`)}, nil, "x",
			`orders key= value=x id=` + orderID + trace,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBrokers(t)
			mod := tc.mod
			if mod == nil {
				mod = func(*v1alpha1.UpstreamSpec) {}
			}
			u := f.serve(kafka, tc.x, nil, mod)
			o, q := f.order(tc.value, nil)
			h := o.X.Header()
			h.Set("Region", "eu")
			h.Set("Idempotency-Key", "i-1")
			o.X.Vars().Request.Header = h
			r, err := u.Leg(t.Context(), o, Target{})
			if err != nil || r.Status != 202 || r.Body != http.NoBody || len(r.Header) != 0 || r.Upstream != events || r.Attempts != 1 || r.Endpoint != "" {
				t.Fatalf("Leg = %+v, %v; want 202 without content", r, err)
			}
			ms := f.b.Received()
			if len(ms) != 1 || sayMessage(&ms[0]) != tc.want {
				t.Fatalf("the broker got %+v, want %q", ms, tc.want)
			}
			if gate := q.Buffered(); len(gate) > 0 && &gate[0] != &ms[0].Value[0] {
				t.Error("the value is a copy of the body")
			}
			if tc.x == nil && ms[0].Key != nil {
				t.Error("a message without a key has an empty one")
			}
		})
	}
}

// TestPublishPolicies checks the Phases of the Upstream around a message: the first
// onUpstreamRequest may change all that the message is made of, its body too, the
// confirmation is a response 202 that onUpstreamResponseHeaders may add fields to, and a
// later attempt sends the message as the first one made it.
func TestPublishPolicies(t *testing.T) {
	f := newBrokers(t)
	u := f.serve(nats, &Messaging{
		Topic: message(t, "topicExpression", `"orders." + request.headers["region"]`), MessageID: message(t, "messageId", `request.query["id"]`),
	}, nil, func(s *v1alpha1.UpstreamSpec) { s.Messaging.Topic = "" })
	n, closed := 0, 0
	f.b.Answer(func(*messaging.Message) error {
		if n++; n == 1 {
			return messaging.Refused(messaging.ReasonBusy, errors.New("no leader"))
		}
		return nil
	})
	h := &hooks{
		onRequest: func(leg *filter.Leg) *filter.Response {
			r := leg.Request
			if b, err := io.ReadAll(r.Body); leg.Attempt == 1 && (err != nil || string(b) != "as it came") {
				t.Errorf("a Policy reads %q, %v", b, err)
			}
			r.Header.Set("Region", []string{"", "eu", "us"}[leg.Attempt])
			r.URL.RawQuery = "id=" + []string{"", "one", "two"}[leg.Attempt]
			r.Body = &held{Reader: strings.NewReader("rewritten"), closed: &closed}
			return nil
		},
		onHeaders: func(leg *filter.Leg) (bool, *filter.Response) {
			if leg.Response != nil {
				leg.Response.Header.Set("X-Event", "stored")
			}
			return false, nil
		},
	}
	o, _ := f.order("as it came", h)
	r, err := u.Leg(t.Context(), o, Target{})
	if err != nil || r.Status != 202 || r.Attempts != 2 || r.Header.Get("X-Event") != "stored" {
		t.Fatalf("Leg = %+v, %v", r, err)
	}
	want := "orders.eu key= value=rewritten id=one traceparent:" + injected
	for i, m := range f.b.Received() {
		if got := sayMessage(&m); got != want {
			t.Errorf("attempt %d sent %q, want %q", i+1, got, want)
		}
	}
	if want := []string{`begin events ""`, "request 1 ", "headers 1 error refused", "request 2 ", "headers 2 202", "end"}; !slices.Equal(h.list(), want) {
		t.Errorf("Phases = %q, want %q", h.list(), want)
	}
	if want := []string{"request 1 under 1", "headers 1 under 1", "request 2 under 2", "headers 2 under 2"}; !slices.Equal(h.listUnder(), want) {
		t.Errorf("spans of the Phases = %q, want %q", h.listUnder(), want)
	}
	if closed != 2 {
		t.Errorf("%d bodies of the Policy are closed, want that of each attempt", closed)
	}
}

// held is the body of a request that a Policy put in the place of the client's.
type held struct {
	*strings.Reader
	closed *int
}

func (b *held) Close() error { *b.closed++; return nil }

func (b *held) Hold() (value []byte, release func(), err error) {
	value, err = io.ReadAll(b.Reader)
	return value, func() {}, err
}

// TestPublishAnswers checks the answer of each way in which a message can end, and what the
// client and a quota hear of it: the code, the reason of a refusal in fixed words, never in
// those of the broker, and whether the message reached a broker. Whoever would send the
// message again hears whether a broker may have it, and whether it refused it for good.
func TestPublishAnswers(t *testing.T) {
	said := errors.New("secret words of the broker")
	refused := func(r messaging.Reason) func(*brokers) {
		return func(f *brokers) { f.b.Answer(func(*messaging.Message) error { return messaging.Refused(r, said) }) }
	}
	for _, tc := range []struct {
		name string
		mods []func(*v1alpha1.UpstreamSpec)
		// before is what the broker is told before the leg, and during once it has the
		// message, or waits for the connection.
		before, during func(f *brokers)
		code, detail   string
		kind           string
		attempts       int
		reached        bool
		// left says that the message reached a broker that refused it, and has nothing of
		// it, and final that it did so for good.
		left, final bool
	}{
		{name: "confirmed", attempts: 1, reached: true},
		{name: "acks none", mods: []func(*v1alpha1.UpstreamSpec){func(s *v1alpha1.UpstreamSpec) { s.Messaging.Acks = ptr(v1alpha1.MessagingAcksNone) }}, before: func(f *brokers) { f.b.Mute(true) }, attempts: 1, reached: true},
		{name: "a value over maxValueBytes", mods: []func(*v1alpha1.UpstreamSpec){func(s *v1alpha1.UpstreamSpec) { s.Messaging.MaxValueBytes = ptr(v1alpha1.ByteSize(4)) }}, code: "RZ-RT-003"},
		{name: "no connection in time", before: func(f *brokers) { f.b.Stop(nil) }, during: func(f *brokers) { f.pass(time.Second) }, code: "RZ-UP-001", kind: "connect", attempts: 1},
		{name: "no connection over TLS", before: func(f *brokers) { f.b.Stop(&messaging.Error{Kind: resilience.KindTLS, Err: said}) }, during: func(f *brokers) { f.pass(time.Second) }, code: "RZ-UP-002", kind: "tls", attempts: 1},
		{name: "a refused sign-in", before: func(f *brokers) { f.b.RefuseSignIn(said) }, during: func(f *brokers) { f.pass(time.Second) }, code: "RZ-UP-013", detail: "the broker refused the sign-in of the Node", kind: "refused", attempts: 1},
		{name: "a connection that ends", before: func(f *brokers) { f.b.Mute(true) }, during: func(f *brokers) { f.b.Stop(said) }, code: "RZ-UP-004", kind: "reset", attempts: 1, reached: true},
		{
			name: "no connection before the time of the attempt is over", mods: []func(*v1alpha1.UpstreamSpec){func(s *v1alpha1.UpstreamSpec) {
				s.ConnectTimeout, s.Retries.PerTryTimeout = dur(3*time.Second), dur(2*time.Second)
			}},
			before: func(f *brokers) { f.b.Stop(nil) }, during: func(f *brokers) { f.pass(2 * time.Second) }, code: "RZ-UP-003", kind: "timeout", attempts: 1,
		},
		{name: "no confirmation in time", before: func(f *brokers) { f.b.Mute(true) }, during: func(f *brokers) { f.pass(15 * time.Second) }, code: "RZ-UP-003", kind: "timeout", attempts: 1, reached: true},
		{name: "refused for now", before: refused(messaging.ReasonReplicas), code: "RZ-UP-013", detail: "too few replicas are in sync", kind: "refused", attempts: 1, reached: true, left: true},
		{
			name: "refused for now and stored all the same",
			before: func(f *brokers) {
				f.b.Answer(func(*messaging.Message) error {
					return &messaging.Error{Kind: resilience.KindRefused, Reason: messaging.ReasonReplicas, Kept: true, Err: said}
				})
			},
			code: "RZ-UP-013", detail: "too few replicas are in sync", kind: "refused", attempts: 1, reached: true,
		},
		{name: "refused for good", before: refused(messaging.ReasonUnknownTopic), code: "RZ-UP-013", detail: "the broker has no such topic", kind: "refused", attempts: 1, reached: true, left: true, final: true},
		{
			name: "retries without an answer", mods: []func(*v1alpha1.UpstreamSpec){attemptsOf(1)},
			before: func(f *brokers) { f.b.Stop(nil) }, during: func(f *brokers) { f.pass(time.Second); f.pass(time.Second) }, code: "RZ-UP-007", kind: "connect", attempts: 2,
		},
		{name: "retries that are refused", mods: []func(*v1alpha1.UpstreamSpec){attemptsOf(2)}, before: refused(messaging.ReasonQuota), code: "RZ-UP-013", detail: "a quota of the broker is used up", kind: "refused", attempts: 3, reached: true, left: true},
		{
			name: "a try without an answer before one that is refused", mods: []func(*v1alpha1.UpstreamSpec){attemptsOf(1)},
			before: func(f *brokers) {
				f.b.Answer(func(*messaging.Message) error {
					if len(f.b.Received()) == 1 {
						return &messaging.Error{Kind: resilience.KindReset, Err: said}
					}
					return messaging.Refused(messaging.ReasonQuota, said)
				})
			},
			code: "RZ-UP-013", detail: "a quota of the broker is used up", kind: "refused", attempts: 2, reached: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBrokers(t)
			u := f.serve(nats, nil, nil, append([]func(*v1alpha1.UpstreamSpec){attemptsOf(0)}, tc.mods...)...)
			if tc.before != nil {
				tc.before(f)
			}
			o, _ := f.order("value", nil)
			o.Reached, o.Taken = new(atomic.Bool), new(atomic.Bool)
			got := f.start(t.Context(), u, o)
			if tc.during != nil {
				if tc.reached {
					waitFor(t, "the message", func() bool { return len(f.b.Received()) > 0 })
				}
				tc.during(f)
			}
			r := <-got
			if tc.code == "" {
				if r.err != nil || r.resp.Status != 202 || r.resp.Attempts != tc.attempts {
					t.Fatalf("Leg = %+v, %v; want 202 after %d attempts", r.resp, r.err, tc.attempts)
				}
			} else {
				var le *LegError
				if !errors.As(r.err, &le) || codeOf(r.err) != tc.code || le.Detail != tc.detail || le.Attempts != tc.attempts || tc.kind != "" && le.Kind.String() != tc.kind || le.Upstream != events {
					t.Fatalf("Leg = %#v (%v); want %s, detail %q, kind %q after %d attempts", le, r.err, tc.code, tc.detail, tc.kind, tc.attempts)
				}
				if le.Final != tc.final {
					t.Errorf("Final = %t, want %t", le.Final, tc.final)
				}
				if strings.Contains(r.err.Error(), "secret words") {
					t.Errorf("the error %q has the words of the broker", r.err)
				}
			}
			if o.Reached.Load() != tc.reached || o.Taken.Load() != (tc.reached && !tc.left) {
				t.Errorf("Reached = %t and Taken = %t, want %t and %t", o.Reached.Load(), o.Taken.Load(), tc.reached, tc.reached && !tc.left)
			}
			if st := f.brokerStatus(); st.Unconfirmed != 0 {
				t.Errorf("%d messages wait after the leg", st.Unconfirmed)
			}
		})
	}
}

// pass waits until something on the clock is due in d, and lets the time pass.
func (f *brokers) pass(d time.Duration) {
	f.t.Helper()
	if err := f.clk.BlockUntilDue(f.t.Context(), f.clk.Now().Add(d)); err != nil {
		f.t.Fatal(err)
	}
	f.clk.Advance(d)
}

// TestPublishWaitsForTheConnection checks a message that finds no connection: it goes out
// once there is one within connectTimeout, in its first attempt.
func TestPublishWaitsForTheConnection(t *testing.T) {
	f := newBrokers(t)
	u := f.serve(kafka, nil, nil)
	f.b.Stop(errors.New("gone"))
	o, _ := f.order("x", nil)
	got := f.start(t.Context(), u, o)
	if err := f.clk.BlockUntilDue(t.Context(), f.clk.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	f.clk.Advance(900 * time.Millisecond)
	f.b.Start()
	if r := <-got; r.err != nil || r.resp.Attempts != 1 {
		t.Errorf("Leg = %+v, %v; want 202 in one attempt", r.resp, r.err)
	}
}

// TestPublishPlaces checks the messages that may wait for their confirmation: 1,024 of an
// Upstream, those of every snapshot and client together. The next one is RZ-UP-012 at once,
// without an attempt and with nothing for the circuit breaker. A place is free again once
// its leg has ended and the client has let go of the message.
func TestPublishPlaces(t *testing.T) {
	f := newBrokers(t)
	met := newMetrics()
	// Messages without a confirmation open no circuit breaker here.
	never := celtest.Program(t, celtest.At(expr.PlaceFailureWhen), "false")
	serve := func(u *v1alpha1.Upstream) *Upstream {
		return f.upstream(f.compile(nil, Config{Upstream: u, FailureWhen: never, Metrics: met.m}), events)
	}
	older := serve(brokerUpstream(kafka))
	newer := serve(brokerUpstream(kafka, func(s *v1alpha1.UpstreamSpec) { s.ConnectTimeout = dur(3 * time.Second) }))
	f.b.Mute(true)
	f.b.Keep(true)
	deadline := f.clk.Now().Add(15 * time.Second)
	var legs []<-chan outcome
	for i := range maxUnconfirmed {
		o := outbound(exchange(http.MethodPost, "/"), nil)
		legs = append(legs, f.start(t.Context(), []*Upstream{older, newer}[i%2], o))
	}
	waitFor(t, "1,024 messages", func() bool { return len(f.b.Received()) == maxUnconfirmed })
	if n := met.unconfirmed.get(); n != maxUnconfirmed {
		t.Errorf("the gauge has %d, want %d", n, maxUnconfirmed)
	}
	full := func(when string) {
		t.Helper()
		was := f.m.Status()[0].Breaker
		for _, u := range []*Upstream{older, newer} {
			o, q := f.order("x", nil)
			o.Reached = new(atomic.Bool)
			_, err := u.Leg(t.Context(), o, Target{})
			var le *LegError
			if !errors.As(err, &le) || codeOf(err) != "RZ-UP-012" || !errors.Is(err, resilience.ErrUnconfirmed) || le.Attempts != 0 || le.Detail != "" || o.Reached.Load() {
				t.Errorf("%s: Leg = %#v, want RZ-UP-012 without an attempt", when, err)
			}
			q.Reset()
		}
		if st := f.m.Status()[0].Breaker; st != was {
			t.Errorf("%s: the circuit breaker went from %+v to %+v", when, was, st)
		}
	}
	full("with every place taken")
	if err := f.clk.BlockUntilAllDue(t.Context(), deadline, maxUnconfirmed); err != nil {
		t.Fatal(err)
	}
	f.clk.Set(deadline)
	for _, got := range legs {
		if r := <-got; codeOf(r.err) != "RZ-UP-003" {
			t.Fatalf("Leg = %v, want RZ-UP-003", r.err)
		}
	}
	full("with every message still at its client")
	f.b.Mute(false)
	waitFor(t, "the free places", func() bool { return met.unconfirmed.get() == 0 })
	if n := f.brokerStatus().Unconfirmed; n != 0 {
		t.Errorf("status has %d messages that wait, want 0", n)
	}
}

// TestPublishClientLeaves checks a client that leaves while its message waits for the
// connection, for the confirmation or for the next attempt: the leg ends at once, and what
// becomes of the message counts as nothing for the circuit breaker, the attempts and the
// log. A quota hears whether a broker may have the message.
func TestPublishClientLeaves(t *testing.T) {
	gone := errors.New("the client left")
	for _, tc := range []struct {
		name   string
		before func(*brokers)
		ready  func(*brokers) bool
		// counted is set for an attempt that had ended when the client left, and reached
		// where a broker may have the message.
		counted, reached bool
	}{
		{"waiting for the connection", func(f *brokers) { f.b.Stop(nil) }, func(f *brokers) bool { return f.clk.Pending() == 2 }, false, false},
		{"waiting for the confirmation", func(f *brokers) { f.b.Mute(true) }, func(f *brokers) bool { return len(f.b.Received()) == 1 }, false, true},
		{"waiting for the next attempt", func(f *brokers) {
			f.b.Answer(func(*messaging.Message) error { return messaging.Refused(messaging.ReasonBusy, nil) })
		}, func(f *brokers) bool { return f.clk.sleepers.Load() == 1 }, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBrokers(t, func(o *Options) { o.Rand = highSource{} })
			met := newMetrics()
			u := f.serve(nats, nil, met)
			tc.before(f)
			f.log.take()
			ctx, leave := context.WithCancelCause(t.Context())
			h := &hooks{}
			o, q := f.order("x", h)
			o.Reached = new(atomic.Bool)
			got := f.start(ctx, u, o)
			waitFor(t, "the message", func() bool { return tc.ready(f) })
			leave(gone)
			r := <-got
			if o.Reached.Load() != tc.reached {
				t.Errorf("Reached = %t, want %t", o.Reached.Load(), tc.reached)
			}
			if r.err == nil || !tc.counted && !errors.Is(r.err, gone) {
				t.Errorf("Leg = %+v, %v; want the cause", r.resp, r.err)
			}
			stats := f.m.Status()[0].Breaker
			counted := len(met.attempts.list()) == 1 && stats.WindowLegs == 1 && len(f.log.take()) == 1
			if counted != tc.counted {
				t.Errorf("attempts %v, %d legs at the breaker; counted %t, want %t", met.attempts.list(), stats.WindowLegs, counted, tc.counted)
			}
			if n := f.brokerStatus().Unconfirmed; n != 0 {
				t.Errorf("%d messages wait for a client that left", n)
			}
			if q.Reset(); f.bodies.Used() != 0 {
				t.Errorf("%d bytes are reserved in the end", f.bodies.Used())
			}
			if l := h.list(); l[len(l)-1] != "end" {
				t.Errorf("Phases = %q, want the leg ended", l)
			}
		})
	}
}

// highSource draws the largest number, so a backoff is as long as it can be.
type highSource struct{}

func (highSource) Uint64() uint64 { return 1<<64 - 2 }

// TestPublishReleasedLater checks a client that reads a message after its request is over:
// the body and the texts of the message stay as they were, in the buffer budget and in
// memory that no other request gets, until the client lets go of them.
func TestPublishReleasedLater(t *testing.T) {
	f := newBrokers(t)
	u := f.serve(kafka, &Messaging{Key: message(t, "key", `request.headers["key"]`), Headers: map[string]expr.Program{"h": message(t, "headers", `request.headers["key"]`)}}, nil)
	f.b.Mute(true)
	f.b.Keep(true)
	value, key := strings.Repeat("value ", 2000), strings.Repeat("k", 20000)
	o, q := f.order(value, nil)
	o.X.Header().Set("Key", key)
	o.X.Vars().Request.Header = o.X.Header()
	got := f.start(t.Context(), u, o)
	waitFor(t, "the message", func() bool { return len(f.b.Received()) == 1 })
	f.pass(15 * time.Second)
	if r := <-got; codeOf(r.err) != "RZ-UP-003" {
		t.Fatalf("Leg = %v, want RZ-UP-003", r.err)
	}
	q.Reset()
	if want := int64(3 * body.Increment); f.bodies.Used() != want {
		t.Errorf("%d bytes are reserved while the client has the message, want %d: the body, and the key and the header of 40,000 bytes", f.bodies.Used(), want)
	}
	for range 4 {
		_, other := f.order(strings.Repeat("X", len(value)), nil)
		other.Reset()
	}
	m := f.b.Received()[0]
	if string(m.Value) != value || string(m.Key) != key || m.Headers[0].Value != key {
		t.Error("the message changed after its request")
	}
	f.b.Mute(false)
	waitFor(t, "the release", func() bool { return f.bodies.Used() == 0 && f.brokerStatus().Unconfirmed == 0 })
}

// TestPublishReleasedAlongside runs messages whose clients let go of them on goroutines of
// their own, before and after the legs and the requests end, for the race detector: in the
// end nothing is reserved and nobody waits.
func TestPublishReleasedAlongside(t *testing.T) {
	f := newBrokers(t)
	u := f.serve(nats, nil, nil)
	f.b.Keep(true)
	var wg sync.WaitGroup
	for i := range 64 {
		wg.Go(func() {
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			text := strings.Repeat(string(rune('a'+i%26)), 100+i)
			o, q := f.order(text, nil)
			got := f.start(ctx, u, o)
			if i%2 == 0 {
				leave()
			}
			if r := <-got; i%2 == 1 && (r.err != nil || r.resp.Status != 202) {
				t.Errorf("Leg = %v", r.err)
			}
			q.Reset()
		})
		f.b.Mute(i%3 == 0)
	}
	f.b.Mute(false)
	wg.Wait()
	waitFor(t, "the release", func() bool { return f.bodies.Used() == 0 && f.brokerStatus().Unconfirmed == 0 })
}

// TestPublishMemory checks a Node without room for the texts that a request makes of its
// message: RZ-RT-004 before any attempt, as for a body.
func TestPublishMemory(t *testing.T) {
	f := newBrokers(t, func(o *Options) { o.Bodies = body.NewBudget(2*body.Increment, nil) })
	u := f.serve(kafka, &Messaging{Key: message(t, "key", `request.headers["key"]`)}, nil)
	o, _ := f.order("x", nil)
	o.X.Header().Set("Key", strings.Repeat("k", 3*body.Increment))
	o.X.Vars().Request.Header = o.X.Header()
	_, err := u.Leg(t.Context(), o, Target{})
	var le *LegError
	if codeOf(err) != "RZ-RT-004" || !errors.As(err, &le) || le.Attempts != 0 || len(f.b.Received()) != 0 {
		t.Errorf("Leg = %v, want RZ-RT-004 before any attempt", err)
	}
	if n := f.brokerStatus().Unconfirmed; n != 0 {
		t.Errorf("%d messages wait", n)
	}
}

// TestPublishExpressions checks an expression that fails for a request, or gives what the
// message cannot take: RZ-RT-015 before any attempt, counted under the field. What the
// client reads names the field and the rule and holds nothing of the text.
func TestPublishExpressions(t *testing.T) {
	header := func(src string) map[string]expr.Program {
		return map[string]expr.Program{"trace-of": message(t, "headers", src)}
	}
	const bad = `request.headers["bad"]`
	for _, tc := range []struct {
		name     string
		protocol v1alpha1.UpstreamProtocol
		x        *Messaging
		bad      string
		field    int
		detail   string
	}{
		{"a topic that fails", kafka, &Messaging{Topic: message(t, "topicExpression", `request.headers["absent"]`)}, "", emit.CELTopicExpression, "messaging.topicExpression: " + failedExpression},
		{"no topic", kafka, &Messaging{Topic: message(t, "topicExpression", `""`)}, "", emit.CELTopicExpression, "messaging.topicExpression: it is empty"},
		{"a topic of a system", nats, &Messaging{Topic: message(t, "topicExpression", bad)}, "$SYS.private", emit.CELTopicExpression, "messaging.topicExpression: it begins with $, as the names do by which clients control a broker"},
		{"a topic that Kafka has not", kafka, &Messaging{Topic: message(t, "topicExpression", bad)}, "private/topic", emit.CELTopicExpression, "messaging.topicExpression: a topic of Kafka holds only ASCII letters, digits, ., _ and -"},
		{"a wildcard", mqtt, &Messaging{Topic: message(t, "topicExpression", bad)}, "private/#", emit.CELTopicExpression, "messaging.topicExpression: a message goes to one topic of MQTT, so + and # are not in it"},
		{"a key that fails", kafka, &Messaging{Key: message(t, "key", `request.headers["absent"]`)}, "", emit.CELKey, "messaging.key: " + failedExpression},
		{"a header that fails", nats, &Messaging{Headers: header(`request.headers["absent"]`)}, "", emit.CELHeaders, "messaging.headers.trace-of: " + failedExpression},
		{"a header of two lines", nats, &Messaging{Headers: header(bad)}, "private\r\nX: y", emit.CELHeaders, "messaging.headers.trace-of: it holds CR, LF or U+0000"},
		{"an ID that fails", kafka, &Messaging{MessageID: message(t, "messageId", `request.headers["absent"]`)}, "", emit.CELMessageID, "messaging.messageId: " + failedExpression},
		{"an ID of two lines", kafka, &Messaging{MessageID: message(t, "messageId", bad)}, "private\n", emit.CELMessageID, "messaging.messageId: it holds CR, LF or U+0000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBrokers(t)
			met := newMetrics()
			u := f.serve(tc.protocol, tc.x, met, func(s *v1alpha1.UpstreamSpec) {
				if tc.x.Topic != nil {
					s.Messaging.Topic = ""
				}
			})
			o, _ := f.order("x", nil)
			o.Reached = new(atomic.Bool)
			o.X.Header()["Bad"] = []string{tc.bad}
			o.X.Vars().Request.Header = o.X.Header()
			_, err := u.Leg(t.Context(), o, Target{})
			var le *LegError
			if codeOf(err) != "RZ-RT-015" || !errors.As(err, &le) || le.Detail != tc.detail || le.Attempts != 0 || o.Reached.Load() {
				t.Fatalf("Leg = %#v (%v), want RZ-RT-015 before any attempt with the detail %q", le, err, tc.detail)
			}
			if tc.bad != "" && strings.Contains(err.Error(), "private") {
				t.Errorf("the error %q holds the text", err)
			}
			for i, c := range met.cel {
				if want := i == tc.field; (c.get() == 1) != want {
					t.Errorf("field %d counts %d errors, want the one of field %d alone", i, c.get(), tc.field)
				}
			}
			if st := f.m.Status()[0]; len(f.b.Received()) != 0 || st.Breaker.WindowLegs != 0 || st.Broker.Unconfirmed != 0 || len(met.attempts.list()) != 0 {
				t.Errorf("after an expression without a result: %+v, attempts %v", st, met.attempts.list())
			}
			if sp := f.tracer.list(); len(sp) != 1 || sp[0].errType != "RZ-RT-015" {
				t.Errorf("spans = %+v, want one with the code", sp)
			}
		})
	}
}

// TestPublishRetries checks which attempts repeat a message: after every error that retryOn
// takes, which is every kind without one, never after a refusal for good, whatever retryOn
// or a Policy says, and with kafka none at all, whose client repeats by itself. Each of them
// sends the same message.
func TestPublishRetries(t *testing.T) {
	always := func(t *testing.T, src string) expr.Program {
		t.Helper()
		return celtest.Program(t, celtest.At(expr.PlaceRetryOn), src)
	}
	asks := func(*filter.Leg) (bool, *filter.Response) { return true, nil }
	for _, tc := range []struct {
		name     string
		protocol v1alpha1.UpstreamProtocol
		retryOn  expr.Program
		policy   func(*filter.Leg) (bool, *filter.Response)
		answer   error
		attempts int
		code     string
	}{
		{"refused for now", mqtt, nil, nil, messaging.Refused(messaging.ReasonBusy, nil), 3, "RZ-UP-013"},
		{"reset", mqtt, nil, nil, &messaging.Error{Kind: resilience.KindReset}, 3, "RZ-UP-007"},
		{"TLS", mqtt, nil, nil, &messaging.Error{Kind: resilience.KindTLS}, 1, "RZ-UP-002"},
		{"retryOn refused", nats, always(t, `error != null && error.kind == "refused"`), nil, messaging.Refused(messaging.ReasonBusy, nil), 3, "RZ-UP-013"},
		{"retryOn another kind", nats, always(t, `error != null && error.kind == "connect"`), nil, messaging.Refused(messaging.ReasonBusy, nil), 1, "RZ-UP-013"},
		{"retryOn that fails", nats, always(t, `response.status == 503`), nil, messaging.Refused(messaging.ReasonBusy, nil), 1, "RZ-UP-013"},
		{"a Policy that asks", nats, always(t, `false`), asks, messaging.Refused(messaging.ReasonBusy, nil), 3, "RZ-UP-013"},
		{"refused for good with retryOn", nats, always(t, `true`), nil, messaging.Refused(messaging.ReasonNoStream, nil), 1, "RZ-UP-013"},
		{"refused for good with a Policy", nats, nil, asks, messaging.Refused(messaging.ReasonTooLarge, nil), 1, "RZ-UP-013"},
		{"a confirmation that retryOn takes", nats, always(t, `response != null && response.status == 202`), nil, nil, 3, ""},
		{"kafka", kafka, nil, asks, messaging.Refused(messaging.ReasonReplicas, nil), 1, "RZ-UP-013"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBrokers(t)
			met := newMetrics()
			u := f.upstream(f.compile(nil, Config{Upstream: brokerUpstream(tc.protocol, attemptsOf(2)), RetryOn: tc.retryOn, Metrics: met.m}), events)
			if tc.answer != nil {
				f.b.Answer(func(*messaging.Message) error { return tc.answer })
			}
			o, q := f.order("the value", &hooks{onHeaders: tc.policy})
			r, err := u.Leg(t.Context(), o, Target{})
			if codeOf(err) != tc.code || tc.code == "" && r.Status != 202 {
				t.Errorf("Leg = %+v, %v; want %q", r, err, tc.code)
			}
			ms := f.b.Received()
			if len(ms) != tc.attempts || len(met.attempts.list()) != tc.attempts || met.retries.get() != uint64(tc.attempts-1) { //nolint:gosec // G115: at least one attempt.
				t.Fatalf("%d messages, attempts %v, %d retries; want %d attempts", len(ms), met.attempts.list(), met.retries.get(), tc.attempts)
			}
			for _, m := range ms {
				if m.ID != orderID || &m.Value[0] != &q.Buffered()[0] || sayMessage(&m) != sayMessage(&ms[0]) {
					t.Errorf("an attempt sends %q, want what the first one sent", sayMessage(&m))
				}
			}
			if n := met.cel[emit.CELRetryOn].get(); (n == 1) != (tc.name == "retryOn that fails") {
				t.Errorf("%d errors of retryOn", n)
			}
		})
	}
}

// TestPublishRetryThatCannotStart checks a retry that is wanted and cannot be had: with the
// retry budget spent, which counts, with the circuit breaker open after the delay, and with
// the leg at its end by then. The leg ends with what its last attempt came to, and the last
// one with RZ-UP-003.
func TestPublishRetryThatCannotStart(t *testing.T) {
	busy := func(*messaging.Message) error { return messaging.Refused(messaging.ReasonBusy, nil) }
	sleeping := func(f *brokers, n int32) {
		f.t.Helper()
		waitFor(f.t, "the delay of a retry", func() bool { return f.clk.sleepers.Load() == n })
	}
	check := func(t *testing.T, got <-chan outcome, code string) {
		t.Helper()
		var le *LegError
		if r := <-got; codeOf(r.err) != code || !errors.As(r.err, &le) || le.Attempts != 1 {
			t.Errorf("Leg = %v, want %s after one attempt", r.err, code)
		}
	}
	serve := func(t *testing.T) (*brokers, *metrics, *Upstream) {
		t.Helper()
		// The delays are as long as they can be.
		f, met := newBrokers(t, func(o *Options) { o.Rand = highSource{} }), newMetrics()
		u := f.serve(nats, nil, met)
		f.b.Answer(busy)
		return f, met, u
	}
	leg := func(f *brokers, u *Upstream) <-chan outcome {
		o, _ := f.order("", nil)
		return f.start(f.t.Context(), u, o)
	}
	t.Run("the budget", func(t *testing.T) {
		const atOnce = 3 // The retries that a few legs may have at a time.
		f, met, u := serve(t)
		for range atOnce {
			leg(f, u)
		}
		sleeping(f, atOnce)
		check(t, leg(f, u), "RZ-UP-013")
		if n := met.budget.get(); n != 1 {
			t.Errorf("%d retries found no budget, want 1", n)
		}
		f.clk.Advance(time.Second)
		sleeping(f, 0)
	})
	t.Run("the breaker", func(t *testing.T) {
		f, _, u := serve(t)
		got := leg(f, u)
		sleeping(f, 1)
		once := f.serve(nats, nil, nil, attemptsOf(0))
		for !once.Open() {
			<-leg(f, once)
		}
		f.clk.Advance(time.Second)
		check(t, got, "RZ-UP-013")
	})
	t.Run("the deadline", func(t *testing.T) {
		f, _, u := serve(t)
		got := leg(f, u)
		sleeping(f, 1)
		f.clk.Jump(time.Minute)
		check(t, got, "RZ-UP-003")
	})
}

// TestPublishRetrySettings checks that retries.backoff and retries.budget hold for the
// messages to a broker where the Node itself repeats them: the delays double from base up to
// max, and with room for one retry in flight a second leg gets none.
func TestPublishRetrySettings(t *testing.T) {
	serve := func(t *testing.T, r v1alpha1.Retries) (*brokers, *metrics, func() <-chan outcome) {
		t.Helper()
		// The delays are as long as they can be.
		f, met := newBrokers(t, func(o *Options) { o.Rand = highSource{} }), newMetrics()
		u := f.serve(nats, nil, met, func(s *v1alpha1.UpstreamSpec) { s.Retries = &r })
		f.b.Answer(func(*messaging.Message) error { return messaging.Refused(messaging.ReasonBusy, nil) })
		return f, met, func() <-chan outcome {
			o, _ := f.order("x", nil)
			return f.start(t.Context(), u, o)
		}
	}
	check := func(t *testing.T, got <-chan outcome, attempts int) {
		t.Helper()
		var le *LegError
		if r := <-got; codeOf(r.err) != "RZ-UP-013" || !errors.As(r.err, &le) || le.Attempts != attempts {
			t.Errorf("Leg = %v, want RZ-UP-013 after %d attempts", r.err, attempts)
		}
	}
	t.Run("backoff", func(t *testing.T) {
		f, _, leg := serve(t, v1alpha1.Retries{
			Attempts: ptr(int32(3)), Backoff: &v1alpha1.RetryBackoff{Base: dur(time.Second), Max: dur(2500 * time.Millisecond)},
		})
		got := leg()
		for _, delay := range []time.Duration{time.Second, 2 * time.Second, 2500 * time.Millisecond} {
			f.pass(delay)
		}
		check(t, got, 4)
	})
	t.Run("budget", func(t *testing.T) {
		f, met, leg := serve(t, v1alpha1.Retries{Budget: &v1alpha1.RetryBudget{Percent: ptr(int32(0)), Min: ptr(int32(1))}})
		first := leg()
		waitFor(t, "the delay of the retry", func() bool { return f.clk.sleepers.Load() == 1 })
		check(t, leg(), 1)
		if n := met.budget.get(); n != 1 {
			t.Errorf("%d retries found no budget, want 1", n)
		}
		f.clk.Advance(time.Second)
		check(t, first, 2)
	})
}

// TestPublishTimesOfAttempts checks how long an attempt lasts: retries.perTryTimeout, or
// without it the time left in equal parts, for nats and mqtt, and for kafka as long as the
// leg, whose client bounds its own.
func TestPublishTimesOfAttempts(t *testing.T) {
	perTry := func(s *v1alpha1.UpstreamSpec) {
		s.Timeout = dur(6 * time.Second)
		s.Retries = &v1alpha1.Retries{Attempts: ptr(int32(1)), PerTryTimeout: dur(2 * time.Second)}
	}
	halves := func(s *v1alpha1.UpstreamSpec) { s.Timeout = dur(6 * time.Second) }
	for _, tc := range []struct {
		name     string
		protocol v1alpha1.UpstreamProtocol
		mod      func(*v1alpha1.UpstreamSpec)
		lasts    []time.Duration
	}{
		{"nats with perTryTimeout", nats, perTry, []time.Duration{2 * time.Second, 2 * time.Second}},
		{"mqtt without", mqtt, halves, []time.Duration{3 * time.Second, 3 * time.Second}},
		{"kafka with perTryTimeout", kafka, perTry, []time.Duration{6 * time.Second}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBrokers(t)
			u := f.serve(tc.protocol, nil, nil, tc.mod)
			f.b.Mute(true)
			o, _ := f.order("x", nil)
			got := f.start(t.Context(), u, o)
			for _, d := range tc.lasts {
				f.pass(d)
			}
			var le *LegError
			if r := <-got; codeOf(r.err) != "RZ-UP-003" || !errors.As(r.err, &le) || le.Attempts != len(tc.lasts) {
				t.Errorf("Leg = %v, want RZ-UP-003 after %d attempts", r.err, len(tc.lasts))
			}
		})
	}
}

// TestPublishAnswersOfPolicies checks an onUpstreamRequest Policy that answers itself: the
// message is not made, nothing goes to the broker, and nothing counts for the breaker. An
// answer of onUpstreamResponseHeaders takes the place of how the attempt ended, which
// counts.
func TestPublishAnswersOfPolicies(t *testing.T) {
	gen := &filter.Response{Status: 418}
	refused := messaging.Refused(messaging.ReasonBusy, nil)
	for _, tc := range []struct {
		name               string
		h                  *hooks
		attempts, messages int
		breaker            [2]int // legs and failures
	}{
		{"before the first attempt", &hooks{onRequest: func(*filter.Leg) *filter.Response { return gen }}, 0, 0, [2]int{}},
		{"before a later one", &hooks{onRequest: func(leg *filter.Leg) *filter.Response {
			if leg.Attempt == 2 {
				return gen
			}
			return nil
		}}, 1, 1, [2]int{}},
		{"on an error", &hooks{onHeaders: func(*filter.Leg) (bool, *filter.Response) { return false, gen }}, 1, 1, [2]int{1, 1}},
		{"on the confirmation", &hooks{onHeaders: func(leg *filter.Leg) (bool, *filter.Response) {
			if leg.Attempt == 2 {
				return false, gen
			}
			return true, nil
		}}, 2, 2, [2]int{1, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBrokers(t)
			u := f.serve(nats, nil, nil)
			n := 0
			f.b.Answer(func(*messaging.Message) error {
				if n++; n == 1 {
					return refused
				}
				return nil
			})
			o, _ := f.order("x", tc.h)
			r, err := u.Leg(t.Context(), o, Target{})
			if err != nil || r.Generated != gen || r.Status != 418 || r.Attempts != tc.attempts || r.Upstream != events {
				t.Errorf("Leg = %+v, %v; want the answer of the Policy after %d attempts", r, err, tc.attempts)
			}
			st := f.m.Status()[0]
			if len(f.b.Received()) != tc.messages || st.Broker.Unconfirmed != 0 || [2]int{st.Breaker.WindowLegs, st.Breaker.WindowFailures} != tc.breaker {
				t.Errorf("%d messages, %d wait, breaker %+v; want %d messages and %v", len(f.b.Received()), st.Broker.Unconfirmed, st.Breaker, tc.messages, tc.breaker)
			}
		})
	}
}

// TestPublishBreaker checks the circuit breaker of a broker Upstream: it opens while no
// broker answers, since nothing ejects one, refuses messages with RZ-UP-005, and closes
// again once messages are confirmed. Refusals for good are no failures: the broker works.
func TestPublishBreaker(t *testing.T) {
	f := newBrokers(t)
	u := f.serve(nats, nil, nil, attemptsOf(0))
	leg := func() <-chan outcome {
		o, q := f.order("x", nil)
		q.Reset()
		return f.start(t.Context(), u, o)
	}
	f.b.Answer(func(*messaging.Message) error { return messaging.Refused(messaging.ReasonUnknownTopic, nil) })
	for range 30 {
		if r := <-leg(); codeOf(r.err) != "RZ-UP-013" {
			t.Fatalf("Leg = %v, want RZ-UP-013", r.err)
		}
	}
	if u.Open() {
		t.Fatal("refusals for good opened the breaker")
	}
	f.b.Answer(nil)
	u = f.serve(nats, nil, nil, attemptsOf(0), func(s *v1alpha1.UpstreamSpec) { s.ConnectTimeout = dur(100 * time.Millisecond) })
	f.b.Stop(nil)
	n := 0
	for ; !u.Open(); n++ {
		got := leg()
		f.pass(100 * time.Millisecond)
		if r := <-got; codeOf(r.err) != "RZ-UP-001" || n > 100 {
			t.Fatalf("Leg %d = %v, want RZ-UP-001 until the breaker opens", n, r.err)
		}
	}
	if r := <-leg(); codeOf(r.err) != "RZ-UP-005" {
		t.Errorf("Leg with the breaker open = %v, want RZ-UP-005", r.err)
	}
	f.b.Start()
	f.clk.Advance(time.Minute)
	for range 3 {
		if r := <-leg(); r.err != nil {
			t.Fatalf("Leg once the broker is back = %v", r.err)
		}
	}
	if st := f.m.Status()[0].Breaker.State; st != resilience.StateClosed {
		t.Errorf("the breaker is %v after three confirmations, want closed", st)
	}
}

// TestPublishFailureWhen checks that failureWhen reads a confirmation as a response 202 and
// every other end as an error of its kind.
func TestPublishFailureWhen(t *testing.T) {
	f := newBrokers(t)
	when := celtest.Program(t, celtest.At(expr.PlaceFailureWhen), `response != null ? response.status == 202 : error.kind != "refused"`)
	u := f.upstream(f.compile(nil, Config{Upstream: brokerUpstream(nats, attemptsOf(0)), FailureWhen: when}), events)
	for _, tc := range []struct {
		answer error
		failed int
	}{
		{nil, 1},
		{messaging.Refused(messaging.ReasonBusy, nil), 1},
		{&messaging.Error{Kind: resilience.KindReset}, 2},
	} {
		f.b.Answer(func(*messaging.Message) error { return tc.answer })
		o, _ := f.order("x", nil)
		_, _ = u.Leg(t.Context(), o, Target{})
		if got := f.m.Status()[0].Breaker.WindowFailures; got != tc.failed {
			t.Errorf("after %v the breaker has %d failures, want %d", tc.answer, got, tc.failed)
		}
	}
}

// TestPublishTelemetry checks what one leg of two attempts writes: a span of kind PRODUCER
// for each, with the destination and the ID of the message, where the broker put it and no
// HTTP status, the attempts by status and error kind, their durations, and the time that the
// Node waited for the broker.
func TestPublishTelemetry(t *testing.T) {
	f := newBrokers(t)
	met := newMetrics()
	u := f.serve(nats, nil, met)
	n := 0
	f.b.Answer(func(*messaging.Message) error {
		if n++; n == 1 {
			return &messaging.Error{Kind: resilience.KindReset, Err: errors.New("EOF")}
		}
		return nil
	})
	o, _ := f.order("x", nil)
	ex := &excluder{}
	o.Excluder = ex
	o.Trace.Sampled = true
	if r, err := u.Leg(t.Context(), o, Target{}); err != nil || r.Status != 202 {
		t.Fatalf("Leg = %+v, %v", r, err)
	}
	says := []string{"messaging.destination.name orders", "messaging.message.id " + orderID}
	want := []spanRecord{
		{attrs: emit.UpstreamAttrs{Attempt: 1, Messaging: "nats"}, errType: "reset", says: says},
		{attrs: emit.UpstreamAttrs{Attempt: 2, Messaging: "nats"}, says: append(slices.Clone(says), "messaging.destination.partition.id 0", "messaging.kafka.offset 1")},
	}
	got := f.tracer.list()
	if !slices.EqualFunc(got, want, func(a, b spanRecord) bool {
		return a.attrs == b.attrs && a.status == b.status && a.errType == b.errType && slices.Equal(a.says, b.says)
	}) {
		t.Errorf("spans = %+v\nwant %+v", got, want)
	}
	if l := met.attempts.list(); !slices.Equal(l, []string{"reset", "202"}) || met.duration.n.Load() != 2 || met.retries.get() != 1 {
		t.Errorf("attempts %v, %d durations, %d retries", l, met.duration.n.Load(), met.retries.get())
	}
	if exs := met.duration.exemplars(); len(exs) != 2 || exs[0].TraceID != o.Trace.TraceID {
		t.Errorf("exemplars = %+v, want the trace of the request at both", exs)
	}
	if ex.enters != 2 || ex.leaves != 2 || ex.unbalanced {
		t.Errorf("the wait for the broker is marked %d and %d times, want 2 and 2 in turn", ex.enters, ex.leaves)
	}
}

// TestPublishMirror checks that no mirror leg goes to a broker Upstream.
func TestPublishMirror(t *testing.T) {
	f := newBrokers(t)
	u := f.serve(kafka, nil, nil)
	if err := u.set.Mirror(t.Context(), events, &snapshot.MirrorCopy{}); !errors.Is(err, filter.ErrNotAvailable) {
		t.Errorf("Mirror = %v, want filter.ErrNotAvailable", err)
	}
}

// TestPublishBodies checks the bodies that a leg can meet beside that of the gate: none at
// all, and a streamed one, which is an error of the Node since the gate of the Route rules
// it out.
func TestPublishBodies(t *testing.T) {
	f := newBrokers(t)
	u := f.serve(kafka, nil, nil)
	o, _ := f.order("x", nil)
	o.Body = nil
	if r, err := u.Leg(t.Context(), o, Target{}); err != nil || r.Status != 202 || len(f.b.Received()[0].Value) != 0 {
		t.Errorf("Leg without a body = %+v, %v", r, err)
	}
	o.Body = streamBody("streamed")
	if _, err := u.Leg(t.Context(), o, Target{}); codeOf(err) != codeFault {
		t.Errorf("Leg with a streamed body = %v, want %s", err, codeFault)
	}
	o.Body = nil
	o.Trace = nil
	if r, err := u.Leg(t.Context(), o, Target{}); err != nil || r.Status != 202 {
		t.Errorf("Leg without a trace = %+v, %v", r, err)
	}
}

// TestPublishClientGone checks a client of the broker that is closed under a message: the
// attempt is a connect error.
func TestPublishClientGone(t *testing.T) {
	f := newBrokers(t)
	u := f.serve(kafka, nil, nil)
	f.b.Clients()[0].Close(t.Context())
	o, _ := f.order("x", nil)
	if _, err := u.Leg(t.Context(), o, Target{}); codeOf(err) != "RZ-UP-001" {
		t.Errorf("Leg = %v, want RZ-UP-001", err)
	}
}
