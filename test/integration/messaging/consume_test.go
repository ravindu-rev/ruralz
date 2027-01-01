// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package messaging

import (
	"bytes"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/faultproxy"
)

// Times of an event source (docs/architecture/07-multi-protocol.md "How a message ends").
const (
	// firstPause is the shortest one after a first attempt, and each later one is at
	// least twice as long.
	firstPause = time.Second
	// mostAsked is the longest that a Retry-After can make it.
	mostAsked = time.Minute
	// pauseRound is between the attempts of a poison message that pauses its source.
	pauseRound = time.Minute
	// longHold is longer than JetStream leaves a message with a Node that waits.
	longHold = 70 * time.Second
	// aWhile is long enough for a message that should not come.
	aWhile = 5 * time.Second
)

const (
	// mostOfMessage is how large a message with its topic and headers may be for a Node to
	// read it from MQTT at all, and msgDropped is what its log says of a larger one.
	mostOfMessage = 64 << 20
	msgDropped    = "event source read past a message that is too large: nobody gets it"
	// msgStops and msgRenewed are what it says of a source that takes no messages, and of one
	// that has another connection.
	msgStops   = "event source takes no messages"
	msgRenewed = "event source takes messages with its new settings"
)

// TestConsume runs Nodes that take the messages of each broker to an HTTP service
// (docs/architecture/07-multi-protocol.md "Topic ingress").
func TestConsume(t *testing.T) {
	for _, k := range kinds() {
		t.Run(k.protocol, func(t *testing.T) {
			t.Parallel()
			b := startBroker(t, k)
			for _, tc := range []struct {
				name string
				test func(t *testing.T, b *broker)
			}{
				{"what a message becomes", testArrivals},
				{"every Phase of a Route", testSourcePhases},
				{"a message that is too large", testTooLarge},
				{"a message that fails", testFailures},
				{"a message that never succeeds", testPoison},
				{"a service that is away", testAwayService},
				{"a broker that is away", testAwaySource},
				{"another password", testSourcePassword},
				{"a Hot Reload", testSourceReload},
				{"another way to the broker", testOtherWay},
				{"a Zero-Downtime Upgrade", testSourceHandover},
				{"a Drain", testSourceDrain},
				{"messages that wait while a Node leaves", testWaiting},
				{"two Nodes", testTwoSources},
				{"how many messages wait", testLag},
				{"a view of the source", testView},
				{"a message for another topic", testForwarded},
			} {
				t.Run(tc.name, func(t *testing.T) { tc.test(t, b) })
			}
		})
	}
}

// position returns where the broker has the message before which it took n others, for the
// only partition of topic, and what says so in a request.
func (k kind) position(stream, topic string, n int) string {
	switch k.protocol {
	case "kafka":
		return fmt.Sprintf("%s/0/%d", topic, n)
	case "nats":
		return fmt.Sprintf("%s/%d", stream, n+1)
	}
	return ""
}

