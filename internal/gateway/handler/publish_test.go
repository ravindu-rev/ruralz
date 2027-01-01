// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Routes to message brokers as a Node serves them (docs/architecture/07-multi-protocol.md
// "Publishing from HTTP"): the Bundle compiled, the Filters of the release in their chain,
// and the messages that the broker gets.

// newPublishing returns a Node whose clients of message brokers talk to the broker that it
// returns, and that has no other Upstream to ask.
func newPublishing(t *testing.T, replace map[v1alpha1.PolicyType]filter.Factory, mods ...func(*kitOptions)) (*served, *messagingtest.Broker) {
	t.Helper()
	b := messagingtest.NewBroker()
	n := newServed(t, replace, func(s sent) reply {
		t.Errorf("an HTTP request went to %s", s.host)
		return reply{status: http.StatusTeapot}
	}, append(mods, func(o *kitOptions) {
		o.brokers = map[v1alpha1.UpstreamProtocol]messaging.Open{
			v1alpha1.UpstreamProtocolKafka: b.Open, v1alpha1.UpstreamProtocolNATS: b.Open, v1alpha1.UpstreamProtocolMQTT: b.Open,
		}
	})...)
	return n, b
}

// brokerUpstream returns the Upstream events of protocol with the lines settings of its
// messaging, and with the spec lines extra.
func brokerUpstream(protocol, settings, extra string) string {
	return resource("Upstream", "events", "  protocol: "+protocol+"\n  endpoints:\n    - address: \"broker.example:9092\"\n  messaging:\n"+settings+extra)
}

// brokerRoute returns the Route orders on /orders/{id} to the Upstream events, with the
// spec lines extra.
func brokerRoute(extra string) string {
	return resource("Route", "orders", "  match:\n    path:\n      template: \"/orders/{id}\"\n  upstreams:\n    - name: events\n"+extra)
}

// ordersTopic are the messaging settings of a broker Upstream with a topic alone.
const ordersTopic = "    topic: orders\n"

// refusalsLogged is how long a Node keeps a timer for its log after a broker refused a
// message: it writes one line a minute for each reason.
const refusalsLogged = time.Minute

// messageText writes the last message that b got: its topic, key, value, which is null for a
// record without one, and ID, and its headers in order.
func messageText(t *testing.T, b *messagingtest.Broker) string {
	t.Helper()
	ms := b.Received()
	if len(ms) == 0 {
		t.Fatal("the broker got no message")
	}
	m := ms[len(ms)-1]
	out := []string{m.Topic, string(m.Key), string(m.Value), m.ID}
	if m.Null {
		out[2] = "null"
	}
	for _, h := range m.Headers {
		out = append(out, h.Name+":"+h.Value)
	}
	return strings.Join(out, " ")
}

// TestPublishedRequest covers a request to a Route of each protocol: its body goes out as
// one message with the topic, the key, the headers and the ID that the configuration says,
// and the client gets 202 without content, with what a headers Policy adds to it. The
// access record names the Upstream, and no Endpoint, since the client of the broker picks
// one itself.
func TestPublishedRequest(t *testing.T) {
	const ownID = "00000000000000000000000000000001-0000000000000001"
	for _, tt := range []struct {
		protocol, settings, want string
	}{
		{
			"kafka", "    topicExpression: '\"orders.\" + request.headers[\"x-region\"]'\n    key: request.pathParams.id\n" +
				"    headers: {tenant: 'request.headers[\"x-tenant\"]', content-type: 'request.headers[\"content-type\"]'}\n",
			`orders.eu 7 {"n":1} ` + ownID + " content-type:application/json tenant:acme traceparent:" + firstTrace,
		},
		{"nats", "    topic: orders.created\n    messageId: 'request.headers[\"idempotency-key\"]'\n", `orders.created  {"n":1} i-1 traceparent:` + firstTrace},
		{"mqtt", "    topic: orders/created\n    retain: true\n", `orders/created  {"n":1} ` + ownID + " traceparent:" + firstTrace},
	} {
		t.Run(tt.protocol, func(t *testing.T) {
			n, b := newPublishing(t, nil)
			n.apply(nil, edge(""), brokerUpstream(tt.protocol, tt.settings, attached("stored")), brokerRoute(attached("taken")),
				policy("taken", v1alpha1.PolicyTypeHeaders, `{"response":{"set":[{"name":"X-Taken","value":"yes"}]}}`, ""),
				policy("stored", v1alpha1.PolicyTypeHeaders, `{"response":{"set":[{"name":"X-Stored","value":"yes"}]}}`, ""))
			defer n.resting()()
			res := n.ask("/orders/7", `{"n":1}`, "X-Region", "eu", "X-Tenant", "acme", "Idempotency-Key", "i-1")
			if h := res.Header(); res.Code != http.StatusAccepted || res.Body.Len() != 0 || h.Get("X-Taken") != "yes" || h.Get("X-Stored") != "yes" || h.Get("Content-Type") != "" {
				t.Fatalf("answered %d %q with %v, want 202 without content and the fields of both Policies", res.Code, res.Body, h)
			}
			if got := messageText(t, b); got != tt.want || len(b.Received()) != 1 {
				t.Errorf("the broker got %d messages, the last one\n\t%s\nwant one\n\t%s", len(b.Received()), got, tt.want)
			}
			rec := n.last()
			if rec.Status != http.StatusAccepted || rec.Code != "" || rec.Protocol != protoLabel(emit.ProtoHTTP1) || rec.Route != "orders" ||
				rec.Upstream != "events" || rec.Endpoint != "" || rec.Attempts != 1 || rec.RequestBytes != 7 || rec.ResponseBytes != 0 || rec.Messages {
				t.Errorf("record = %+v", rec)
			}
		})
	}
}

