// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// poisoned returns the lines of a Gateway with the event source orders, which reads from
// an Upstream of protocol p and has its dead letters go to the Upstream events.
func poisoned(p v1alpha1.UpstreamProtocol) string {
	topics, more := "orders.created, orders.changed", ""
	switch p {
	case v1alpha1.UpstreamProtocolNATS:
		topics, more = `"orders.>"`, ", stream: ORDERS"
	case v1alpha1.UpstreamProtocolMQTT:
		topics = `"orders/#"`
	default:
	}
	return "  eventSources:\n    - {name: orders, upstream: in, topics: [" + topics + "], group: shop" + more + ", onPoison: {action: dead-letter, upstream: events}}\n"
}

// read returns the Upstream in of protocol p, which only an event source reads from.
func read(p v1alpha1.UpstreamProtocol) string {
	return resource("Upstream", "in", "  protocol: "+string(p)+"\n  endpoints:\n    - address: \"in.example:9092\"\n")
}

// ofTopic returns the Route created for the messages of the event source orders with topic.
func ofTopic(topic string) string {
	return resource("Route", "created", "  eventSources: [orders]\n  match:\n    topic: \""+topic+"\"\n  upstreams:\n    - name: web\n")
}

// TestServedLetters covers a dead letter from the Bundle to the broker that gets it. The
// expressions of its Upstream read the request that the message is, on the Route which takes
// its topic, and go before what the message has of its own. Headers go along where the other
// protocol has a place for them, as does the content type
// (docs/architecture/07-multi-protocol.md "How a message ends").
func TestServedLetters(t *testing.T) {
	const kafka, nats, mqtt = v1alpha1.UpstreamProtocolKafka, v1alpha1.UpstreamProtocolNATS, v1alpha1.UpstreamProtocolMQTT
	const notes = " ruralz-dead-letter-source:orders ruralz-dead-letter-topic:"
	const end = " ruralz-dead-letter-code:RZ-RT-003 ruralz-dead-letter-status:413"
	for _, tt := range []struct {
		name     string
		from, to v1alpha1.UpstreamProtocol
		settings string
		m        ingress.Message
		want     string
	}{
		{
			"a record to a topic that its event names", kafka, kafka,
			"    topicExpression: '\"rejected.\" + request.pathParams.event'\n    key: route.name\n    headers: {tenant: 'request.headers[\"x-tenant\"]'}\n",
			ingress.Message{
				Topic: "orders.created", Key: []byte("7"), Value: []byte("v"), Position: "orders.created/0/5",
				Headers: []messaging.Header{{Name: "X-Tenant", Value: "acme"}, {Name: "tenant", Value: "other"}},
			},
			"rejected.created created v orders.created/0/5 X-Tenant:acme tenant:acme" + notes + "orders.created ruralz-dead-letter-attempts:2 ruralz-dead-letter-position:orders.created/0/5" + end,
		},
		{
			// The client of Kafka writes the ID into ruralz-message-id again.
			"a record without options", kafka, kafka, "    topic: rejected\n",
			ingress.Message{Topic: "orders.changed", Key: []byte("7"), Value: []byte("v"), Position: "orders.changed/0/5", Headers: []messaging.Header{{Name: "ruralz-message-id", Value: "i-1"}}},
			"rejected 7 v i-1" + notes + "orders.changed ruralz-dead-letter-attempts:2 ruralz-dead-letter-position:orders.changed/0/5" + end,
		},
		{
			"a message of a topic that no Route takes", nats, kafka, "    topic: rejected\n    key: '\"<\" + route.name + string(size(request.pathParams)) + \">\"'\n",
			ingress.Message{Topic: "orders.created.again", Value: []byte("v"), Position: "ORDERS/9", Headers: []messaging.Header{{Name: "Nats-Msg-Id", Value: "i-1"}}},
			"rejected <0> v i-1 Nats-Msg-Id:i-1" + notes + "orders.created.again ruralz-dead-letter-attempts:2 ruralz-dead-letter-position:ORDERS/9" + end,
		},
		{
			"a record without a value", kafka, kafka, "    topic: rejected\n    headers: {gone: 'request.headers[\"ruralz-message-null\"]'}\n",
			ingress.Message{Topic: "orders.created", Key: []byte("7"), Position: "orders.created/0/5", Headers: []messaging.Header{{Name: "ruralz-message-null", Value: "forged"}}},
			"rejected 7 null orders.created/0/5 ruralz-message-null:forged gone:true" + notes + "orders.created ruralz-dead-letter-attempts:2 ruralz-dead-letter-position:orders.created/0/5" + end,
		},
		{
			// The client of MQTT has no such message, so a header can say it there.
			"a record without a value to another protocol", kafka, mqtt, "    topic: rejected\n    headers: {gone: 'request.headers[\"ruralz-message-null\"]'}\n",
			ingress.Message{Topic: "orders.created", Position: "orders.created/0/5"},
			"rejected  null orders.created/0/5 gone:true" + notes + "orders.created ruralz-dead-letter-attempts:2 ruralz-dead-letter-position:orders.created/0/5" + end,
		},
		{
			"a message of mqtt with its content type", mqtt, nats, "    topic: rejected\n    messageId: request.pathParams.event\n",
			ingress.Message{Topic: "orders/created", Value: []byte("v"), ContentType: "text/csv", Headers: []messaging.Header{{Name: "a", Value: "1"}, {Name: "a", Value: "2"}}},
			"rejected  v created content-type:text/csv a:1 a:2" + notes + "orders/created ruralz-dead-letter-attempts:2" + end,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n, b := newPublishing(t, nil)
			n.apply(nil, edge(poisoned(tt.from)), read(tt.from), resource("Upstream", "web", "  protocol: http\n  endpoints:\n    - address: \"web.example:80\"\n"),
				brokerUpstream(string(tt.to), tt.settings, ""),
				ofTopic(map[bool]string{false: "orders.{event}", true: "orders/{event}"}[tt.from == mqtt]))
			defer n.resting()()
			got := n.h.Send(t.Context(), &ingress.Letter{
				Arrival: &ingress.Arrival{
					Message: &tt.m, Listener: "orders", Scheme: string(tt.from), Attempt: 2,
					Fits: func(s *snapshot.Snapshot) bool { return s.EventSources["orders"] != nil },
				},
				Ending: ingress.Ending{Status: http.StatusRequestEntityTooLarge, Code: "RZ-RT-003"}, Hold: func() func() { return func() {} },
			})
			if got != (ingress.LetterEnding{Result: ingress.LetterSent}) {
				t.Fatalf("Send = %+v", got)
			}
			if got := messageText(t, b); got != tt.want || len(b.Received()) != 1 {
				t.Errorf("the broker got %d messages, the last one\n\t%s\nwant one\n\t%s", len(b.Received()), got, tt.want)
			}
			if recs := n.alog.Records(); len(recs) != 0 || n.units.InUse() != 0 {
				t.Errorf("a dead letter has %d access records and %d in-flight units", len(recs), n.units.InUse())
			}
		})
	}
}

