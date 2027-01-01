// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// holder counts who still reads the message of a letter, and how often somebody began to.
type holder struct{ now, ever atomic.Int32 }

func (h *holder) hold() (release func()) {
	h.now.Add(1)
	h.ever.Add(1)
	return func() { h.now.Add(-1) }
}

// letterOf returns m as a dead letter, whose request has the path /orders.created and the
// header region with the value eu.
func letterOf(m *messaging.Message, notes ...messaging.Header) (*snapshot.Letter, *holder) {
	h := &holder{}
	return &snapshot.Letter{
		Message: m, Notes: notes, Hold: h.hold,
		Vars: &expr.Vars{Request: &expr.Request{Method: http.MethodPost, Scheme: "kafka", Path: "/orders.created", Header: http.Header{"Region": {"eu"}}}},
	}, h
}

// letters compiles an Upstream of protocol p with the expressions x, as serve does, and
// returns the Set that publishes letters to it.
func (f *brokers) letters(p v1alpha1.UpstreamProtocol, x *Messaging, met *metrics, mods ...func(*v1alpha1.UpstreamSpec)) *Set {
	f.t.Helper()
	return f.serve(p, x, met, mods...).set
}

// TestLetterAsItCame checks what a dead letter keeps of its message: the value, which
// nobody copies, the key where the protocol has one, the ID, and the headers in their
// order, but for those that the protocol cannot carry, those of an earlier dead letter and
// the one that the client writes for the ID, which is another one for NATS. The trace
// context is the one that the message came with.
func TestLetterAsItCame(t *testing.T) {
	const trace = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
	headers := []messaging.Header{
		{Name: "Partner", Value: "Zoë"},
		{Name: "a", Value: "1"},
		{Name: "A", Value: "2"},
		{Name: "a", Value: "1"},
		{Name: "traceparent", Value: trace},
		{Name: "raw", Value: "\xff\x00"},
		{Name: "two words", Value: "x"},
		{Name: "tab", Value: "x\ty"},
		{Name: "Nats-Rollup", Value: "all"},
		{Name: "ruralz-message-id", Value: "old"},
		{Name: "ruralz-dead-letter-code", Value: "RZ-RT-003"},
		{Name: "Ruralz-Dead-Letter-Else", Value: "x"},
	}
	notes := []messaging.Header{{Name: "ruralz-dead-letter-source", Value: "orders"}, {Name: "ruralz-dead-letter-status", Value: "404"}, {Name: "ruralz-dead-letter-topic", Value: "a\tb"}}
	for protocol, want := range map[v1alpha1.UpstreamProtocol]string{
		kafka: "orders key=k value=v\x00\xff id=orders/3/17 Partner:Zoë a:1 A:2 a:1 traceparent:" + trace +
			" raw:\xff\x00 two words:x tab:x\ty Nats-Rollup:all ruralz-dead-letter-source:orders ruralz-dead-letter-status:404 ruralz-dead-letter-topic:a\tb",
		nats: "orders key= value=v\x00\xff id=orders/3/17 Partner:Zoë a:1 A:2 a:1 traceparent:" + trace +
			" raw:\xff\x00 tab:x\ty ruralz-message-id:old ruralz-dead-letter-source:orders ruralz-dead-letter-status:404 ruralz-dead-letter-topic:a\tb",
		mqtt: "orders key= value=v\x00\xff id=orders/3/17 Partner:Zoë a:1 A:2 a:1 traceparent:" + trace +
			" two words:x Nats-Rollup:all ruralz-dead-letter-source:orders ruralz-dead-letter-status:404",
	} {
		t.Run(string(protocol), func(t *testing.T) {
			f := newBrokers(t)
			m := &messaging.Message{Key: []byte("k"), Value: []byte("v\x00\xff"), Headers: headers, ID: "orders/3/17"}
			l, h := letterOf(m, notes...)
			if final, err := f.letters(protocol, nil, nil).PublishLetter(t.Context(), events, l); final || err != nil {
				t.Fatalf("PublishLetter = %t, %v", final, err)
			}
			ms := f.b.Received()
			if len(ms) != 1 || sayMessage(&ms[0]) != want {
				t.Fatalf("the broker got %+v, want %q", ms, want)
			}
			if &ms[0].Value[0] != &m.Value[0] {
				t.Error("the value is a copy")
			}
			if len(m.Headers) != len(headers) || m.Topic != "" {
				t.Errorf("the message of the letter is %+v now", m)
			}
			if h.now.Load() != 0 || h.ever.Load() != 1 || f.bodies.Used() != 0 {
				t.Errorf("held %d times and by %d in the end, with %d bytes of the budget", h.ever.Load(), h.now.Load(), f.bodies.Used())
			}
		})
	}
}