// testArrivals: a message is a request with what the document says of it, whatever its
// publisher claims, and the next one comes once it is answered.
func testArrivals(t *testing.T, b *broker) {
	r := newIntake(t, b, source{name: "arrivals"})
	topic := b.of("arrivals", "created")
	before := time.Now().Add(-time.Second)
	r.begins(topic)
	earlier, _ := r.s.probed("")
	path := "/arrivals.created"
	if b.protocol == "mqtt" {
		path = "/arrivals/created"
	}
	cases := []struct {
		name string
		sent message
		want http.Header
	}{
		{
			name: "an event", sent: message{key: "k-1", value: `{"n":1}`, id: "event-1", headers: map[string]string{"content-type": "application/json", "tenant": "acme"}},
			want: http.Header{"Content-Length": {"7"}, "Content-Type": {"application/json"}, "Tenant": {"acme"}, "Ruralz-Message-Id": {"event-1"}, "Ruralz-Message-Key": {"k-1"}},
		},
		{
			name: "one that claims what it is not", sent: message{value: "x", headers: map[string]string{
				"ruralz-topic": "another", "ruralz-message-key": "forged", "ruralz-message-time": "forged",
				"ruralz-message-null": "true", "ruralz-client-id": "forged",
				"x-forwarded-for": "192.0.2.1", "forwarded": "for=192.0.2.1", "host": "example.org", "content-length": "3", "transfer-encoding": "chunked",
				"connection": "tenant", "upgrade": "websocket", "tenant": "acme", "tenant name": "HTTP has no such name",
			}},
			want: http.Header{"Content-Length": {"1"}, "Tenant": {"acme"}},
		},
		{name: "nothing", want: http.Header{"Content-Length": {"0"}}},
	}
	switch b.protocol {
	case "nats":
		delete(cases[1].sent.headers, "tenant name") // Its client does not take it either.
	case "kafka":
		gone := cases[2]
		gone.name, gone.sent = "a record without a value", message{key: "k-2", null: true}
		gone.want = http.Header{"Content-Length": {"0"}, "Ruralz-Message-Key": {"k-2"}, "Ruralz-Message-Null": {"true"}}
		cases = append(cases, gone)
	}
	for _, tc := range cases {
		tc.sent.topic = topic
		b.publish(t, tc.sent)
	}
	after := time.Now().Add(time.Second)
	for i, tc := range cases {
		c := r.next()
		if i+1 < len(cases) {
			select {
			case next := <-r.s.calls:
				t.Errorf("%s: %q came before it was answered", tc.name, next.body)
			case <-time.After(10 * pollEvery):
			}
		}
		if c.Method != http.MethodPost || c.RequestURI != path || c.Host != r.s.address {
			t.Errorf("%s: there came %s %s for %s, want POST %s for %s", tc.name, c.Method, c.RequestURI, c.Host, path, r.s.address)
		}
		if c.body != tc.sent.value {
			t.Errorf("%s: there came %q, want %q", tc.name, c.body, tc.sent.value)
		}
		got, want := maps.Clone(c.Header), tc.want
		want["Ruralz-Topic"] = []string{topic}
		if b.protocol == "nats" && tc.sent.id != "" {
			want["Nats-Msg-Id"] = []string{tc.sent.id}
		}
		if at := b.position("arrivals", topic, earlier+i); tc.sent.id == "" && at != "" {
			want["Ruralz-Message-Id"] = []string{at}
		}
		if b.protocol != "kafka" {
			delete(want, "Ruralz-Message-Key")
		}
		// The time is that of the broker, and the trace context that of the attempt.
		if at, err := time.Parse(time.RFC3339, got.Get("Ruralz-Message-Time")); b.keeps && (err != nil || at.Before(before) || at.After(after)) {
			t.Errorf("%s: the message has the time %q, want one from %v to %v", tc.name, got.Get("Ruralz-Message-Time"), before, after)
		} else if !b.keeps && got.Get("Ruralz-Message-Time") != "" {
			t.Errorf("%s: the message has the time %q, want none", tc.name, got.Get("Ruralz-Message-Time"))
		}
		if !regexp.MustCompile(`^00-[0-9a-f]{32}-[0-9a-f]{16}-0[01]$`).MatchString(got.Get("Traceparent")) {
			t.Errorf("%s: there came the trace context %q", tc.name, got.Get("Traceparent"))
		}
		delete(got, "Ruralz-Message-Time")
		delete(got, "Traceparent")
		if !maps.EqualFunc(got, want, slices.Equal) {
			t.Errorf("%s: there came the header fields %v, want %v", tc.name, got, want)
		}
		c.answers(t, http.StatusNoContent)
	}
	r.counted("done", len(cases))
}

