// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package messaging

import (
	"fmt"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/testkit/faultproxy"
)

// TestPublish runs Nodes that publish to each broker
// (docs/architecture/07-multi-protocol.md "Kafka, NATS JetStream and MQTT").
func TestPublish(t *testing.T) {
	for _, k := range kinds() {
		t.Run(k.protocol, func(t *testing.T) {
			t.Parallel()
			b := startBroker(t, k)
			for _, tc := range []struct {
				name string
				test func(t *testing.T, b *broker)
			}{
				{"what a request becomes", testMessages},
				{"a topic that the broker does not take", testRefused},
				{"a confirmation that is lost", testLostConfirmation},
				{"a broker that says nothing", testSilentBroker},
				{"a broker that is away", testAwayBroker},
				{"another password", testPassword},
				{"a Hot Reload", testHotReload},
				{"a Zero-Downtime Upgrade", testHandover},
				{"a Drain", testDrain},
				{"two Nodes", testTwoNodes},
			} {
				t.Run(tc.name, func(t *testing.T) { tc.test(t, b) })
			}
		})
	}
}

// testMessages: the message has what the configuration takes from the request, its
// trace context and its ID, and nothing else of it, and the client gets 202 without a
// body once the broker has confirmed it.
func testMessages(t *testing.T, b *broker) {
	r := newRig(t, b, options{})
	got := b.topic(t, "events")
	// A broker of Kafka that has just begun may have no producer ID for the Node yet.
	r.published("events", got)
	const trace, span = "4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7"
	carried := regexp.MustCompile(`^00-([0-9a-f]{32})-([0-9a-f]{16})-(?:01|00)$`)
	for _, tc := range []struct {
		name, body string
		header     []string
		want       message
	}{
		{
			name: "an event", body: `{"n":1}`,
			header: []string{"X-Key", "k-1", "X-Tenant", "acme", "Idempotency-Key", "event-1", "Traceparent", "00-" + trace + "-" + span + "-01", "Content-Type", "text/plain", "Cookie", "a=b"},
			want:   message{key: "k-1", value: `{"n":1}`, id: "event-1", headers: map[string]string{"tenant": "acme"}},
		},
		{name: "nothing", want: message{headers: map[string]string{"tenant": ""}}},
		{name: "as much as a message takes", body: strings.Repeat("x", 1024), want: message{value: strings.Repeat("x", 1024), headers: map[string]string{"tenant": ""}}},
	} {
		a := r.still(r.post(0, "events", tc.body, tc.header...))
		r.expect(tc.name, a, http.StatusAccepted, "")
		if a.body != "" {
			t.Errorf("%s: the Node answered %q, want no body", tc.name, a.body)
		}
		m, want := receive(t, got), tc.want
		of := carried.FindStringSubmatch(m.headers["traceparent"])
		if of == nil {
			t.Fatalf("%s: there came the trace context %q", tc.name, m.headers["traceparent"])
		}
		want.topic, want.headers["content-type"], want.headers["traceparent"] = "events", "application/json", of[0]
		if want.id == "" {
			// No span of a trace that is not sampled is a child of that of the request.
			want.id = of[1] + "-" + of[2]
		} else if of[1] != trace || of[2] == span {
			t.Errorf("%s: there came the trace context %q, want another span of %s", tc.name, of[0], trace)
		}
		if b.protocol != "kafka" {
			want.key = ""
		}
		if !reflect.DeepEqual(m, want) {
			t.Errorf("%s: there came %+v, want %+v", tc.name, m, want)
		}
	}
	r.expect("one byte more than a message takes", r.still(r.post(0, "events", strings.Repeat("x", 1025))), http.StatusRequestEntityTooLarge, "RZ-RT-003")
}

// testRefused: what the broker refuses for good is an answer of its own, and the next
// message goes out.
func testRefused(t *testing.T, b *broker) {
	r := newRig(t, b, options{})
	got := b.topic(t, "taken")
	r.expect("an event that the broker does not take", r.walk(r.post(0, b.refused, "an event")), http.StatusBadGateway, "RZ-UP-013")
	if others := r.published("taken", got); len(others) > 0 {
		t.Errorf("there came %+v as well", others)
	}
}

// testLostConfirmation: a message that the broker has, and whose connection ends before
// the Node knows it, goes out again as the same message. The idempotent producer of
// Kafka and the duplicate window of a stream keep the second one out
// (docs/architecture/07-multi-protocol.md "Attempts and duplicates").
func testLostConfirmation(t *testing.T, b *broker) {
	r := newRig(t, b, options{})
	got := b.topic(t, "lost")
	r.published("lost", got)
	b.deaf.Store(true)
	waits := r.post(0, "lost", "an event")
	first := receive(t, got)
	if first.value != "an event" {
		t.Fatalf("there came %+v, want the event", first)
	}
	b.mode(t, faultproxy.Reset{})
	b.deaf.Store(false)
	b.mode(t, faultproxy.Pass{})
	r.expect("the event", r.walk(waits), http.StatusAccepted, "")
	var want []message
	if b.again {
		want = append(want, first)
	}
	// Each attempt has a span of its own.
	others := r.published("lost", got)
	for i := range others {
		others[i].headers["traceparent"] = first.headers["traceparent"]
	}
	if !slices.EqualFunc(others, want, func(a, b message) bool { return reflect.DeepEqual(a, b) }) {
		t.Errorf("there came %+v after %+v, want %+v", others, first, want)
	}
}