// TestLetterWithoutAValue checks that a record without a value stays one, which a record
// of no bytes does not become.
func TestLetterWithoutAValue(t *testing.T) {
	f := newBrokers(t)
	s := f.letters(kafka, nil, nil)
	for _, null := range []bool{true, false} {
		l, _ := letterOf(&messaging.Message{Key: []byte("k"), Null: null})
		if final, err := s.PublishLetter(t.Context(), events, l); final || err != nil {
			t.Fatalf("PublishLetter = %t, %v", final, err)
		}
	}
	if ms := f.b.Received(); len(ms) != 2 || !ms[0].Null || ms[1].Null || len(ms[0].Value)+len(ms[1].Value) != 0 {
		t.Errorf("the broker got %+v, want a record without a value and one of no bytes", ms)
	}
}

// TestLetterOptions checks what the Upstream decides on: the topic, and before what the
// message has the key, the headers and the ID. Its expressions read the request of the
// message.
func TestLetterOptions(t *testing.T) {
	for _, tc := range []struct {
		name string
		p    v1alpha1.UpstreamProtocol
		x    *Messaging
		id   string
		want string
	}{
		{"none", kafka, nil, "id-1", "orders key=k value=v id=id-1 Content-Type:text/plain h:1 n:2"},
		{"topicExpression", kafka, &Messaging{Topic: message(t, "topicExpression", `"dead" + request.path.replace("/", "-")`)}, "id-1", "dead-orders.created key=k value=v id=id-1 Content-Type:text/plain h:1 n:2"},
		{"key", kafka, &Messaging{Key: message(t, "key", `request.headers["region"]`)}, "id-1", "orders key=eu value=v id=id-1 Content-Type:text/plain h:1 n:2"},
		{"an empty key", kafka, &Messaging{Key: message(t, "key", `""`)}, "id-1", "orders key= value=v id=id-1 Content-Type:text/plain h:1 n:2"},
		{"headers", nats, &Messaging{Headers: map[string]expr.Program{
			"content-type": message(t, "headers", `"application/json"`), "H": message(t, "headers", `request.method`), "N": message(t, "headers", `""`),
		}}, "id-1", "orders key= value=v id=id-1 H:POST N: content-type:application/json"},
		{"messageId", mqtt, &Messaging{MessageID: message(t, "messageId", `"dead-" + request.headers["region"]`)}, "id-1", "orders key= value=v id=dead-eu Content-Type:text/plain h:1 n:2"},
		{"an empty messageId", nats, &Messaging{MessageID: message(t, "messageId", `""`)}, "id-1", "orders key= value=v id=id-1 Content-Type:text/plain h:1 n:2"},
		{"a message without an ID", nats, nil, "", "orders key= value=v id= Content-Type:text/plain h:1 n:2"},
		{"an ID that the protocol cannot carry", mqtt, nil, "a\tb", "orders key= value=v id= Content-Type:text/plain h:1 n:2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBrokers(t)
			s := f.letters(tc.p, tc.x, nil, func(s *v1alpha1.UpstreamSpec) {
				if tc.x != nil && tc.x.Topic != nil {
					s.Messaging.Topic = ""
				}
			})
			l, _ := letterOf(
				&messaging.Message{Key: []byte("k"), Value: []byte("v"), ID: tc.id, Headers: []messaging.Header{{Name: "Content-Type", Value: "text/plain"}, {Name: "h", Value: "1"}}},
				messaging.Header{Name: "n", Value: "2"},
			)
			if final, err := s.PublishLetter(t.Context(), events, l); final || err != nil {
				t.Fatalf("PublishLetter = %t, %v", final, err)
			}
			ms := f.b.Received()
			if len(ms) != 1 || sayMessage(&ms[0]) != tc.want {
				t.Fatalf("the broker got %+v, want %q", ms, tc.want)
			}
			if tc.name == "an empty key" && ms[0].Key != nil {
				t.Error("the record has an empty key, want none")
			}
		})
	}
}