// testTooLarge: a message that no request can have is poison at once, whatever is too much
// about it, and does not keep the next one from coming. Neither does one of MQTT that is so
// large that no Node reads it.
func testTooLarge(t *testing.T, b *broker) {
	const asked, held = 256, 4096 // headers that a request may have, and that a Node reads of a message
	refused := b.topic(t, "refused")
	o := source{name: "sizes", poison: "{action: dead-letter, upstream: refused}", gateway: []string{"limits: {maxRequestBodyBytes: 1Ki}"}}
	r := &intake{rig: meet(t, b), s: startService(t, b.kind)}
	o.more = r.upstream("refused", []string{"timeout: " + unhurried.String()}, []string{"topic: refused"})
	r.opens(o)
	topic := b.of("sizes", "created")
	r.begins(topic)
	many := func(n, bytes int) map[string]string {
		all := map[string]string{}
		for i := range n {
			all[fmt.Sprintf("note-%04d", i)] = strings.Repeat("x", bytes)
		}
		return all
	}
	cases := []struct {
		name string
		sent message
		code string
	}{
		{"a value of one byte too many", message{value: strings.Repeat("x", 1<<10+1)}, "RZ-RT-003"},
		{"a value far too large", message{value: strings.Repeat("x", 300<<10)}, "RZ-RT-003"},
		// A stream of NATS keeps no more than 64 KiB of headers. A request counts 32 bytes more for each.
		{"headers of too many bytes", message{value: "x", headers: many(200, 300)}, "RZ-RT-002"},
		{"one header too many", message{value: "x", headers: many(asked+1, 1)}, "RZ-RT-002"},
		{"more headers than a Node reads", message{value: "x", headers: many(held+100, 1)}, "RZ-RT-002"},
	}
	for i, tc := range cases {
		tc.sent.topic = topic
		b.publish(t, tc.sent)
		next := fmt.Sprintf("the one after %s", tc.name)
		b.publish(t, message{topic: topic, value: next})
		letter := comes(r.rig, "a dead letter of "+tc.name, refused)
		if code := letter.headers["ruralz-dead-letter-code"]; code != tc.code {
			t.Errorf("%s is poison for %q, want %s", tc.name, code, tc.code)
		}
		notes := 0
		for name, value := range letter.headers {
			if tc.sent.headers[name] == value {
				notes++
			}
		}
		if want := min(len(tc.sent.headers), held); letter.value != tc.sent.value || notes != want {
			t.Errorf("the dead letter of %s has %d bytes and %d of its headers, want %d and %d", tc.name, len(letter.value), notes, len(tc.sent.value), want)
		}
		r.wants(next).answers(t, http.StatusOK)
		r.counted("dead_letter", i+1)
	}
	r.counted("done", len(cases))
	if b.keeps {
		return // No broker of another protocol has a message that no Node reads.
	}
	b.publish(t, message{topic: topic, value: strings.Repeat("x", mostOfMessage)})
	b.publish(t, message{topic: topic, value: "the last one"})
	r.wants("the last one").answers(t, http.StatusOK)
	r.counted("dropped", 1)
	if n := r.logged(msgDropped); n != 1 {
		t.Errorf("the log tells %d times of the message that nobody gets, want once", n)
	}
}