// testSilentBroker: a broker that says nothing holds 1,024 messages of the Node at
// most, until their time is up, and nothing else of it.
func testSilentBroker(t *testing.T, b *broker) {
	const most = 1024
	r := newRig(t, b, options{timeout: 10 * time.Second})
	got := b.topic(t, "silent")
	r.published("silent", got)
	b.mode(t, faultproxy.Blackhole{})
	waits := make([]<-chan answer, most)
	for i := range waits {
		waits[i] = r.post(0, "silent", "an event")
	}
	until(t, "every event to wait for its confirmation", func() bool { return r.broker().Unconfirmed == most })
	r.expect("one event more", r.still(r.post(0, "silent", "an event")), http.StatusServiceUnavailable, "RZ-UP-012")
	r.expect("a request to another Upstream", r.still(r.send(0, http.MethodGet, "/", "")), http.StatusOK, "")
	if held, least := r.metric("ruralz_node_buffered_bytes"), float64(most*len("an event")); held < least {
		t.Errorf("the Node holds %v bytes, want the %v of its events at least", held, least)
	}
	for _, w := range waits {
		r.expect("an event without a confirmation", r.walk(w), http.StatusGatewayTimeout, "RZ-UP-003")
	}
	b.mode(t, faultproxy.Pass{})
	r.published("silent", got)
	r.pass("no event to wait for its confirmation", func() bool { return r.broker().Unconfirmed == 0 })
	r.pass("no byte of an event to be held", func() bool { return r.metric("ruralz_node_buffered_bytes") == 0 })
}

// testAwayBroker: a Node becomes ready without its broker and stays ready when it goes.
// It says so, answers what it cannot publish, and publishes none of that later.
func testAwayBroker(t *testing.T, b *broker) {
	b.mode(t, faultproxy.Reset{})
	r := newRig(t, b, options{once: true})
	got := b.topic(t, "away")
	for _, when := range []string{"before it was there", "after it was there"} {
		r.pass("broker_unreachable "+when, func() bool {
			return r.metric("ruralz_node_degraded_info", "reason", "broker_unreachable") == 1
		})
		if a := r.walk(r.post(0, "away", "an event")); a.status != http.StatusBadGateway || a.code != "RZ-UP-001" && a.code != "RZ-UP-002" {
			t.Errorf("the Node answered %+v %s, want that it has no connection", a, when)
		}
		if doc, status, err := r.nodes[0].Readyz(t.Context()); err != nil || status != http.StatusOK {
			t.Errorf("/readyz = %d %+v (%v) %s", status, doc, err, when)
		}
		b.mode(t, faultproxy.Pass{})
		if others := r.published("away", got); len(others) > 0 {
			t.Errorf("there came %+v, which the Node could not publish %s", others, when)
		}
		r.pass("no broker_unreachable", func() bool {
			return r.metric("ruralz_node_degraded_info", "reason", "broker_unreachable") == 0
		})
		b.mode(t, faultproxy.Reset{})
	}
}