// TestLetterContentType checks the Content Type property of a message of MQTT, which goes
// before a header of that name and after one that the Upstream has.
func TestLetterContentType(t *testing.T) {
	own := &Messaging{Headers: map[string]expr.Program{"Content-Type": message(t, "headers", `"text/plain"`)}}
	for _, tc := range []struct {
		name string
		p    v1alpha1.UpstreamProtocol
		x    *Messaging
		want string
	}{
		{"to kafka", kafka, nil, "orders key= value=v id= content-type:application/json Content-Type:text/csv h:1"},
		{"to nats", nats, nil, "orders key= value=v id= content-type:application/json Content-Type:text/csv h:1"},
		{"to mqtt, whose client makes it the property again", mqtt, nil, "orders key= value=v id= content-type:application/json Content-Type:text/csv h:1"},
		{"the Upstream has one", kafka, own, "orders key= value=v id= h:1 Content-Type:text/plain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBrokers(t)
			l, _ := letterOf(&messaging.Message{Value: []byte("v"), Headers: []messaging.Header{{Name: "Content-Type", Value: "text/csv"}, {Name: "h", Value: "1"}}})
			l.ContentType = "application/json"
			if final, err := f.letters(tc.p, tc.x, nil).PublishLetter(t.Context(), events, l); final || err != nil {
				t.Fatalf("PublishLetter = %t, %v", final, err)
			}
			if ms := f.b.Received(); len(ms) != 1 || sayMessage(&ms[0]) != tc.want {
				t.Errorf("the broker got %+v, want %q", ms, tc.want)
			}
		})
	}
}

// TestLetterWithoutItsID checks a message whose own header has an ID that none goes out for:
// the header stays as it came.
func TestLetterWithoutItsID(t *testing.T) {
	f := newBrokers(t)
	l, _ := letterOf(&messaging.Message{Value: []byte("v"), Headers: []messaging.Header{{Name: "Ruralz-Message-Id", Value: "ü"}}})
	if final, err := f.letters(mqtt, nil, nil).PublishLetter(t.Context(), events, l); final || err != nil {
		t.Fatalf("PublishLetter = %t, %v", final, err)
	}
	if ms := f.b.Received(); len(ms) != 1 || sayMessage(&ms[0]) != "orders key= value=v id= Ruralz-Message-Id:ü" {
		t.Errorf("the broker got %+v, want the header as it came", ms)
	}
}