// testFailures: an attempt that failed comes again as the same message after a pause that
// grows, or after the one that the service asks for.
func testFailures(t *testing.T, b *broker) {
	r := newIntake(t, b, source{name: "failures", attempts: 5})
	topic := b.of("failures", "created")
	r.begins(topic)
	b.publish(t, message{topic: topic, value: "an event", id: "event-1"})
	b.publish(t, message{topic: topic, value: "the next event"})
	for i, tc := range []struct {
		status int
		header []string
		// least is how long the next attempt waits.
		least time.Duration
	}{
		{status: http.StatusServiceUnavailable, least: firstPause},
		{status: http.StatusInternalServerError, least: 2 * firstPause},
		{status: http.StatusTooManyRequests, header: []string{"Retry-After", "20"}, least: 20 * time.Second},
		{status: http.StatusBadGateway, header: []string{"Retry-After", "3600"}, least: mostAsked},
	} {
		c := r.wants("an event")
		if id := c.Header.Get("Ruralz-Message-Id"); id != "event-1" {
			t.Errorf("attempt %d has the ID %q, want event-1", i+1, id)
		}
		answered := r.top.Now()
		c.answers(t, tc.status, tc.header...)
		r.quiet(tc.least - r.top.Now().Sub(answered) - stride)
	}
	r.wants("an event").answers(t, http.StatusOK)
	r.wants("the next event").answers(t, http.StatusOK)
	r.counted("done", 2)
	r.holds("ruralz_ingress_holds_total", 0)
	attempts := map[string]int{}
	for _, one := range r.records("access") {
		attempts[fmt.Sprint(one["message_attempt"], " ", one["status"])]++
	}
	for _, want := range []string{"1 503", "2 500", "3 429", "4 502", "5 200"} {
		if attempts[want] != 1 {
			t.Errorf("the access log has %v, want one record of attempt %s", attempts, want)
		}
	}
}

// testPoison: a message that cannot succeed stops its source until it does, is published
// elsewhere or is left out, as the Revision of the day says.
func testPoison(t *testing.T, b *broker) {
	o := source{name: "poison", attempts: 2}
	r := newIntake(t, b, o)
	rejected := b.topic(t, "rejected")
	topic := b.of("poison", "created")
	r.begins(topic)
	earlier, _ := r.s.probed("")
	first := message{topic: topic, key: "k-1", value: "the first", headers: map[string]string{"tenant": "acme", "ruralz-dead-letter-code": "of an earlier life"}}
	b.publish(t, first)
	r.wants("the first").answers(t, http.StatusServiceUnavailable)
	r.wants("the first").answers(t, http.StatusServiceUnavailable)
	r.holds("ruralz_ingress_paused_partitions", 1)
	if b.keeps {
		b.publish(t, message{topic: topic, value: "the second"})
	}
	for range 2 {
		r.quiet(pauseRound - 10*stride)
		r.wants("the first").answers(t, http.StatusNotFound)
	}

	o.more = r.upstream("rejected", []string{"timeout: " + unhurried.String()}, []string{"topic: rejected"})
	o.poison = "{action: dead-letter, upstream: rejected}"
	r.reload(r.bundle(o))
	r.wants("the first").answers(t, http.StatusUnprocessableEntity)
	letter := comes(r.rig, "a dead letter", rejected)
	got := map[string]string{}
	for name, value := range letter.headers {
		if name, ok := strings.CutPrefix(name, "ruralz-dead-letter-"); ok {
			got[name] = value
		}
	}
	want := map[string]string{"source": "orders", "topic": topic, "status": "422", "attempts": got["attempts"]}
	if at := b.position("poison", topic, earlier); at != "" {
		want["position"] = at
	}
	if n, err := strconv.Atoi(got["attempts"]); err != nil || n < 2 || !maps.Equal(got, want) {
		t.Errorf("the dead letter says %v, want %v with all attempts", got, want)
	}
	if b.protocol != "kafka" {
		first.key = ""
	}
	if letter.key != first.key || letter.value != first.value || letter.headers["tenant"] != "acme" || letter.id != b.position("poison", topic, earlier) {
		t.Errorf("there came %+v, want the message as it was", letter)
	}
	r.holds("ruralz_ingress_paused_partitions", 0)
	r.counted("dead_letter", 1)
	if b.keeps {
		r.wants("the second").answers(t, http.StatusOK)
	} else {
		r.begins(topic)
	}
	letters := 1
	if b.protocol == "kafka" {
		// A record without a value deletes what its key stood for, and one with an empty value
		// does not.
		b.publish(t, message{topic: topic, key: "k-2", null: true})
		r.wants("").answers(t, http.StatusUnprocessableEntity)
		if gone := comes(r.rig, "a dead letter without a value", rejected); !gone.null || gone.key != "k-2" {
			t.Errorf("there came %+v, want a record of k-2 without a value", gone)
		}
		letters++
	}

	o.poison, o.more = "{action: skip}", ""
	r.reload(r.bundle(o))
	b.publish(t, message{topic: topic, value: "the third"})
	b.publish(t, message{topic: topic, value: "the fourth"})
	r.wants("the third").answers(t, http.StatusBadRequest)
	r.wants("the fourth").answers(t, http.StatusOK)
	r.counted("skip", 1)
	r.counted("dead_letter", letters)
}