// TestServedLettersShareTheUpstream covers an Upstream that a Route publishes to and that
// takes the dead letters of a source: both go through one client, and a letter counts as
// any other message of the Upstream while the broker has not confirmed it.
func TestServedLettersShareTheUpstream(t *testing.T) {
	const nats = v1alpha1.UpstreamProtocolNATS
	n, b := newPublishing(t, nil)
	n.apply(nil, edge(poisoned(nats)), read(nats), resource("Upstream", "web", "  protocol: http\n  endpoints:\n    - address: \"web.example:80\"\n"),
		brokerUpstream("nats", ordersTopic, ""), brokerRoute(""), ofTopic("orders.{event}"))
	defer n.resting()()
	if res := n.ask("/orders/7", "a request"); res.Code != http.StatusAccepted {
		t.Fatalf("the request got %d %s", res.Code, res.Body)
	}
	if got := len(b.Clients()); got != 1 {
		t.Fatalf("%d clients publish, want the one of the Upstream events", got)
	}
	b.Mute(true)
	l := &ingress.Letter{
		Arrival: &ingress.Arrival{
			Message: &ingress.Message{Topic: "orders.created", Value: []byte("a letter"), Position: "ORDERS/1"}, Listener: "orders", Scheme: string(nats), Attempt: 1,
			Fits: func(s *snapshot.Snapshot) bool { return s.EventSources["orders"] != nil },
		},
		Ending: ingress.Ending{Status: http.StatusNotFound}, Hold: func() func() { return func() {} },
	}
	sent := make(chan ingress.LetterEnding, 1)
	go func() { sent <- n.h.Send(t.Context(), l) }()
	waitUntil(t, "the letter at the broker", func() bool { return len(b.Received()) == 2 })
	select {
	case got := <-sent:
		t.Fatalf("Send = %+v before the broker confirmed the letter", got)
	default:
	}
	b.Mute(false)
	if got := <-sent; got != (ingress.LetterEnding{Result: ingress.LetterSent}) {
		t.Errorf("Send = %+v", got)
	}
	if got := string(b.Received()[1].Value); got != "a letter" || len(b.Clients()) != 1 {
		t.Errorf("the broker got %q by %d clients", got, len(b.Clients()))
	}
}