// TestLetterEnds checks each way in which a dead letter does not get through, and which of
// them are for good: a refusal for good, and what the Upstream cannot make a message of.
// Everything else may be over later. What the leg held is given back after each of them.
func TestLetterEnds(t *testing.T) {
	refused := func(r messaging.Reason) func(*brokers) {
		return func(f *brokers) {
			f.b.Answer(func(*messaging.Message) error { return messaging.Refused(r, errors.New("words of the broker")) })
		}
	}
	never := celtest.Program(t, celtest.At(expr.PlaceFailureWhen), "false")
	for _, tc := range []struct {
		name           string
		x              *Messaging
		mods           []func(*v1alpha1.UpstreamSpec)
		before, during func(f *brokers)
		code           string
		final          bool
		arrives        int
	}{
		{name: "refused for now", before: refused(messaging.ReasonReplicas), code: "RZ-UP-013", arrives: 1},
		{name: "refused for now again and again", mods: []func(*v1alpha1.UpstreamSpec){attemptsOf(2)}, before: refused(messaging.ReasonQuota), code: "RZ-UP-013", arrives: 3},
		{name: "refused for good", mods: []func(*v1alpha1.UpstreamSpec){attemptsOf(2)}, before: refused(messaging.ReasonUnknownTopic), code: "RZ-UP-013", final: true, arrives: 1},
		{name: "a refused sign-in", before: func(f *brokers) { f.b.RefuseSignIn(errors.New("no")) }, during: func(f *brokers) { f.pass(time.Second) }, code: "RZ-UP-013"},
		{name: "no broker", before: func(f *brokers) { f.b.Stop(nil) }, during: func(f *brokers) { f.pass(time.Second) }, code: "RZ-UP-001"},
		{name: "no answer", before: func(f *brokers) { f.b.Mute(true) }, during: func(f *brokers) { f.pass(15 * time.Second) }, code: "RZ-UP-003", arrives: 1},
		{name: "a connection that ends", before: func(f *brokers) { f.b.Mute(true) }, during: func(f *brokers) { f.b.Stop(nil) }, code: "RZ-UP-004", arrives: 1},
		{name: "a value that is too large for the Upstream", mods: []func(*v1alpha1.UpstreamSpec){func(s *v1alpha1.UpstreamSpec) { s.Messaging.MaxValueBytes = ptr(v1alpha1.ByteSize(4)) }}, code: "RZ-RT-003", final: true},
		{name: "an expression that fails", x: &Messaging{Key: message(t, "key", `request.headers["absent"]`)}, code: "RZ-RT-015", final: true},
		{name: "an expression that gives no topic", x: &Messaging{Topic: message(t, "topicExpression", `request.headers["region"] + "."`)}, mods: []func(*v1alpha1.UpstreamSpec){func(s *v1alpha1.UpstreamSpec) { s.Messaging.Topic = "" }}, code: "RZ-RT-015", final: true},
		{name: "an Upstream without a topic", mods: []func(*v1alpha1.UpstreamSpec){func(s *v1alpha1.UpstreamSpec) { s.Messaging.Topic = "" }}, code: codeFault, final: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBrokers(t)
			met := newMetrics()
			c := Config{
				Upstream:  brokerUpstream(nats, append([]func(*v1alpha1.UpstreamSpec){attemptsOf(0)}, tc.mods...)...),
				Messaging: tc.x, Metrics: met.m, FailureWhen: never,
			}
			s := f.compile(nil, c)
			if tc.before != nil {
				tc.before(f)
			}
			l, h := letterOf(&messaging.Message{Value: []byte("value"), ID: "id"})
			type end struct {
				final bool
				err   error
			}
			got := make(chan end, 1)
			go func() {
				final, err := s.PublishLetter(t.Context(), events, l)
				got <- end{final, err}
			}()
			if tc.during != nil {
				waitFor(t, "the message", func() bool { return len(f.b.Received()) == tc.arrives })
				tc.during(f)
			}
			if e := <-got; codeOf(e.err) != tc.code || e.final != tc.final || strings.Contains(e.err.Error(), "words of the broker") {
				t.Errorf("PublishLetter = %t, %v; want %t and %s", e.final, e.err, tc.final, tc.code)
			}
			if n := len(f.b.Received()); n != tc.arrives {
				t.Errorf("the broker got %d messages, want %d", n, tc.arrives)
			}
			if h.now.Load() != 0 || f.bodies.Used() != 0 || met.unconfirmed.get() != 0 {
				t.Errorf("in the end %d hold the message, with %d bytes of the budget and %d messages under way", h.now.Load(), f.bodies.Used(), met.unconfirmed.get())
			}
		})
	}
}

// taker takes the letters that no broker gets.
type taker struct {
	protocols []v1alpha1.UpstreamProtocol
	messages  []string
	nulls     []bool
}

func (k *taker) take(p v1alpha1.UpstreamProtocol, m *messaging.Message) {
	k.protocols, k.messages, k.nulls = append(k.protocols, p), append(k.messages, sayMessage(m)), append(k.nulls, m.Null)
}