// testAwayService: while the service is away a message waits without an attempt, so an
// outage never makes it poison, and without a trace in the access log.
func testAwayService(t *testing.T, b *broker) {
	r := newIntake(t, b, source{name: "waiting", attempts: 2})
	topic := b.of("waiting", "created")
	r.begins(topic)
	r.s.stop(t)
	b.publish(t, message{topic: topic, value: "an event"})
	r.holds("ruralz_ingress_held_messages", 1)
	before := r.logged("access")
	r.quiet(longHold)
	if n := r.logged("access") - before; n > 0 {
		t.Errorf("the access log has %d records of a message that waits", n)
	}
	if b.protocol == "nats" && r.metric("ruralz_ingress_hold_expiries_total", "listener", "orders", "protocol", b.protocol) == 0 {
		t.Errorf("the Node has not given the message back to its stream in %v", longHold)
	}
	r.holds("ruralz_ingress_paused_partitions", 0)
	r.s.start(t)
	r.wants("an event").answers(t, http.StatusServiceUnavailable)
	r.wants("an event").answers(t, http.StatusOK)
	r.holds("ruralz_ingress_held_messages", 0)
	r.counted("done", 1)
}

// testAwaySource: a Node becomes ready without the broker of its source and stays ready
// when that goes, and takes what the broker has for it once it is back.
func testAwaySource(t *testing.T, b *broker) {
	b.mode(t, faultproxy.Reset{})
	r := newIntake(t, b, source{name: "absent"})
	topic := b.of("absent", "created")
	for i, when := range []string{"before it was there", "after it was there"} {
		r.down(true)
		r.ready(when)
		if b.keeps {
			b.publish(t, message{topic: topic, value: when})
		}
		b.mode(t, faultproxy.Pass{})
		r.down(false)
		if !b.keeps {
			b.publish(t, message{topic: topic, value: when})
		}
		r.wants(when).answers(t, http.StatusOK)
		r.counted("done", i+1)
		b.mode(t, faultproxy.Reset{})
	}
}

// testSourcePassword: a password that the broker does not know yet stops no message while
// the Node is connected with the old one, and is the only one that it signs in with.
func testSourcePassword(t *testing.T, b *broker) {
	r := newIntake(t, b, source{name: "signed"})
	topic := b.of("signed", "created")
	r.begins(topic)
	password := r.renew()
	r.quiet(aWhile)
	b.publish(t, message{topic: topic, value: "on the old connection"})
	r.wants("on the old connection").answers(t, http.StatusOK)
	r.down(false)

	b.password(t, password)
	r.begins(topic)
	b.mode(t, faultproxy.Reset{})
	r.down(true)
	b.mode(t, faultproxy.Pass{})
	r.down(false)
	r.begins(topic)
}