// TestPublishedContent covers what the value of a message is for every form of a request:
// the content of any method, whether the client says how long it is or not, and no bytes
// where there is none.
func TestPublishedContent(t *testing.T) {
	n, b := newPublishing(t, nil)
	n.apply(nil, edge(""), brokerUpstream("nats", ordersTopic, ""), brokerRoute(""))
	defer n.resting()()
	for _, tt := range []struct{ method, body string }{
		{http.MethodPost, "text"}, {http.MethodPut, "text"}, {http.MethodDelete, "text"}, {http.MethodPost, ""}, {http.MethodGet, ""}, {http.MethodHead, ""},
	} {
		for _, chunked := range []bool{false, true} {
			r := n.request(tt.method, "/orders/7", tt.body, "Content-Type", "text/plain")
			if chunked {
				r.Body, r.ContentLength = io.NopCloser(strings.NewReader(tt.body)), -1
			}
			was := len(b.Received())
			res := n.do(r)
			ms := b.Received()
			if res.Code != http.StatusAccepted || len(ms) != was+1 || string(ms[was].Value) != tt.body {
				t.Errorf("%s with %q (chunked %t) is answered with %d and gives %d messages, want 202 and one with its content", tt.method, tt.body, chunked, res.Code, len(ms)-was)
			}
		}
	}
}

// TestPublishedPhases covers the Phases that run for a request to a broker
// (docs/architecture/07-multi-protocol.md "Filter Chain applicability per protocol"): all
// of a request, those of a leg for each attempt, onUpstreamResponseHeaders on the
// confirmation and on an attempt that failed, and none for a response body, which no
// broker gives.
func TestPublishedPhases(t *testing.T) {
	seen := &notes{}
	n, b := newPublishing(t, plugins{"client": seen.noting("client"), "leg": seen.noting("leg")}.as())
	n.apply(nil, edge(""), brokerUpstream("nats", ordersTopic, "  retries: {attempts: 1}\n"+attached("leg")), brokerRoute(attached("client")),
		pluginPolicy("client", "onRequestHeaders, onRequestBody, onRoute, onResponse, onChunk, onLog", ""),
		pluginPolicy("leg", "onUpstreamRequest, onUpstreamResponseHeaders, onChunk", ""))
	defer n.resting()()
	defer n.clk.Advance(refusalsLogged)
	b.Answer(func(*messaging.Message) error {
		if len(b.Received()) == 1 {
			return messaging.Refused(messaging.ReasonBusy, nil)
		}
		return nil
	})
	if res := n.ask("/orders/7", `{"n":1}`); res.Code != http.StatusAccepted {
		t.Fatalf("answered %d %s, want 202", res.Code, res.Body)
	}
	seen.want(t, "of a message that the broker takes the second time",
		"client onRequestHeaders POST application/json", `client onRequestBody POST application/json {"n":1}`, "client onRoute",
		"leg onUpstreamRequest POST", "leg onUpstreamResponseHeaders refused", "leg onUpstreamRequest POST", "leg onUpstreamResponseHeaders 202",
		"client onResponse 202", "client onLog 202")
	if rec := n.last(); rec.Status != http.StatusAccepted || rec.Attempts != 2 {
		t.Errorf("record = %+v, want 202 after two attempts", rec)
	}
}