// TestLetterTaken checks a letter that somebody takes in the place of the broker: it is the
// message that the broker would get, with the expressions of its Upstream, and an Upstream
// that has no client makes it as well. Nothing is sent or counted, however often, so a broker
// that is away and an open circuit breaker keep no letter back.
func TestLetterTaken(t *testing.T) {
	x := &Messaging{
		Topic: message(t, "topicExpression", `"dead" + request.path.replace("/", "-")`), MessageID: message(t, "messageId", `"dead-" + request.headers["region"]`),
		Headers: map[string]expr.Program{"region": message(t, "headers", `request.headers["region"]`)},
	}
	computed := func(s *v1alpha1.UpstreamSpec) { s.Messaging.Topic = "" }
	m := &messaging.Message{
		Key: []byte("k"), Value: []byte("v\x00\xff"), ID: "orders/3/17",
		Headers: []messaging.Header{{Name: "two words", Value: "x"}, {Name: "tab", Value: "x\ty"}, {Name: "a", Value: "1"}},
	}
	note := messaging.Header{Name: "ruralz-dead-letter-source", Value: "orders"}
	for protocol, want := range map[v1alpha1.UpstreamProtocol]string{
		kafka: "dead-orders.created key=k value=v\x00\xff id=dead-eu two words:x tab:x\ty a:1 region:eu ruralz-dead-letter-source:orders",
		nats:  "dead-orders.created key= value=v\x00\xff id=dead-eu tab:x\ty a:1 region:eu ruralz-dead-letter-source:orders",
		mqtt:  "dead-orders.created key= value=v\x00\xff id=dead-eu two words:x a:1 region:eu ruralz-dead-letter-source:orders",
	} {
		t.Run(string(protocol), func(t *testing.T) {
			f, met := newBrokers(t), newMetrics()
			sent := f.letters(protocol, x, nil, computed)
			l, _ := letterOf(m, note)
			if final, err := sent.PublishLetter(t.Context(), events, l); final || err != nil {
				t.Fatalf("PublishLetter = %t, %v", final, err)
			}
			if ms := f.b.Received(); len(ms) != 1 || sayMessage(&ms[0]) != want {
				t.Fatalf("the broker got %+v, want %q", ms, want)
			}
			_ = sent.Close()
			clients := len(f.b.Clients())
			f.b.Stop(nil)
			s := f.compile(newTurning(map[string]string{"password": "secret"}), Config{Upstream: brokerUpstream(protocol, computed), Messaging: x, Metrics: met.m, ReadOnly: true})
			if n := len(f.b.Clients()); n != clients {
				t.Errorf("%d clients are open, want none for an Upstream that nobody publishes to", n-clients)
			}
			k := &taker{}
			for range 2 {
				l, h := letterOf(m, note)
				l.Take = k.take
				if final, err := s.PublishLetter(t.Context(), events, l); final || err != nil {
					t.Fatalf("PublishLetter = %t, %v", final, err)
				}
				if h.now.Load() != 0 || h.ever.Load() != 1 || f.bodies.Used() != 0 || met.unconfirmed.get() != 0 {
					t.Errorf("held %d times and by %d in the end, with %d bytes of the budget and %d messages under way", h.ever.Load(), h.now.Load(), f.bodies.Used(), met.unconfirmed.get())
				}
			}
			if !slices.Equal(k.messages, []string{want, want}) || !slices.Equal(k.protocols, []v1alpha1.UpstreamProtocol{protocol, protocol}) {
				t.Errorf("taken are %q of %v, want %q twice", k.messages, k.protocols, want)
			}
			if n := len(met.attempts.list()); n != 0 || len(f.b.Received()) != 1 {
				t.Errorf("%d attempts count and the broker got %d messages, want none of the letters that were taken", n, len(f.b.Received())-1)
			}
		})
	}
}

// TestLetterTakenWithoutAValue checks that a record without a value is taken as one.
func TestLetterTakenWithoutAValue(t *testing.T) {
	f, k := newBrokers(t), &taker{}
	s := f.letters(kafka, nil, nil)
	for _, null := range []bool{true, false} {
		l, _ := letterOf(&messaging.Message{Null: null})
		l.Take = k.take
		if final, err := s.PublishLetter(t.Context(), events, l); final || err != nil {
			t.Fatalf("PublishLetter = %t, %v", final, err)
		}
	}
	if !slices.Equal(k.nulls, []bool{true, false}) {
		t.Errorf("without a value are %v, want the first one alone", k.nulls)
	}
}

// TestLetterTakenWithItsBody checks that the expressions of an Upstream read the JSON of a letter
// that somebody takes as of one that is published.
func TestLetterTakenWithItsBody(t *testing.T) {
	f, _ := newDecoding(t)
	k, x := &taker{}, keyed(t, `string(request.body.orderId)`)
	l, _ := letterOf(&messaging.Message{Value: []byte(`{"orderId":"o-7"}`), ID: "id-1"})
	l.Vars.Request.Header, l.Take = http.Header{"Content-Type": {"application/json"}}, k.take
	if final, err := f.letters(kafka, x, nil).PublishLetter(t.Context(), events, l); final || err != nil {
		t.Fatalf("PublishLetter = %t, %v", final, err)
	}
	if want := []string{`orders key=o-7 value={"orderId":"o-7"} id=id-1`}; !slices.Equal(k.messages, want) || f.bodies.Used() != 0 {
		t.Errorf("taken are %q with %d bytes of the budget in the end, want %q", k.messages, f.bodies.Used(), want)
	}
}