// testSourceReload: the next attempt of a message runs by the Revision of the day, and a
// source that reads something else ends its message before the new one begins, or gives it
// back where that waits.
func testSourceReload(t *testing.T, b *broker) {
	o := source{name: "moved"}
	r := newIntake(t, b, o)
	created, canceled := b.of("moved", "created"), b.of("moved", "canceled")
	r.begins(created)
	b.publish(t, message{topic: created, value: "an event"})
	c := r.wants("an event")

	o.route = []string{"policies: [{name: marked}]"}
	o.more = headersPolicy("marked", "x-revision", "next")
	r.reload(r.bundle(o))
	c.answers(t, http.StatusServiceUnavailable)
	if c = r.wants("an event"); c.Header.Get("X-Revision") != "next" {
		t.Errorf("the attempt after the Hot Reload has %v, want what the Revision says", c.Header)
	}

	o.topics = []string{"created", "canceled"}
	if b.protocol == "nats" {
		// A durable consumer keeps its subjects.
		o.group = "moved-on"
	}
	r.reload(r.bundle(o))
	if b.keeps {
		b.publish(t, message{topic: canceled, value: "of the other topic"})
	}
	r.quiet(aWhile)
	c.answers(t, http.StatusOK)
	if b.protocol == "nats" {
		// The new one begins at the start of the stream.
		r.wants("an event").answers(t, http.StatusOK)
	}
	if !b.keeps {
		r.begins(canceled)
		b.publish(t, message{topic: canceled, value: "of the other topic"})
	}
	r.wants("of the other topic").answers(t, http.StatusOK)
	b.publish(t, message{topic: created, value: "the last event"})
	r.wants("the last event").answers(t, http.StatusOK)
	if !b.keeps {
		return // What goes back to such a broker may be lost.
	}

	// The group has its position by now, so where it starts no longer matters.
	r.s.stop(t)
	b.publish(t, message{topic: created, value: "one that waits"})
	r.holds("ruralz_ingress_held_messages", 1)
	before := b.front.Stats().Accepted
	o.start = "latest"
	r.reload(r.bundle(o))
	r.pass("another connection", func() bool { return b.front.Stats().Accepted > before })
	r.s.start(t)
	r.wants("one that waits").answers(t, http.StatusOK)
	r.quiet(aWhile)
	if b.protocol != "nats" {
		return
	}

	// With the group that it has, a source of JetStream cannot read other subjects.
	o.topics = []string{"created"}
	r.reload(r.bundle(o))
	r.down(true)
	if last := r.records(msgStops); len(last) == 0 || !strings.Contains(fmt.Sprint(last[len(last)-1]), "has the subjects") {
		t.Errorf("the log says %v, want what subjects the consumer has", last)
	}
	o.group = "moved-again"
	r.reload(r.bundle(o))
	r.down(false)
	r.begins(created)
}

// testOtherWay: while its messages go on, a source moves to another address of its broker.
// None is lost, and Kafka's come once each, by the order of their partition.
func testOtherWay(t *testing.T, b *broker) {
	const partitions = 4
	o := source{name: "rerouted", partitions: partitions}
	r := newIntake(t, b, o)
	topic := b.of("rerouted", "created")
	r.begins(topic)
	r.s.willing.Store(true)
	var sent []string
	flows := func(what string, over func() bool) {
		t.Helper()
		enough := len(sent) + 5*partitions
		r.pass(what, func() bool {
			at := len(sent) % partitions
			sent = append(sent, fmt.Sprintf("partition %d, event %04d", at, len(sent)))
			b.publish(t, message{topic: topic, value: sent[len(sent)-1], partition: at})
			return len(sent) >= enough && over()
		})
	}
	flows("the messages before", func() bool { return len(r.s.taken()) > 0 })
	way := b.aside(t)
	r.reload(bytes.ReplaceAll(r.bundle(o), []byte(b.front.Addr()), []byte(way.Addr())))
	flows("the messages on the other way", func() bool { return way.Stats().Accepted > 0 && r.logged(msgRenewed) > 0 })
	r.pass(fmt.Sprintf("all %d messages", len(sent)), func() bool { return len(r.s.taken()) == len(sent) })
	r.quiet(aWhile)
	r.down(false)
	if b.protocol != "kafka" {
		return
	}
	came := r.s.inOrder()
	if len(came) != len(sent) {
		t.Errorf("there came %d messages, want each of %d once", len(came), len(sent))
	}
	for at := range partitions {
		of := slices.DeleteFunc(slices.Clone(came), func(value string) bool { return !strings.HasPrefix(value, fmt.Sprintf("partition %d,", at)) })
		if !slices.IsSorted(of) {
			t.Errorf("the messages of partition %d came as %q", at, of)
		}
	}
}