// TestPublishedRewrite covers what Policies change of a request before it is a message: a
// transform.request Policy of the Route rewrites the body, the value is what it left, and
// one of the Upstream rewrites that again for the message alone, with a header from which
// the topic is computed.
func TestPublishedRewrite(t *testing.T) {
	mark := policy("mark", v1alpha1.PolicyTypeTransformRequest, `{"set":[{"target":"body","name":"seen","valueExpression":"true"}]}`, "")
	wrap := policy("wrap", v1alpha1.PolicyTypeTransformRequest,
		`{"set":[{"target":"header","name":"X-Kind","valueExpression":"\"big\""},{"target":"body","name":"kind","valueExpression":"\"big\""}]}`, "")
	for _, tt := range []struct {
		name, route, upstream, want string
	}{
		{"by the Route", attached("mark"), "", `orders.small {"n":1,"seen":true}`},
		{"by the Upstream", "", attached("wrap"), `orders.big {"n":1,"kind":"big"}`},
		{"by both", attached("mark"), attached("wrap"), `orders.big {"n":1,"seen":true,"kind":"big"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n, b := newPublishing(t, nil)
			n.apply(nil, edge(""), brokerUpstream("kafka", "    topicExpression: '\"orders.\" + request.headers[\"x-kind\"]'\n", tt.upstream), brokerRoute(tt.route), mark, wrap)
			defer n.resting()()
			if res := n.ask("/orders/7", `{"n":1}`, "X-Kind", "small"); res.Code != http.StatusAccepted {
				t.Fatalf("answered %d %s, want 202", res.Code, res.Body)
			}
			if m := b.Received()[0]; m.Topic+" "+string(m.Value) != tt.want {
				t.Errorf("the broker got %s %s, want %s", m.Topic, m.Value, tt.want)
			}
		})
	}
}

// TestPublishedAnswers covers each way in which a message can end
// (docs/architecture/07-multi-protocol.md "Publishing from HTTP"): the status, the code and
// the detail of the problem document, which never has the words of the broker, what the
// access record says, and whether a quota keeps its charge, which it does once a broker may
// have the message.
func TestPublishedAnswers(t *testing.T) {
	words := errors.New("the broker's own words")
	refuses := func(r messaging.Reason) func(*testing.T, *served, *messagingtest.Broker) {
		return func(_ *testing.T, _ *served, b *messagingtest.Broker) {
			b.Answer(func(*messaging.Message) error { return messaging.Refused(r, words) })
		}
	}
	// A State Store is asked each second how it is, so a wait of one second is not the leg's
	// alone.
	const once, patient = "  retries: {attempts: 0}\n", "  retries: {attempts: 0}\n  connectTimeout: 3s\n"
	mutes := func(_ *testing.T, _ *served, b *messagingtest.Broker) { b.Mute(true) }
	later := func(d time.Duration) func(*testing.T, *served, *messagingtest.Broker) {
		return func(_ *testing.T, n *served, _ *messagingtest.Broker) { n.passes(d) }
	}
	taken := func(then func(*testing.T, *served, *messagingtest.Broker)) func(*testing.T, *served, *messagingtest.Broker) {
		return func(t *testing.T, n *served, b *messagingtest.Broker) {
			waitUntil(t, "the message", func() bool { return len(b.Received()) == 1 })
			then(t, n, b)
		}
	}
	stops := func(_ *testing.T, _ *served, b *messagingtest.Broker) { b.Stop(nil) }
	for _, tt := range []struct {
		name string
		// settings are lines of messaging beside the topic, and upstream and route lines
		// of the two resources.
		settings, upstream, route string
		// before is what happens ahead of the request, and during while it waits.
		before, during func(*testing.T, *served, *messagingtest.Broker)
		status         int
		code, detail   string
		attempts       int
		charged        bool
	}{
		{name: "the broker confirms", status: 202, attempts: 1, charged: true},
		{name: "nobody confirms with acks none", settings: "    acks: none\n", before: mutes, status: 202, attempts: 1, charged: true},
		{name: "the value is over maxValueBytes", settings: "    maxValueBytes: 6\n", status: 413, code: "RZ-RT-003"},
		{
			name: "no connection within connectTimeout", before: stops,
			upstream: patient, during: later(3 * time.Second), status: 502, code: "RZ-UP-001", attempts: 1,
		},
		{
			name: "no connection, since TLS fails",
			before: func(_ *testing.T, _ *served, b *messagingtest.Broker) {
				b.Stop(&messaging.Error{Kind: resilience.KindTLS, Err: words})
			},
			upstream: patient, during: later(3 * time.Second), status: 502, code: "RZ-UP-002", attempts: 1,
		},
		{
			name: "the broker refuses the sign-in", before: func(_ *testing.T, _ *served, b *messagingtest.Broker) { b.RefuseSignIn(words) },
			upstream: patient, during: later(3 * time.Second), status: 502, code: "RZ-UP-013", detail: "the broker refused the sign-in of the Node", attempts: 1,
		},
		{
			name: "the connection ends before the confirmation", before: mutes,
			during: taken(func(_ *testing.T, _ *served, b *messagingtest.Broker) { b.Stop(words) }),
			status: 502, code: "RZ-UP-004", attempts: 1, charged: true,
		},
		{name: "no confirmation in time", before: mutes, during: taken(later(15 * time.Second)), status: 504, code: "RZ-UP-003", attempts: 1, charged: true},
		{name: "no confirmation within the time of the Route", route: "  timeout: 2s\n", before: mutes, during: taken(later(2 * time.Second)), status: 504, code: "RZ-UP-003", attempts: 1, charged: true},
		{
			name: "no connection within the time of an attempt", upstream: "  retries: {attempts: 0, perTryTimeout: 2s}\n  connectTimeout: 3s\n",
			before: stops, during: later(2 * time.Second), status: 504, code: "RZ-UP-003", attempts: 1,
		},
		{name: "the broker refuses for now", before: refuses(messaging.ReasonReplicas), status: 502, code: "RZ-UP-013", detail: "too few replicas are in sync", attempts: 1, charged: true},
		{name: "the broker refuses for good", upstream: "  retries: {attempts: 3}\n", before: refuses(messaging.ReasonUnknownTopic), status: 502, code: "RZ-UP-013", detail: "the broker has no such topic", attempts: 1, charged: true},
		{
			name: "no attempt gets an answer", upstream: "  retries: {attempts: 1}\n",
			before: func(_ *testing.T, _ *served, b *messagingtest.Broker) {
				b.Answer(func(*messaging.Message) error { return &messaging.Error{Kind: resilience.KindReset, Err: words} })
			},
			status: 502, code: "RZ-UP-007", attempts: 2, charged: true,
		},
		{
			name: "the circuit breaker is open",
			before: func(t *testing.T, n *served, b *messagingtest.Broker) {
				b.Answer(func(*messaging.Message) error { return &messaging.Error{Kind: resilience.KindReset, Err: words} })
				for range 20 {
					wantProblem(t, n.ask("/orders/7", `{"n":1}`, "X-Api-Key", partnerKey), http.StatusBadGateway, "RZ-UP-004")
				}
			},
			status: 503, code: "RZ-UP-005",
		},
		{name: "an expression fails", settings: "    key: request.headers[\"x-key\"]\n", status: 502, code: "RZ-RT-015", detail: "messaging.key: the expression fails for this request"},
		{
			name: "a text that no message takes", settings: "    headers: {note: 'request.query[\"note\"]'}\n", status: 502, code: "RZ-RT-015",
			detail: "messaging.headers.note: it holds CR, LF or U+0000",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			quota := &charger{}
			n, b := newPublishing(t, map[v1alpha1.PolicyType]filter.Factory{v1alpha1.PolicyTypeQuota: chargers{quota}})
			upstream, settings := tt.upstream, ordersTopic+tt.settings
			if upstream == "" {
				upstream = once
			}
			protocol := "nats"
			if strings.Contains(tt.settings, " key:") {
				protocol, upstream = "kafka", ""
			}
			n.apply(nil, append(partner(100), edge(""), brokerUpstream(protocol, settings, upstream), brokerRoute(tt.route+attached("keys", "calls")))...)
			defer n.resting()()
			defer n.clk.Advance(refusalsLogged)
			if tt.before != nil {
				tt.before(t, n, b)
			}
			quota.settle()
			got := make(chan result, 1)
			go func() { got <- n.ask("/orders/7?note=a%0Ab", `{"n":1}`, "X-Api-Key", partnerKey) }()
			if tt.during != nil {
				tt.during(t, n, b)
			}
			res := <-got
			if tt.code == "" {
				if res.Code != tt.status || res.Body.Len() != 0 {
					t.Fatalf("answered %d %s, want %d without content", res.Code, res.Body, tt.status)
				}
			} else if doc := wantProblem(t, res, tt.status, tt.code); doc.Detail != tt.detail {
				t.Errorf("the detail is %q, want %q", doc.Detail, tt.detail)
			}
			if text := res.Body.String(); strings.Contains(text, words.Error()) || strings.Contains(text, `a\nb`) {
				t.Errorf("the client reads %s", text)
			}
			rec := n.last()
			if rec.Status != tt.status || rec.Code != tt.code || rec.Upstream != "events" || rec.Endpoint != "" || rec.Attempts != tt.attempts {
				t.Errorf("record = %+v, want %d %s of events after %d attempts", rec, tt.status, tt.code, tt.attempts)
			}
			finals := quota.settle()
			if len(finals) != 1 || finals[0].Refunds() == tt.charged {
				t.Errorf("the quota hears %+v, want the charge kept: %t", finals, tt.charged)
			}
		})
	}
}

// TestPublishedBodyLimits covers the bounds on what a client sends to a broker:
// limits.maxRequestBodyBytes holds before there is a message, messaging.maxValueBytes for
// the value as the Policies left it, and limits.maxBufferedBytes for the memory.
func TestPublishedBodyLimits(t *testing.T) {
	grow := policy("grow", v1alpha1.PolicyTypeTransformRequest, `{"body":"\"a longer text\"","contentType":"text/plain"}`, "  when: '\"x-grow\" in request.headers'\n")
	n, b := newPublishing(t, nil)
	n.apply(nil, edge("  limits:\n    maxRequestBodyBytes: 16\n"), grow, brokerUpstream("mqtt", ordersTopic+"    maxValueBytes: 12\n", attached("grow")), brokerRoute(""))
	defer n.resting()()
	for _, tt := range []struct {
		name    string
		size    int
		chunked bool
		grows   bool
		spend   bool
		status  int
		code    string
		// leg is set when the leg refused it, and not the gate.
		leg bool
	}{
		{name: "as much as a message may have", size: 12, status: 202},
		{name: "as much as a message may have, of unknown length", size: 12, chunked: true, status: 202},
		{name: "more than a message may have", size: 13, status: 413, code: "RZ-RT-003", leg: true},
		{name: "a value that a Policy made too large", size: 1, grows: true, status: 413, code: "RZ-RT-003", leg: true},
		{name: "more than the Node takes", size: 17, status: 413, code: "RZ-RT-003"},
		{name: "more than the Node takes, of unknown length", size: 17, chunked: true, status: 413, code: "RZ-RT-003"},
		{name: "no memory is left", size: 12, spend: true, status: 503, code: "RZ-RT-004"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			was := len(b.Received())
			r := n.request(http.MethodPost, "/orders/7", strings.Repeat("x", tt.size), "Content-Type", "text/plain")
			if tt.chunked {
				r.Body, r.ContentLength = io.NopCloser(strings.NewReader(strings.Repeat("x", tt.size))), -1
			}
			if tt.grows {
				r.Header.Set("X-Grow", "1")
			}
			if tt.spend {
				defer n.spend()()
			}
			res := n.do(r)
			taken := len(b.Received()) - was
			if tt.code == "" {
				if res.Code != tt.status || taken != 1 {
					t.Errorf("answered %d %s after %d messages, want %d and one message", res.Code, res.Body, taken, tt.status)
				}
				return
			}
			wantProblem(t, res, tt.status, tt.code)
			rec, upstream := n.last(), ""
			if tt.leg {
				upstream = "events"
			}
			if taken != 0 || rec.Status != tt.status || rec.Code != tt.code || rec.Upstream != upstream || rec.Attempts != 0 {
				t.Errorf("%d messages and the record %+v, want none, and no attempt of %q", taken, rec, upstream)
			}
		})
	}
}

// TestPublishedPlaces covers the messages of an Upstream that wait for their confirmation,
// 1,024 at most (docs/architecture/03-data-plane.md "Bounded resources"), where their
// clients have left: each still has its place, and its body in limits.maxBufferedBytes,
// while the client of the broker has the message. The next request gets 503 RZ-UP-012 at
// once, which a quota refunds. Once the broker has confirmed them the places are free, and
// nothing is held.
func TestPublishedPlaces(t *testing.T) {
	const most = 1024
	quota := &charger{}
	n, b := newPublishing(t, map[v1alpha1.PolicyType]filter.Factory{v1alpha1.PolicyTypeQuota: chargers{quota}})
	n.apply(nil, append(partner(10), edge(""), brokerUpstream("kafka", ordersTopic, ""), brokerRoute(attached("keys", "calls")))...)
	defer n.resting()()
	free := n.budget.Used()
	b.Mute(true)
	b.Keep(true)
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	got := make(chan result, most)
	for range most {
		req := n.request(http.MethodPost, "/orders/7", "value", "X-Api-Key", partnerKey).WithContext(ctx)
		go func() { got <- n.do(req) }()
	}
	waitUntil(t, "1,024 messages", func() bool { return len(b.Received()) == most })
	held := n.budget.Used() - free
	leave()
	for range most {
		if res := <-got; !res.aborted {
			t.Fatalf("answered %d %s, want nothing for a client that left", res.Code, res.Body)
		}
	}
	if now := n.budget.Used() - free; held == 0 || now != held {
		t.Errorf("%d bytes are reserved for messages whose clients left, want the %d from before", now, held)
	}
	quota.settle()
	wantProblem(t, n.ask("/orders/7", "value", "X-Api-Key", partnerKey), http.StatusServiceUnavailable, "RZ-UP-012")
	if rec := n.last(); rec.Upstream != "events" || rec.Code != "RZ-UP-012" || rec.Attempts != 0 {
		t.Errorf("record = %+v, want no attempt of events", rec)
	}
	if finals := quota.settle(); len(finals) != 1 || !finals[0].Refunds() {
		t.Errorf("the quota hears %+v, want a refund", finals)
	}
	b.Mute(false)
	waitUntil(t, "the free memory", func() bool { return n.budget.Used() == free })
	if res := n.ask("/orders/7", "value", "X-Api-Key", partnerKey); res.Code != http.StatusAccepted {
		t.Errorf("answered %d %s with every place free, want 202", res.Code, res.Body)
	}
}

// TestPublishedClientLeaves covers a client that leaves before the broker has confirmed its
// message: it gets nothing, its record has neither a status nor a code, and a quota keeps
// the charge only where a broker may have the message.
func TestPublishedClientLeaves(t *testing.T) {
	for _, tt := range []struct {
		name    string
		before  func(*messagingtest.Broker)
		waits   func(*served, *messagingtest.Broker) bool
		charged bool
	}{
		{"while it waits for a connection", func(b *messagingtest.Broker) { b.Stop(nil) }, func(n *served, _ *messagingtest.Broker) bool {
			return n.clk.Pending() > loops+1
		}, false},
		{"while it waits for the confirmation", func(b *messagingtest.Broker) { b.Mute(true) }, func(_ *served, b *messagingtest.Broker) bool {
			return len(b.Received()) == 1
		}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			quota := &charger{}
			n, b := newPublishing(t, map[v1alpha1.PolicyType]filter.Factory{v1alpha1.PolicyTypeQuota: chargers{quota}})
			n.apply(nil, append(partner(10), edge(""), brokerUpstream("nats", ordersTopic, ""), brokerRoute(attached("keys", "calls")))...)
			defer n.resting()()
			tt.before(b)
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			got := make(chan result, 1)
			req := n.request(http.MethodPost, "/orders/7", "value", "X-Api-Key", partnerKey).WithContext(ctx)
			go func() { got <- n.do(req) }()
			waitUntil(t, "the message", func() bool { return tt.waits(n, b) })
			leave()
			if res := <-got; !res.aborted || res.Body.Len() != 0 {
				t.Errorf("answered %d %s, want nothing for a client that left", res.Code, res.Body)
			}
			if rec := n.last(); rec.Status != 0 || rec.Code != "" || rec.Upstream != "events" {
				t.Errorf("record = %+v, want neither a status nor a code", rec)
			}
			if finals := quota.settle(); len(finals) != 1 || finals[0].Refunds() == tt.charged {
				t.Errorf("the quota hears %+v, want the charge kept: %t", finals, tt.charged)
			}
		})
	}
}