// TestLetterNotTaken checks what keeps a letter from being made where no broker gets it: it
// ends as one that is published, and nobody takes it.
func TestLetterNotTaken(t *testing.T) {
	noTopic := func(s *v1alpha1.UpstreamSpec) { s.Messaging.Topic = "" }
	for _, tc := range []struct {
		name   string
		x      *Messaging
		mod    func(*v1alpha1.UpstreamSpec)
		before func(u *Upstream)
		reads  []string
		code   string
		final  bool
		detail string
	}{
		{name: "a value that is too large for the Upstream", mod: func(s *v1alpha1.UpstreamSpec) { s.Messaging.MaxValueBytes = ptr(v1alpha1.ByteSize(4)) }, code: "RZ-RT-003", final: true},
		{
			name: "an expression that fails", x: &Messaging{Key: message(t, "key", `request.headers["absent"]`)}, code: "RZ-RT-015", final: true,
			detail: "messaging.key: the expression fails for this request",
		},
		{
			name: "a topic that its source reads", x: &Messaging{Topic: message(t, "topicExpression", `"orders"`)}, mod: noTopic, reads: []string{"orders"}, code: "RZ-RT-015", final: true,
			detail: "messaging.topicExpression: the event source of the dead letter reads this topic itself",
		},
		{name: "an Upstream without a topic", mod: noTopic, code: codeFault, final: true},
		{name: "no place for a message", before: func(u *Upstream) {
			for range maxUnconfirmed {
				u.rt.broker.enter()
			}
		}, code: "RZ-UP-012"},
		{name: "no room in the buffer budget", x: &Messaging{Headers: map[string]expr.Program{"copy": message(t, "headers", `request.headers["region"]`)}}, before: func(u *Upstream) {
			u.rt.m.bodies.SetTotal(0)
		}, code: body.CodeBudget},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, k := newBrokers(t), &taker{}
			if tc.mod == nil {
				tc.mod = func(*v1alpha1.UpstreamSpec) {}
			}
			s := f.letters(kafka, tc.x, nil, tc.mod)
			if tc.before != nil {
				tc.before(f.upstream(s, events))
			}
			l, h := letterOf(&messaging.Message{Value: []byte("value"), ID: "id"})
			l.Read, l.Take = tc.reads, k.take
			final, err := s.PublishLetter(t.Context(), events, l)
			if final != tc.final || codeOf(err) != tc.code {
				t.Errorf("PublishLetter = %t, %v; want %t and %s", final, err, tc.final, tc.code)
			}
			if le, ok := errors.AsType[*LegError](err); !ok || le.Detail != tc.detail || le.Upstream != events {
				t.Errorf("the error is %+v, want one of %s with the detail %q", le, events, tc.detail)
			}
			if len(k.messages) != 0 || len(f.b.Received()) != 0 {
				t.Errorf("taken are %q and the broker got %d messages, want none", k.messages, len(f.b.Received()))
			}
			if h.now.Load() != 0 || f.bodies.Used() != 0 {
				t.Errorf("in the end %d hold the message, with %d bytes of the budget", h.now.Load(), f.bodies.Used())
			}
		})
	}
}

// TestLetterToNobody checks an Upstream that the snapshot does not have: no later try finds
// it there.
func TestLetterToNobody(t *testing.T) {
	f := newBrokers(t)
	l, h := letterOf(&messaging.Message{})
	if final, err := f.letters(nats, nil, nil).PublishLetter(t.Context(), "rejected", l); !final || !strings.Contains(err.Error(), "rejected") || h.ever.Load() != 0 {
		t.Errorf("PublishLetter = %t, %v; want an error for good that names the Upstream", final, err)
	}
}

// TestLetterBounds checks the time of a letter, which no Route bounds: the timeout of its
// Upstream, however long that is, and else 15 s.
func TestLetterBounds(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout *v1alpha1.Duration
		want    time.Duration
	}{
		{"none", nil, 15 * time.Second},
		{"a short one", dur(2 * time.Second), 2 * time.Second},
		{"a long one", dur(time.Minute), time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBrokers(t)
			s := f.letters(nats, nil, nil, attemptsOf(0), func(s *v1alpha1.UpstreamSpec) { s.Timeout = tc.timeout })
			f.b.Mute(true)
			l, _ := letterOf(&messaging.Message{Value: []byte("v")})
			got := make(chan error, 1)
			go func() {
				_, err := s.PublishLetter(t.Context(), events, l)
				got <- err
			}()
			f.pass(tc.want)
			if err := <-got; codeOf(err) != "RZ-UP-003" {
				t.Errorf("PublishLetter = %v, want RZ-UP-003 after %s", err, tc.want)
			}
		})
	}
}