// testSourceHandover: the messages go on while one process takes over from another, and
// none is lost.
func testSourceHandover(t *testing.T, b *broker) {
	r := newIntake(t, b, source{name: "taken"})
	topic := b.of("taken", "created")
	r.begins(topic)
	r.s.willing.Store(true)
	var sent []string
	flows := func(what string, over func() bool) {
		t.Helper()
		r.pass(what, func() bool {
			sent = append(sent, fmt.Sprintf("event %04d", len(sent)))
			b.publish(t, message{topic: topic, value: sent[len(sent)-1]})
			return over()
		})
	}
	old, holds := r.takeover()
	var err error
	flows("the successor to take over", func() bool {
		select {
		case err = <-holds:
			return true
		default:
			return false
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	flows("the end of the other one", func() bool {
		select {
		case <-old.Done():
			return true
		default:
			return false
		}
	})
	r.ended(old)
	missing := func() []string {
		taken := r.s.taken()
		return slices.DeleteFunc(slices.Clone(sent), func(value string) bool { return taken[value] > 0 })
	}
	r.pass(fmt.Sprintf("the last of %d messages", len(sent)), func() bool {
		last := missing()
		return len(last) == 0 || last[len(last)-1] != sent[len(sent)-1]
	})
	r.quiet(aWhile)
	if lost := missing(); len(lost) > 0 {
		t.Errorf("%d of %d messages never came: %q", len(lost), len(sent), lost)
	}
}

// testSourceDrain: a Node that ends takes no further message, sees the one at work
// through, and neither tries one again that failed nor waits for one at which its source is
// paused. The next process gets what it has not confirmed, and only that.
func testSourceDrain(t *testing.T, b *broker) {
	r := newIntake(t, b, source{name: "ending"})
	topic := b.of("ending", "created")
	r.begins(topic)
	for _, tc := range []struct {
		name   string
		status int
		// before says that the answer comes before the end of the Node, and again that the
		// next process gets the message.
		before, again bool
	}{
		{name: "a message that succeeds", status: http.StatusOK},
		{name: "a message that fails", status: http.StatusServiceUnavailable, again: true},
		{name: "a message that is poison", status: http.StatusBadRequest, again: true},
		{name: "a message at which the source is paused", status: http.StatusBadRequest, before: true, again: true},
	} {
		b.publish(t, message{topic: topic, value: tc.name})
		c := r.wants(tc.name)
		if tc.before {
			c.answers(t, tc.status)
			r.holds("ruralz_ingress_paused_partitions", 1)
		}
		r.drains()
		next := "the one after " + tc.name
		b.publish(t, message{topic: topic, value: next})
		r.quiet(2 * time.Second)
		if !tc.before {
			c.answers(t, tc.status)
		}
		r.ended(r.nodes[0].Process())
		if err := r.nodes[0].Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		if !b.keeps {
			// What came while no Node was there is lost.
			r.begins(topic)
			continue
		}
		if tc.again {
			r.wants(tc.name).answers(t, http.StatusOK)
		}
		r.wants(next).answers(t, http.StatusOK)
	}
}

// testWaiting: the messages that wait at the broker while the Node leaves it all come. A
// broker of MQTT has them for the connection of the Node alone, and there they come before
// that ends.
func testWaiting(t *testing.T, b *broker) {
	const waiting = 10
	r := newIntake(t, b, source{name: "queued"})
	topic := b.of("queued", "created")
	for _, tc := range []struct {
		name string
		// leaves has the Node leave the connection that it has, and returns what waits for
		// the end of that.
		leaves func() (left func())
	}{
		{name: "a Drain", leaves: func() func() {
			old := r.nodes[0].Process()
			r.drains()
			return func() {
				r.ended(old)
				if err := r.nodes[0].Start(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
		}},
		{name: "another secret", leaves: func() func() {
			before := b.front.Stats().Accepted
			r.rewrite(caRef, r.top.WithCanary(b.ca.CertPEM))
			r.pass("another connection", func() bool { return b.front.Stats().Accepted > before })
			return func() {}
		}},
		{name: "a Zero-Downtime Upgrade", leaves: func() func() {
			old, over := r.takeover()
			if err := comes(r.rig, "the successor to take over", over); err != nil {
				t.Fatal(err)
			}
			return func() { r.ended(old) }
		}},
	} {
		r.begins(topic)
		b.publish(t, message{topic: topic, value: "at work before " + tc.name})
		c := r.wants("at work before " + tc.name)
		want := len(r.s.taken()) + waiting
		for n := range waiting {
			b.publish(t, message{topic: topic, value: fmt.Sprintf("message %d before %s", n, tc.name)})
		}
		came := func() bool { return len(r.s.taken()) == want }
		r.s.willing.Store(true)
		left := tc.leaves()
		c.answers(t, http.StatusOK)
		if !b.keeps {
			until(t, "the messages that waited before "+tc.name, came)
		}
		left()
		r.pass("the messages that waited before "+tc.name, came)
		r.s.willing.Store(false)
	}
}

// testTwoSources: the Nodes of a group share its messages.
func testTwoSources(t *testing.T, b *broker) {
	const partitions = 4
	r := newIntake(t, b, source{name: "both", nodes: 2, partitions: partitions})
	topic := b.of("both", "created")
	r.begins(topic)
	r.s.willing.Store(true)
	sent := 0
	done := func(node int) float64 {
		return r.metricOf(node, "ruralz_ingress_messages_total", "listener", "orders", "protocol", b.protocol, "result", "done")
	}
	r.pass("messages at both Nodes", func() bool {
		for range 2 * partitions {
			b.publish(t, message{topic: topic, value: fmt.Sprintf("event %04d", sent), partition: sent % partitions})
			sent++
		}
		return done(0) > 0 && done(1) > 0
	})
	r.pass(fmt.Sprintf("%d messages", sent), func() bool { return len(r.s.taken()) == sent })
	r.down(false)
}

// testForwarded: a message goes on to another topic as the same message, and what it
// carries with it.
func testForwarded(t *testing.T, b *broker) {
	o := source{name: "forwarded", topics: []string{"created", "canceled"}}
	r := &intake{rig: meet(t, b), s: startService(t, b.kind)}
	o.more = r.upstream("outbox", []string{"timeout: " + unhurried.String()}, []string{
		"topic: outbox", `messageId: 'request.headers["ruralz-message-id"]'`, "headers:", `  tenant: 'request.headers["tenant"]'`,
	}) + fmt.Sprintf(`---
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: outbox
spec:
  match: {topic: %q}
  eventSources: [orders]
  upstreams:
    - name: outbox
  timeout: %s
`, b.of("forwarded", "canceled"), routeTimeout)
	r.opens(o)
	got := b.topic(t, "outbox")
	r.begins(b.of("forwarded", "created"))
	b.publish(t, message{topic: b.of("forwarded", "canceled"), value: "an event", id: "event-1", headers: map[string]string{"tenant": "acme", "traceparent": sentFrom}})
	m := comes(r.rig, "the message", got)
	if from := m.headers["traceparent"]; !strings.HasPrefix(from, "00-"+sentTrace+"-") || from == sentFrom {
		t.Errorf("there came the trace context %q, want another span of %s", from, sentTrace)
	}
	if m.value != "an event" || m.id != "event-1" || m.headers["tenant"] != "acme" {
		t.Errorf("there came %+v, want the message", m)
	}
	r.counted("done", 1)
}

// headersPolicy returns a headers Policy that sets a field of the request.
func headersPolicy(name, field, value string) string {
	return fmt.Sprintf(`---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: %s}
spec:
  type: headers
  config:
    request:
      set: [{name: %s, value: %s}]
`, name, field, value)
}