// testPassword: a password that the broker does not know yet costs no message while the
// Node is connected with the old one. Once it is not, the broker refuses the sign-in
// until it knows the new one.
func testPassword(t *testing.T, b *broker) {
	r := newRig(t, b, options{})
	got := b.topic(t, "passwords")
	r.published("passwords", got)
	password := r.top.Canary()
	path, ok := r.nodes[0].SecretPath(passwordRef)
	if !ok {
		t.Fatal("the Node has no file with its password")
	}
	if err := os.WriteFile(path+".new", []byte(password+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
	r.pass("the sign-in with the new password", func() bool {
		return r.logged("message broker not connected with new secrets: the connection with the old ones stays") > 0
	})
	r.expect("an event on the old connection", r.still(r.post(0, "passwords", "an event")), http.StatusAccepted, "")

	b.mode(t, faultproxy.Reset{})
	r.pass("the loss of the connection", func() bool { return !r.broker().Connected })
	b.mode(t, faultproxy.Pass{})
	r.pass("a refused sign-in", func() bool {
		kind := r.broker().ErrorKind
		return kind != nil && *kind == "refused"
	})
	r.expect("an event without a connection", r.walk(r.post(0, "passwords", "an event")), http.StatusBadGateway, "RZ-UP-013")

	b.password(t, password)
	r.published("passwords", got)
	if s := r.broker(); !s.Connected || s.ErrorKind != nil || s.Reason != nil {
		t.Errorf("/debug/upstreams has %+v, want a connection", s)
	}
}

// testHotReload: where a Revision changes what the client of the broker has to keep, a
// new one takes the next messages, and the old one ends once its own are confirmed.
func testHotReload(t *testing.T, b *broker) {
	r := newRig(t, b, options{})
	got := b.topic(t, "reloaded")
	r.published("reloaded", got)
	large := strings.Repeat("x", 1025)
	r.expect("an event that is too large", r.still(r.post(0, "reloaded", large)), http.StatusRequestEntityTooLarge, "RZ-RT-003")
	b.mode(t, faultproxy.Blackhole{})
	before := r.post(0, "reloaded", "before")
	until(t, "the event to wait for its confirmation", func() bool { return r.broker().Unconfirmed == 1 })

	n := r.nodes[0]
	next, err := n.Reload(t.Context(), r.bundle(options{most: "2Ki"}))
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Signal(t.Context(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	if err := n.WaitRevision(t.Context(), next.TestDigest); err != nil {
		t.Fatal(err)
	}
	after := r.post(0, "reloaded", large)
	until(t, "both events to wait for their confirmations", func() bool { return r.broker().Unconfirmed == 2 })
	b.mode(t, faultproxy.Pass{})
	r.expect("the event before the Hot Reload", r.walk(before), http.StatusAccepted, "")
	r.expect("the event after it", r.walk(after), http.StatusAccepted, "")
	came := []string{receive(t, got).value, receive(t, got).value}
	if slices.Sort(came); !slices.Equal(came, []string{"before", large}) {
		t.Errorf("there came %q, want both events", came)
	}
	if others := r.published("reloaded", got); len(others) > 0 {
		t.Errorf("there came %+v as well", others)
	}
}

// testHandover: both processes of a Zero-Downtime Upgrade are connected at the same
// time, and neither takes the connection of the other.
func testHandover(t *testing.T, b *broker) {
	r := newRig(t, b, options{})
	got := b.topic(t, "upgraded")
	r.published("upgraded", got)
	n := r.nodes[0]
	old := n.Process()
	successor, err := n.Handover(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	holds := make(chan error, 1)
	go func() { holds <- n.WaitHolder(t.Context(), successor) }()
	if err := comes(r, "the successor to take over", holds); err != nil {
		t.Fatal(err)
	}
	until(t, "the connection of the successor", func() bool { return r.logged("message broker connected") == 2 })
	r.expect("an event", r.still(r.post(0, "upgraded", "an event")), http.StatusAccepted, "")
	if m := receive(t, got); m.value != "an event" {
		t.Errorf("there came %+v, want the event", m)
	}
	r.ended(old)
	r.published("upgraded", got)
	if n := r.logged("message broker not connected"); n > 0 {
		t.Errorf("a process lost its connection %d times", n)
	}
}

// testDrain: a message that waits for its confirmation holds the Drain up, and its
// client gets the answer.
func testDrain(t *testing.T, b *broker) {
	r := newRig(t, b, options{})
	got := b.topic(t, "drained")
	r.published("drained", got)
	b.mode(t, faultproxy.Blackhole{})
	waits := r.post(0, "drained", "the last event")
	until(t, "the event to wait for its confirmation", func() bool { return r.broker().Unconfirmed == 1 })
	n := r.nodes[0]
	if err := n.Signal(t.Context(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	until(t, "the Drain", func() bool {
		doc, status, err := n.Readyz(t.Context())
		return err == nil && status == http.StatusServiceUnavailable && slices.ContainsFunc(doc.Reasons, func(why adminapi.ReadyReason) bool {
			return why.Reason == adminapi.ReasonDraining
		})
	})
	b.mode(t, faultproxy.Pass{})
	r.expect("the last event", r.still(waits), http.StatusAccepted, "")
	if m := receive(t, got); m.value != "the last event" {
		t.Errorf("there came %+v, want the last event", m)
	}
	r.ended(n.Process())
}

// testTwoNodes: Nodes publish side by side, each on connections of its own, which a
// broker of MQTT would end if they had the Client Identifier in common.
func testTwoNodes(t *testing.T, b *broker) {
	r := newRig(t, b, options{nodes: 2})
	got := b.topic(t, "shared")
	var (
		waits []<-chan answer
		want  []string
	)
	for i := range 100 {
		body := fmt.Sprintf("event %03d", i)
		waits, want = append(waits, r.post(i%len(r.nodes), "shared", body)), append(want, body)
	}
	for _, w := range waits {
		r.expect("an event", r.still(w), http.StatusAccepted, "")
	}
	var came []string
	for range want {
		came = append(came, receive(t, got).value)
	}
	if slices.Sort(came); !slices.Equal(came, want) {
		t.Errorf("there came %q, want each event once", came)
	}
	if n := r.logged("message broker not connected"); n > 0 {
		t.Errorf("a Node lost its connection %d times", n)
	}
}