// TestLetterLimits checks that a dead letter counts as any message of its Upstream: for the
// messages without a confirmation, in the attempts and for the circuit breaker, and that the
// texts which its Upstream makes are in the buffer budget.
func TestLetterLimits(t *testing.T) {
	f := newBrokers(t, func(o *Options) { o.Bodies = body.NewBudget(4*body.Increment, nil) })
	met := newMetrics()
	s := f.letters(nats, &Messaging{Headers: map[string]expr.Program{"copy": message(t, "headers", `request.headers["region"]`)}}, met, attemptsOf(0))
	u := f.upstream(s, events)
	publish := func(region string) (bool, error) {
		l, _ := letterOf(&messaging.Message{Value: []byte("v")})
		l.Vars.Request.Header.Set("Region", region)
		return s.PublishLetter(t.Context(), events, l)
	}
	if final, err := publish(strings.Repeat("x", 4*body.Increment)); final || codeOf(err) != body.CodeBudget || f.bodies.Used() != 0 {
		t.Errorf("without room PublishLetter = %t, %v with %d bytes left; want %s", final, err, f.bodies.Used(), body.CodeBudget)
	}
	for range maxUnconfirmed {
		if !u.rt.broker.enter() {
			t.Fatal("no place for a message")
		}
	}
	if final, err := publish("eu"); final || codeOf(err) != "RZ-UP-012" {
		t.Errorf("without a place PublishLetter = %t, %v; want RZ-UP-012", final, err)
	}
	for range maxUnconfirmed {
		u.rt.broker.exit()
	}
	if n := len(met.attempts.list()); n != 0 {
		t.Errorf("%d attempts count for letters that never went out", n)
	}
	f.b.Answer(func(*messaging.Message) error { return messaging.Refused(messaging.ReasonBusy, nil) })
	tries := 0
	for ; !u.Open(); tries++ {
		if tries > 1000 {
			t.Fatal("the circuit breaker never opens")
		}
		if final, err := publish("eu"); final || codeOf(err) != "RZ-UP-013" {
			t.Fatalf("PublishLetter = %t, %v; want RZ-UP-013", final, err)
		}
	}
	if final, err := publish("eu"); final || codeOf(err) != "RZ-UP-005" {
		t.Errorf("with an open breaker PublishLetter = %t, %v; want RZ-UP-005", final, err)
	}
	if n := len(met.attempts.list()); n != tries {
		t.Errorf("%d attempts count, want %d", n, tries)
	}
}

// TestLetterReleasedLater checks a client that reads the message after its leg is over: the
// message is held until the client lets go of it.
func TestLetterReleasedLater(t *testing.T) {
	f := newBrokers(t)
	s := f.letters(kafka, nil, nil)
	f.b.Mute(true)
	f.b.Keep(true)
	l, h := letterOf(&messaging.Message{Value: []byte("v")})
	got := make(chan error, 1)
	go func() {
		_, err := s.PublishLetter(t.Context(), events, l)
		got <- err
	}()
	f.pass(15 * time.Second)
	if err := <-got; codeOf(err) != "RZ-UP-003" {
		t.Fatalf("PublishLetter = %v, want RZ-UP-003", err)
	}
	if h.now.Load() != 1 {
		t.Errorf("%d hold the message while the client has it, want 1", h.now.Load())
	}
	f.b.Mute(false)
	waitFor(t, "the release", func() bool { return h.now.Load() == 0 })
}

// TestLetterHeaders checks the memory of very many headers, which is reserved for the list
// of a letter as for that of a message that came in.
func TestLetterHeaders(t *testing.T) {
	f := newBrokers(t)
	s := f.letters(kafka, nil, nil)
	f.b.Mute(true)
	m := &messaging.Message{Headers: make([]messaging.Header, 3*body.Increment/32)}
	l, _ := letterOf(m)
	got := make(chan error, 1)
	go func() {
		_, err := s.PublishLetter(t.Context(), events, l)
		got <- err
	}()
	waitFor(t, "the message", func() bool { return len(f.b.Received()) == 1 })
	if n := f.bodies.Used(); n != 3*body.Increment {
		t.Errorf("%d bytes are reserved for the list, want %d", n, 3*body.Increment)
	}
	f.b.Mute(false)
	if err := <-got; err != nil || f.bodies.Used() != 0 {
		t.Errorf("PublishLetter = %v with %d bytes left", err, f.bodies.Used())
	}
}