// TestServedLettersDoNotComeBack covers a topicExpression that gives a topic which the
// source of the message reads at the same broker, such as the one that the message came
// from: nothing goes out, and the letter is refused for good, so that the source pauses
// (docs/architecture/07-multi-protocol.md "How a message ends").
func TestServedLettersDoNotComeBack(t *testing.T) {
	const nats = v1alpha1.UpstreamProtocolNATS
	n, b := newPublishing(t, nil)
	n.apply(nil, edge(poisoned(nats)), strings.Replace(read(nats), "in.example:9092", "broker.example:9092", 1),
		resource("Upstream", "web", "  protocol: http\n  endpoints:\n    - address: \"web.example:80\"\n"),
		brokerUpstream("nats", "    topicExpression: 'request.headers[\"ruralz-topic\"]'\n", ""), ofTopic("orders.{event}"))
	defer n.resting()()
	got := n.h.Send(t.Context(), &ingress.Letter{
		Arrival: &ingress.Arrival{
			Message: &ingress.Message{Topic: "orders.created", Value: []byte("v"), Position: "ORDERS/1"}, Listener: "orders", Scheme: string(nats), Attempt: 1,
			Fits: func(s *snapshot.Snapshot) bool { return s.EventSources["orders"] != nil },
		},
		Ending: ingress.Ending{Status: http.StatusNotFound}, Hold: func() func() { return func() {} },
	})
	if code, _ := errcode.CodeOf(got.Err); got.Result != ingress.LetterRefused || got.Upstream != "events" || code != "RZ-RT-015" {
		t.Errorf("Send = %+v, want a letter that is refused for good with RZ-RT-015", got)
	}
	if want := "messaging.topicExpression: the event source of the dead letter reads this topic itself"; got.Detail != want {
		t.Errorf("the detail is %q, want %q", got.Detail, want)
	}
	if ms := b.Received(); len(ms) != 0 {
		t.Errorf("the broker got %+v", ms)
	}
}

// TestServedLettersSayWhy covers a dead letter that its Upstream does not take: the error
// kind, and the cause in words of the Node alone. What the broker said and what the message
// has are in neither (docs/architecture/03-data-plane.md "Admin endpoints").
func TestServedLettersSayWhy(t *testing.T) {
	const kafka = v1alpha1.UpstreamProtocolKafka
	words := errors.New("canary, said the broker")
	for _, tt := range []struct {
		name, settings string
		// answer is that of the broker, which confirms the letter without one.
		answer error
		code   string
		want   ingress.LetterEnding
	}{
		{
			"the broker refuses it for good", ordersTopic, messaging.Refused(messaging.ReasonUnknownTopic, words), "RZ-UP-013",
			ingress.LetterEnding{Result: ingress.LetterRefused, Kind: resilience.KindRefused, Detail: "the broker has no such topic"},
		},
		{
			"the broker refuses it for now", ordersTopic, messaging.Refused(messaging.ReasonQuota, words), "RZ-UP-013",
			ingress.LetterEnding{Result: ingress.LetterHeld, Kind: resilience.KindRefused, Detail: "a quota of the broker is used up"},
		},
		{
			"no answer comes", ordersTopic, &messaging.Error{Kind: resilience.KindReset, Err: words}, "RZ-UP-004",
			ingress.LetterEnding{Result: ingress.LetterHeld, Kind: resilience.KindReset},
		},
		{
			"an expression fails", ordersTopic + "    key: 'request.headers[\"canary\"]'\n", nil, "RZ-RT-015",
			ingress.LetterEnding{Result: ingress.LetterRefused, Detail: "messaging.key: the expression fails for this request"},
		},
		{
			"an expression gives no topic", "    topicExpression: 'request.headers[\"x-topic\"]'\n", nil, "RZ-RT-015",
			ingress.LetterEnding{Result: ingress.LetterRefused, Detail: "messaging.topicExpression: a topic of Kafka holds only ASCII letters, digits, ., _ and -"},
		},
		{"it is over maxValueBytes", ordersTopic + "    maxValueBytes: 4\n", nil, "RZ-RT-003", ingress.LetterEnding{Result: ingress.LetterRefused}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n, b := newPublishing(t, nil)
			n.apply(nil, edge(poisoned(kafka)), read(kafka), resource("Upstream", "web", "  protocol: http\n  endpoints:\n    - address: \"web.example:80\"\n"),
				brokerUpstream(string(kafka), tt.settings, "  retries: {attempts: 0}\n"), ofTopic("orders.{event}"))
			defer n.resting()()
			defer n.clk.Advance(refusalsLogged)
			b.Answer(func(*messaging.Message) error { return tt.answer })
			got := n.h.Send(t.Context(), &ingress.Letter{
				Arrival: &ingress.Arrival{
					Message: &ingress.Message{
						Topic: "orders.created", Value: []byte("canary"), Position: "orders.created/0/5", Headers: []messaging.Header{{Name: "x-topic", Value: "canary topic"}},
					},
					Listener: "orders", Scheme: string(kafka), Attempt: 1, Fits: func(s *snapshot.Snapshot) bool { return s.EventSources["orders"] != nil },
				},
				Ending: ingress.Ending{Status: http.StatusNotFound}, Hold: func() func() { return func() {} },
			})
			code, _ := errcode.CodeOf(got.Err)
			got.Err, tt.want.Upstream = nil, "events"
			if got != tt.want || code != tt.code {
				t.Errorf("Send = %+v with %s, want %+v with %s", got, code, tt.want, tt.code)
			}
		})
	}
}