// TestLetterRetries checks that retryOn of the Upstream decides on a dead letter too, over the
// request of the message, and that every attempt sends the same message. The Node adds
// neither a trace context nor an ID of its own.
func TestLetterRetries(t *testing.T) {
	f := newBrokers(t)
	retry := celtest.Program(t, celtest.At(expr.PlaceRetryOn), `request.path == "/orders.created" && error != null && error.kind == "refused" && attempt < 3`)
	s := f.compile(nil, Config{Upstream: brokerUpstream(nats, attemptsOf(5)), RetryOn: retry})
	f.b.Answer(func(*messaging.Message) error { return messaging.Refused(messaging.ReasonBusy, nil) })
	l, _ := letterOf(&messaging.Message{Value: []byte("v")})
	if final, err := s.PublishLetter(t.Context(), events, l); final || codeOf(err) != "RZ-UP-013" {
		t.Fatalf("PublishLetter = %t, %v", final, err)
	}
	ms := f.b.Received()
	if len(ms) != 3 {
		t.Fatalf("the broker got %d messages, want the 3 that retryOn allows", len(ms))
	}
	for _, m := range ms {
		if got := sayMessage(&m); got != "orders key= value=v id=" {
			t.Errorf("the broker got %q, want nothing that the message has not", got)
		}
	}
}

// TestLetterToItsSource checks that no dead letter goes to a topic that the source of the
// message reads at a broker of the Upstream. It would come back, be poison again and go out
// once more, without an end. The error is one for good and says why, without the topic, which
// a request can have a part in.
func TestLetterToItsSource(t *testing.T) {
	for _, tc := range []struct {
		name  string
		p     v1alpha1.UpstreamProtocol
		reads []string
		topic string
		final bool
	}{
		{"a topic that it reads", kafka, []string{"refunds", "orders"}, "orders", true},
		{"another topic", kafka, []string{"refunds", "orders"}, "orders.rejected", false},
		{"a subject under one that it reads", nats, []string{"refunds", "orders.>"}, "orders.eu.rejected", true},
		{"a subject beside those", nats, []string{"orders.*"}, "orders.eu.rejected", false},
		{"a topic under one that it reads", mqtt, []string{"floors/+/doors", "orders/#"}, "orders/rejected", true},
		{"a topic beside those", mqtt, []string{"orders/+"}, "rejected/orders", false},
		{"a source at another broker", kafka, nil, "orders", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, met := newBrokers(t), newMetrics()
			s := f.letters(tc.p, &Messaging{Topic: message(t, "topicExpression", `"`+tc.topic+`"`)}, met, func(s *v1alpha1.UpstreamSpec) { s.Messaging.Topic = "" })
			l, h := letterOf(&messaging.Message{Value: []byte("v")})
			l.Read = tc.reads
			final, err := s.PublishLetter(t.Context(), events, l)
			arrives, failed := 1, uint64(0)
			if tc.final {
				arrives, failed = 0, 1
				if codeOf(err) != codeMessage || !strings.Contains(err.Error(), "messaging.topicExpression: the event source of the dead letter reads this topic itself") ||
					strings.Contains(err.Error(), tc.topic) {
					t.Errorf("PublishLetter = %v, want %s that says why and not the topic", err, codeMessage)
				}
			} else if err != nil {
				t.Errorf("PublishLetter = %v", err)
			}
			if got := len(f.b.Received()); final != tc.final || got != arrives || met.cel[emit.CELTopicExpression].get() != failed {
				t.Errorf("final = %t with %d messages at the broker and %d failures counted, want %t, %d and %d", final, got, met.cel[emit.CELTopicExpression].get(), tc.final, arrives, failed)
			}
			if h.now.Load() != 0 || f.bodies.Used() != 0 {
				t.Errorf("in the end %d hold the message, with %d bytes of the budget", h.now.Load(), f.bodies.Used())
			}
		})
	}
}
