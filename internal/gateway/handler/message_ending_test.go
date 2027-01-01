// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// How the attempt of a message ends, and what that means for it, by the table in
// docs/architecture/07-multi-protocol.md "How a message ends": through the legs of a Node that serves a
// Bundle, for one Upstream, for a composition and for the broker of an Upstream.

// once are the spec lines of an Upstream whose legs have one attempt.
const once = "  retries: {attempts: 0}\n"

// wantEnding checks how an attempt ended, and what that means for a message of an event source.
func wantEnding(t *testing.T, got, want ingress.Ending, means ingress.Result) {
	t.Helper()
	if got != want {
		t.Errorf("Run() = %+v, want %+v", got, want)
	}
	if r := got.Result(); r != means {
		t.Errorf("%+v is the result %d, want %d", got, r, means)
	}
}

// noConnection is the error of an attempt that finds nobody at the address of its Endpoint.
func noConnection() error {
	return &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
}

// TestMessageAnswers covers the status that the one Upstream of a Route answers with: it is that of the Ending,
// without a code, and the Upstream has the message. Of an answer after which the message is tried again, the
// Retry-After counts, in seconds or as a date, and never below zero.
func TestMessageAnswers(t *testing.T) {
	var says reply
	n, _ := newIngress(t, nil, func(sent) reply { return says })
	n.apply(nil, ingressEdge("", kafkaSource), webWith(once), topicRoute("created", "{all...}", kafkaSource, ""))
	defer n.resting()()
	date := func(d time.Duration) string { return n.clk.Now().Add(d).UTC().Format(http.TimeFormat) }
	for _, tt := range []struct {
		status int
		after  string
		means  ingress.Result
		wait   time.Duration
	}{
		{status: 200, means: ingress.Succeeded},
		{status: 202, after: "5", means: ingress.Succeeded},
		{status: 204, means: ingress.Succeeded},
		{status: 299, means: ingress.Succeeded},
		{status: 300, means: ingress.Poison},
		{status: 303, after: "5", means: ingress.Poison},
		{status: 304, means: ingress.Poison},
		{status: 400, after: "5", means: ingress.Poison},
		{status: 401, means: ingress.Poison},
		{status: 404, means: ingress.Poison},
		{status: 409, means: ingress.Poison},
		{status: 422, means: ingress.Poison},
		{status: 408, means: ingress.Failed},
		{status: 408, after: "5", means: ingress.Failed, wait: 5 * time.Second},
		{status: 429, after: "120", means: ingress.Failed, wait: 2 * time.Minute},
		{status: 429, after: date(30 * time.Second), means: ingress.Failed, wait: 30 * time.Second},
		{status: 500, means: ingress.Failed},
		{status: 501, means: ingress.Failed},
		{status: 502, after: "0", means: ingress.Failed},
		{status: 503, after: date(-time.Minute), means: ingress.Failed},
		{status: 503, after: "-5", means: ingress.Failed},
		{status: 503, after: "1.5", means: ingress.Failed},
		{status: 503, after: "soon", means: ingress.Failed},
		{status: 504, after: date(time.Hour), means: ingress.Failed, wait: time.Hour},
		{status: 599, means: ingress.Failed},
	} {
		says = reply{status: tt.status, body: "a body that nobody reads", header: http.Header{"Location": {"/elsewhere"}}}
		if tt.status == 204 || tt.status == 304 {
			says.body = ""
		}
		if tt.after != "" {
			says.header.Set("Retry-After", tt.after)
		}
		t.Run(strconv.Itoa(tt.status)+" "+tt.after, func(t *testing.T) {
			wantEnding(t, n.arrives(kafkaMessage("1")), ingress.Ending{Status: tt.status, Reached: true, RetryAfter: tt.wait}, tt.means)
			if rec := n.last(); rec.Status != tt.status || rec.Code != "" || rec.Attempts != 1 {
				t.Errorf("record = %d %q after %d attempts, want %d after one", rec.Status, rec.Code, rec.Attempts, tt.status)
			}
		})
		// A 2xx between them keeps the breaker and the health of the Endpoint out of it.
		says = reply{status: http.StatusOK}
		n.arrives(kafkaMessage("1"))
	}
}

// TestMessageWithoutAnswer covers a leg that gets no answer. Where no request went out on any of its attempts, the
// message waits for its Upstream. Where one did, the Upstream may have the message, and the attempt has failed, also
// when a later one found no connection.
func TestMessageWithoutAnswer(t *testing.T) {
	// An Endpoint that takes long to answer is not stalled yet by then, which would set a timer of its own.
	const patient = once + "  timeout: 2s\n  healthCheck: {stallTimeout: 10s}\n"
	// waits leaves an attempt without an answer until the Node gives it up, and ends it with err then.
	waits := func(err error) func(int64, sent) reply {
		return func(_ int64, s sent) reply {
			<-s.gone
			return reply{err: err}
		}
	}
	fails := func(errs ...error) func(int64, sent) reply {
		return func(i int64, _ sent) reply { return reply{err: errs[min(int(i), len(errs))-1]} }
	}
	again := "  retries: {attempts: 1, retryOn: \"error != null\"}\n"
	lost, unproven := io.ErrUnexpectedEOF, error(&net.OpError{Op: "remote error", Err: tls.AlertError(40)})
	for _, tt := range []struct {
		name, upstream string
		// answer is what the attempt with this number, from 1, gets.
		answer func(i int64, s sent) reply
		// before is how many messages the Upstream gets ahead of this one, and passes the time that this one waits.
		before int
		passes time.Duration
		want   ingress.Ending
		means  ingress.Result
	}{
		{name: "no connection", upstream: once, answer: fails(noConnection()), want: ingress.Ending{Status: 502, Code: "RZ-UP-001"}, means: ingress.Held},
		{name: "no connection at two attempts", upstream: again, answer: fails(noConnection()), want: ingress.Ending{Status: 502, Code: "RZ-UP-007"}, means: ingress.Held},
		{name: "a TLS handshake that fails", upstream: once, answer: fails(unproven), want: ingress.Ending{Status: 502, Code: "RZ-UP-002"}, means: ingress.Held},
		{
			name: "no connection in time", upstream: patient, answer: waits(noConnection()), passes: 2 * time.Second,
			want: ingress.Ending{Status: 504, Code: "RZ-UP-003"}, means: ingress.Held,
		},
		{name: "a connection that breaks off", upstream: once, answer: fails(lost), want: ingress.Ending{Status: 502, Code: "RZ-UP-004", Reached: true}, means: ingress.Failed},
		{
			name: "no answer in time", upstream: patient, answer: waits(context.Canceled), passes: 2 * time.Second,
			want: ingress.Ending{Status: 504, Code: "RZ-UP-003", Reached: true}, means: ingress.Failed,
		},
		{
			name: "a connection that breaks off, and then none", upstream: again, answer: fails(lost, noConnection()),
			want: ingress.Ending{Status: 502, Code: "RZ-UP-007", Reached: true}, means: ingress.Failed,
		},
		{
			name: "no connection, and then one that breaks off", upstream: again, answer: fails(noConnection(), lost),
			want: ingress.Ending{Status: 502, Code: "RZ-UP-007", Reached: true}, means: ingress.Failed,
		},
		{
			name: "an open breaker", upstream: once, answer: fails(lost), before: 20,
			want: ingress.Ending{Status: 503, Code: "RZ-UP-005"}, means: ingress.Held,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var asked atomic.Int64
			n, _ := newIngress(t, nil, func(s sent) reply { return tt.answer(asked.Add(1), s) })
			n.apply(nil, ingressEdge("", kafkaSource), webWith(tt.upstream), topicRoute("created", "{all...}", kafkaSource, ""))
			defer n.resting()()
			for range tt.before {
				n.arrives(kafkaMessage("1"))
			}
			ended := make(chan ingress.Ending, 1)
			go func() { ended <- n.h.Run(t.Context(), kafkaMessage("1")) }()
			if tt.passes > 0 {
				waitUntil(t, "the attempt", func() bool { return asked.Load() > 0 })
				n.passes(tt.passes)
			}
			wantEnding(t, <-ended, tt.want, tt.means)
		})
	}
}

// TestMessageWithoutPlace covers a message that finds the in-flight ceiling of its Upstream full: it waits, as no
// request went out.
func TestMessageWithoutPlace(t *testing.T) {
	asked, goOn := make(chan struct{}, 1), make(chan struct{})
	n, _ := newIngress(t, nil, func(sent) reply {
		asked <- struct{}{}
		<-goOn
		return reply{status: http.StatusOK}
	})
	n.apply(nil, ingressEdge("", kafkaSource), webWith(once+"  circuitBreaker: {maxConnections: 1, maxPendingRequests: 0}\n"), topicRoute("created", "{all...}", kafkaSource, ""))
	defer n.resting()()
	first := make(chan ingress.Ending, 1)
	go func() { first <- n.h.Run(t.Context(), kafkaMessage("1")) }()
	<-asked
	wantEnding(t, n.arrives(kafkaMessage("2")), ingress.Ending{Status: 503, Code: "RZ-UP-006"}, ingress.Held)
	close(goOn)
	wantEnding(t, <-first, ingress.Ending{Status: 200, Reached: true}, ingress.Succeeded)
}

// TestMessageAnswerBody covers the body of an answer, which nobody gets: the Node reads it to its end and keeps
// nothing of it, however long it is, and one that breaks off, or does not end within the time of the Route, is no
// answer, whatever its status was. An event stream is a body as any other, without a place in the share of
// long-lived operations.
func TestMessageAnswerBody(t *testing.T) {
	const large = 3 << 20
	typed := func(contentType string) http.Header { return http.Header{"Content-Type": {contentType}} }
	broken := func() io.ReadCloser { return &errReader{data: []byte("data: 1\n\n"), err: io.ErrUnexpectedEOF} }
	for _, tt := range []struct {
		name   string
		answer func(n *served, s sent) reply
		// during is what happens once the Node has the header section of the answer.
		during func(n *served)
		want   ingress.Ending
		means  ingress.Result
	}{
		{
			name:   "larger than the Node would buffer",
			answer: func(*served, sent) reply { return reply{status: 200, body: strings.Repeat("v", large)} },
			want:   ingress.Ending{Status: 200, Reached: true}, means: ingress.Succeeded,
		},
		{
			name:   "that breaks off",
			answer: func(*served, sent) reply { return reply{status: 200, live: broken()} },
			want:   ingress.Ending{Status: 502, Code: "RZ-UP-004", Reached: true}, means: ingress.Failed,
		},
		{
			name: "of a 503 that breaks off",
			answer: func(*served, sent) reply {
				return reply{status: 503, live: broken(), header: http.Header{"Retry-After": {"7"}}}
			},
			want: ingress.Ending{Status: 502, Code: "RZ-UP-004", Reached: true, RetryAfter: 7 * time.Second}, means: ingress.Failed,
		},
		{
			name: "of a 404 that breaks off", answer: func(*served, sent) reply { return reply{status: 404, live: broken()} },
			want: ingress.Ending{Status: 502, Code: "RZ-UP-004", Reached: true}, means: ingress.Failed,
		},
		{
			name: "that never ends",
			answer: func(n *served, s sent) reply {
				r := n.ups.streams(s)
				r.header = typed("application/json")
				return r
			},
			during: func(n *served) {
				f := <-n.ups.feeds
				f.sends("[1,")
				n.passes(4 * time.Second)
			},
			want: ingress.Ending{Status: 504, Code: "RZ-UP-003", Reached: true}, means: ingress.Failed,
		},
		{
			name: "of events", answer: func(n *served, s sent) reply { return n.ups.streams(s) },
			during: func(n *served) {
				f := <-n.ups.feeds
				for range 3 {
					f.sends("data: 1\n\n")
				}
				if long := n.units.LongLived(); long != 0 {
					n.t.Errorf("%d places of the long-lived operations are taken, want none", long)
				}
				_ = f.Close()
			},
			want: ingress.Ending{Status: 200, Reached: true}, means: ingress.Succeeded,
		},
		{
			name: "of events that break off",
			answer: func(*served, sent) reply {
				return reply{status: 200, live: broken(), header: typed("text/event-stream")}
			},
			want: ingress.Ending{Status: 502, Code: "RZ-UP-004", Reached: true}, means: ingress.Failed,
		},
		{
			name: "of events that never end", answer: func(n *served, s sent) reply { return n.ups.streams(s) },
			during: func(n *served) {
				f := <-n.ups.feeds
				f.sends("data: 1\n\n")
				n.passes(4 * time.Second)
			},
			want: ingress.Ending{Status: 504, Code: "RZ-UP-003", Reached: true}, means: ingress.Failed,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var n *served
			n, _ = newIngress(t, nil, func(s sent) reply { return tt.answer(n, s) })
			n.apply(nil, ingressEdge("  limits: {maxResponseBodyBytes: 1024}\n", kafkaSource), webWith(once), topicRoute("created", "{all...}", kafkaSource, "  timeout: 4s\n"))
			defer n.resting()()
			ended := make(chan ingress.Ending, 1)
			go func() { ended <- n.h.Run(t.Context(), kafkaMessage("1")) }()
			if tt.during != nil {
				tt.during(n)
			}
			wantEnding(t, <-ended, tt.want, tt.means)
			if rec := n.last(); rec.ResponseBytes != 0 || rec.Status != tt.want.Status || rec.Code != tt.want.Code {
				t.Errorf("record = %d %q with %d bytes of an answer, want %d %q with none that anybody got", rec.Status, rec.Code, rec.ResponseBytes, tt.want.Status, tt.want.Code)
			}
		})
	}
}

// TestMessageAnswerIsReadToItsEnd checks that the body of an answer, whatever its status is, is read up to its end and
// then closed, after which its connection can carry the next request.
func TestMessageAnswerIsReadToItsEnd(t *testing.T) {
	for _, status := range []int{200, 404, 503} {
		b := newTracked(strings.Repeat("v", 200<<10))
		n, _ := newIngress(t, nil, func(sent) reply { return reply{status: status, live: b} })
		n.apply(nil, ingressEdge("", kafkaSource), webWith(once), topicRoute("created", "{all...}", kafkaSource, ""))
		if got := n.arrives(kafkaMessage("1")); got.Status != status {
			t.Errorf("Run() = %+v, want the %d of the Upstream", got, status)
		}
		b.mu.Lock()
		if left, err := io.ReadAll(b.Reader); err != nil || len(left) != 0 || !b.closed {
			t.Errorf("%d: %d bytes of the body are left, closed %t; want it read and closed", status, len(left), b.closed)
		}
		b.mu.Unlock()
	}
}

// composed returns the Route created for the records of Kafka, which runs a step for each of ups, with its name and
// the Upstream of the same name, in this mode.
func composed(mode string, ups ...string) string {
	spec := "  match: {topic: \"{all...}\"}\n  eventSources: [" + kafkaSource + "]\n  composition:\n    mode: " + mode + "\n    steps:\n"
	for _, u := range ups {
		spec += "      - {name: " + u + ", upstream: " + u + ", path: /" + u
		if mode == string(v1alpha1.CompositionModeAggregate) {
			spec += ", group: " + u
		}
		spec += "}\n"
	}
	return resource("Route", "created", spec)
}

// TestMessageComposition covers a composition, whose failed step decides on the message by its own answer: what its
// Upstream said and when it wants to be asked again, or that it was away. Once any step has reached its Upstream, a
// step that finds its own one away has failed the attempt, since a hold would repeat the other one's message without an
// end.
func TestMessageComposition(t *testing.T) {
	answers := map[string]reply{
		"ok": jsonReply(`{"n":1}`), "gone": {err: noConnection()}, "lost": {err: io.ErrUnexpectedEOF},
		"busy":    {status: 503, header: http.Header{"Retry-After": {"9"}}},
		"limited": {status: 429, header: http.Header{"Retry-After": {"Thu, 01 Oct 2026 12:00:20 GMT"}}},
		"refuses": {status: 422, header: http.Header{"Retry-After": {"9"}}},
	}
	const aggregate, sequential = "aggregate", "sequential"
	for _, tt := range []struct {
		name, mode string
		// first and second name the answers of the two steps.
		first, second string
		want          ingress.Ending
		means         ingress.Result
	}{
		{"both succeed", aggregate, "ok", "ok", ingress.Ending{Status: 200, Reached: true}, ingress.Succeeded},
		{"one after the other", sequential, "ok", "ok", ingress.Ending{Status: 200, Reached: true}, ingress.Succeeded},
		{"a 503 of one", aggregate, "busy", "ok", ingress.Ending{Status: 502, Code: "RZ-UP-011", Answer: 503, RetryAfter: 9 * time.Second, Reached: true}, ingress.Failed},
		{"a 503 of the first", sequential, "busy", "ok", ingress.Ending{Status: 502, Code: "RZ-UP-011", Answer: 503, RetryAfter: 9 * time.Second, Reached: true}, ingress.Failed},
		{"a 429 of the first", sequential, "limited", "ok", ingress.Ending{Status: 502, Code: "RZ-UP-011", Answer: 429, RetryAfter: 20 * time.Second, Reached: true}, ingress.Failed},
		{"a 422 of the first", sequential, "refuses", "ok", ingress.Ending{Status: 502, Code: "RZ-UP-011", Answer: 422, RetryAfter: 9 * time.Second, Reached: true}, ingress.Poison},
		{"a 503 of the last, whose answer is that of the Route", sequential, "ok", "busy", ingress.Ending{Status: 503, RetryAfter: 9 * time.Second, Reached: true}, ingress.Failed},
		{"a 422 of the last", sequential, "ok", "refuses", ingress.Ending{Status: 422, Reached: true}, ingress.Poison},
		{"nobody at the first", sequential, "gone", "ok", ingress.Ending{Status: 502, Code: "RZ-UP-001"}, ingress.Held},
		{"nobody at either", aggregate, "gone", "gone", ingress.Ending{Status: 502, Code: "RZ-UP-001"}, ingress.Held},
		{"nobody at the second", sequential, "ok", "gone", ingress.Ending{Status: 502, Code: "RZ-UP-001", Reached: true}, ingress.Failed},
		{"a connection of the first that breaks off", sequential, "lost", "ok", ingress.Ending{Status: 502, Code: "RZ-UP-004", Reached: true}, ingress.Failed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n, _ := newIngress(t, nil, func(s sent) reply {
				if s.host == "first.example:80" {
					return answers[tt.first]
				}
				return answers[tt.second]
			})
			to := func(name string) string {
				return resource("Upstream", name, "  protocol: http\n  endpoints: [{address: \""+name+".example:80\"}]\n"+once)
			}
			n.apply(nil, ingressEdge("", kafkaSource), to("first"), to("second"), composed(tt.mode, "first", "second"))
			defer n.resting()()
			wantEnding(t, n.arrives(kafkaMessage(`{"n":1}`, "content-type", "application/json")), tt.want, tt.means)
		})
	}
}

// TestMessageToBroker covers a Route to the broker of an Upstream, which has no status for a message: its confirmation
// is the 202 of the Node. One that it refuses for good is poison, and one that it refuses for now waits, since the
// broker has nothing of it. Where no answer came, or the broker says that it kept the message all the same, the attempt
// has failed.
func TestMessageToBroker(t *testing.T) {
	words := errors.New("the broker's own words")
	refuses := func(err error) func(*messagingtest.Broker) {
		return func(b *messagingtest.Broker) { b.Answer(func(*messaging.Message) error { return err }) }
	}
	kept := &messaging.Error{Kind: resilience.KindRefused, Reason: messaging.ReasonReplicas, Kept: true, Err: words}
	for _, tt := range []struct {
		name string
		// before is what the broker is told ahead of the message, and passes the time that this waits, once
		// the broker has received so many.
		before   func(*messagingtest.Broker)
		received int
		passes   time.Duration
		want     ingress.Ending
		means    ingress.Result
	}{
		{name: "the broker confirms", want: ingress.Ending{Status: 202, Reached: true}, means: ingress.Succeeded},
		{
			name: "the broker refuses for good", before: refuses(messaging.Refused(messaging.ReasonUnknownTopic, words)),
			want: ingress.Ending{Status: 502, Code: "RZ-UP-013", Final: true}, means: ingress.Poison,
		},
		{
			name: "the broker refuses a message that is too large", before: refuses(messaging.Refused(messaging.ReasonTooLarge, words)),
			want: ingress.Ending{Status: 502, Code: "RZ-UP-013", Final: true}, means: ingress.Poison,
		},
		{
			name: "the broker refuses for now", before: refuses(messaging.Refused(messaging.ReasonBusy, words)),
			want: ingress.Ending{Status: 502, Code: "RZ-UP-013"}, means: ingress.Held,
		},
		{
			name: "the broker refuses for now and keeps the message", before: refuses(kept),
			want: ingress.Ending{Status: 502, Code: "RZ-UP-013", Reached: true}, means: ingress.Failed,
		},
		{
			name: "the connection ends before the confirmation", before: refuses(&messaging.Error{Kind: resilience.KindReset, Err: words}),
			want: ingress.Ending{Status: 502, Code: "RZ-UP-004", Reached: true}, means: ingress.Failed,
		},
		{
			name: "no confirmation in time", before: func(b *messagingtest.Broker) { b.Mute(true) }, received: 1, passes: 15 * time.Second,
			want: ingress.Ending{Status: 504, Code: "RZ-UP-003", Reached: true}, means: ingress.Failed,
		},
		{
			name: "no connection", before: func(b *messagingtest.Broker) { b.Stop(nil) }, passes: 3 * time.Second,
			want: ingress.Ending{Status: 502, Code: "RZ-UP-001"}, means: ingress.Held,
		},
		{
			name: "a sign-in that the broker refuses", before: func(b *messagingtest.Broker) { b.RefuseSignIn(words) }, passes: 3 * time.Second,
			want: ingress.Ending{Status: 502, Code: "RZ-UP-013"}, means: ingress.Held,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n, b := newIngress(t, nil, func(sent) reply { return reply{err: noConnection()} })
			n.apply(nil, ingressEdge("", kafkaSource), brokerUpstream("nats", ordersTopic, once+"  connectTimeout: 3s\n"),
				resource("Route", "created", "  match: {topic: \"{all...}\"}\n  eventSources: ["+kafkaSource+"]\n  upstreams: [{name: events}]\n"))
			defer n.resting()()
			defer n.clk.Advance(refusalsLogged)
			if tt.before != nil {
				tt.before(b)
			}
			ended := make(chan ingress.Ending, 1)
			go func() { ended <- n.h.Run(t.Context(), kafkaMessage("1")) }()
			if tt.passes > 0 {
				waitUntil(t, "the message", func() bool { return len(b.Received()) == tt.received })
				n.passes(tt.passes)
			}
			wantEnding(t, <-ended, tt.want, tt.means)
		})
	}
}

// TestMessageEndsInThePolicies covers the answers of Policies in the request Phases, after which no Upstream gets the
// message: a 2xx has done what there was to do, a denial and a failed validation will not be another one the next time,
// and a limit, a State Store that is away or a full buffer budget is what the message waits for. What a Policy says
// in Retry-After is for clients: the table has a wait of its own for each.
func TestMessageEndsInThePolicies(t *testing.T) {
	later := http.Header{"Retry-After": {"30"}}
	for _, tt := range []struct {
		name  string
		says  filter.Result
		want  ingress.Ending
		means ingress.Result
	}{
		{"a 200", filter.Reply(&filter.Response{Status: 200, Body: []byte("done")}), ingress.Ending{Status: 200}, ingress.Succeeded},
		{"a 204", filter.Reply(&filter.Response{Status: 204, Header: later}), ingress.Ending{Status: 204}, ingress.Succeeded},
		{"a 302", filter.Reply(&filter.Response{Status: 302}), ingress.Ending{Status: 302}, ingress.Poison},
		{"a 503 without a code", filter.Reply(&filter.Response{Status: 503, Header: later}), ingress.Ending{Status: 503}, ingress.Failed},
		{"a denial", filter.Deny(403, "RZ-AUTH-010", nil), ingress.Ending{Status: 403, Code: "RZ-AUTH-010"}, ingress.Poison},
		{"a validation that fails", filter.Deny(400, "RZ-RT-009", nil), ingress.Ending{Status: 400, Code: "RZ-RT-009"}, ingress.Poison},
		{"a limit of the Node", filter.Deny(429, "RZ-RL-001", later), ingress.Ending{Status: 429, Code: "RZ-RL-001"}, ingress.Held},
		{"a limit of all Nodes", filter.Deny(429, "RZ-RL-002", later), ingress.Ending{Status: 429, Code: "RZ-RL-002"}, ingress.Held},
		{"a limit whose expression fails", filter.Deny(503, "RZ-RL-005", nil), ingress.Ending{Status: 503, Code: "RZ-RL-005"}, ingress.Poison},
		{"a State Store that is away", filter.Deny(503, "RZ-STS-001", nil), ingress.Ending{Status: 503, Code: "RZ-STS-001"}, ingress.Held},
		{"a full buffer budget", filter.Deny(503, "RZ-RT-004", nil), ingress.Ending{Status: 503, Code: "RZ-RT-004"}, ingress.Held},
		{"a Policy that cannot decide", filter.Deny(503, "RZ-RT-011", nil), ingress.Ending{Status: 503, Code: "RZ-RT-011"}, ingress.Failed},
		{"a Plugin that traps", filter.Deny(500, "RZ-PLG-001", nil), ingress.Ending{Status: 500, Code: "RZ-PLG-001"}, ingress.Poison},
		{"a Plugin without an instance", filter.Deny(503, "RZ-PLG-004", nil), ingress.Ending{Status: 503, Code: "RZ-PLG-004"}, ingress.Held},
	} {
		for _, p := range []phase.Phase{phase.OnRequestHeaders, phase.OnRequestBody, phase.OnRoute} {
			t.Run(tt.name+" in "+p.String(), func(t *testing.T) {
				k := newKit(t)
				var legs atomic.Int64
				answers := handlertest.Policy("answers", phase.ClassTransform, v1alpha1.PolicyTypePlugin, filterFunc(func(context.Context, phase.Phase, filter.Exchange) filter.Result { return tt.says }), p)
				s := k.publish(ingressSpec(onTopic("created", "{all...}", counted(&legs), kafkaSource, answers)))
				wantEnding(t, k.arrives(kafkaMessage("1")), tt.want, tt.means)
				if legs.Load() != 0 {
					t.Error("an Upstream got the message")
				}
				k.idle(s)
			})
		}
	}
}

// TestMessageEndsInRealPolicies covers the same with Policies of the release on a Node that serves a Bundle: each ends
// the message of a source as the table says, and the one that passes them reaches the Upstream.
func TestMessageEndsInRealPolicies(t *testing.T) {
	n, _ := newIngress(t, nil, func(sent) reply { return reply{status: http.StatusOK} })
	n.apply(nil, ingressEdge("", kafkaSource), webWith(""),
		policy("known", v1alpha1.PolicyTypeAuthzCEL, `{rule: "request.headers['x-region'] == 'eu'"}`, ""),
		policy("shape", v1alpha1.PolicyTypeValidationJSONSchema, `{schema: {type: object, required: [n], properties: {n: {type: integer}}}}`, ""),
		policy("stamp", v1alpha1.PolicyTypeTransformRequest, `{set: [{target: body, name: seen, valueExpression: "request.body.n / (request.body.n - 1)"}]}`, ""),
		topicRoute("created", "orders.{event}", kafkaSource, attached("known", "shape", "stamp")))
	defer n.resting()()
	message := func(value string, headers ...string) *ingress.Arrival {
		return kafkaMessage(value, append(headers, "content-type", "application/json")...)
	}
	eu := []string{"x-region", "eu"}
	for _, tt := range []struct {
		name  string
		a     *ingress.Arrival
		full  bool
		want  ingress.Ending
		means ingress.Result
	}{
		{name: "it passes them", a: message(`{"n":2}`, eu...), want: ingress.Ending{Status: 200, Reached: true}, means: ingress.Succeeded},
		{name: "authz.cel denies it", a: message(`{"n":2}`, "x-region", "us"), want: ingress.Ending{Status: 403, Code: "RZ-AUTH-010"}, means: ingress.Poison},
		{name: "authz.cel cannot tell", a: message(`{"n":2}`), want: ingress.Ending{Status: 403, Code: "RZ-AUTH-015"}, means: ingress.Poison},
		{name: "the schema refuses it", a: message(`{"n":"2"}`, eu...), want: ingress.Ending{Status: 400, Code: "RZ-RT-009"}, means: ingress.Poison},
		{name: "it is no JSON", a: message(`{"n":2`, eu...), want: ingress.Ending{Status: 400, Code: "RZ-RT-028"}, means: ingress.Poison},
		{name: "there is no room for its values", a: message(`{"n":2}`, eu...), full: true, want: ingress.Ending{Status: 503, Code: "RZ-RT-004"}, means: ingress.Held},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.full {
				defer n.spend()()
			}
			wantEnding(t, n.arrives(tt.a), tt.want, tt.means)
			if got := len(n.ups.take()); (got == 1) != tt.want.Reached {
				t.Errorf("the Upstream got %d messages, want one: %t", got, tt.want.Reached)
			}
		})
	}
}

// TestMessageFieldsReachEveryUpstream covers ruralz-message-null and ruralz-client-id
// (docs/architecture/07-multi-protocol.md "A message as a request") at an Upstream of each kind: a service of HTTP and
// the steps of a composition get them as any other field, and the message for a broker has of them what an expression
// of its Upstream takes.
func TestMessageFieldsReachEveryUpstream(t *testing.T) {
	gone := kafkaMessage("", "ruralz-message-null", "forged", "ruralz-client-id", "forged")
	gone.Value = nil
	device := deviceMessage("state/7", "on", "ruralz-client-id", "forged", "ruralz-message-null", "forged")
	const settings = "    topic: events\n    headers:\n" +
		"      gone: '\"ruralz-message-null\" in request.headers ? request.headers[\"ruralz-message-null\"] : \"\"'\n" +
		"      device: '\"ruralz-client-id\" in request.headers ? request.headers[\"ruralz-client-id\"] : \"\"'\n"
	// route returns the Route for the messages of the source from, or of the devices where it is empty.
	route := func(from, to string) string {
		sources := ""
		if from != "" {
			sources = "  eventSources: [" + from + "]\n"
		}
		return resource("Route", "taken", "  match: {topic: \"{all...}\"}\n"+sources+to)
	}
	steps := "  composition:\n    mode: aggregate\n    steps:\n      - {name: first, upstream: web, path: /first, group: first}\n      - {name: second, upstream: web, path: /second, group: second}\n"
	for _, m := range []struct {
		name, from   string
		a            *ingress.Arrival
		null, client []string
		headers      string
	}{
		{"a record without a value", kafkaSource, gone, []string{"true"}, nil, " device: gone:true"},
		{"a message of a device", "", device, nil, []string{"meter-7"}, " device:meter-7 gone:"},
	} {
		for _, to := range []struct {
			kind, route string
			legs        int
		}{
			{"http", "  upstreams: [{name: web}]\n", 1},
			{"composition", steps, 2},
			{"kafka", "  upstreams: [{name: events}]\n", 0},
			{"nats", "  upstreams: [{name: events}]\n", 0},
			{"mqtt", "  upstreams: [{name: events}]\n", 0},
		} {
			t.Run(m.name+" to "+to.kind, func(t *testing.T) {
				n, b := newIngress(t, nil, func(sent) reply { return jsonReply(`{"n":1}`) })
				docs := []string{ingressEdge("")}
				if m.from != "" {
					docs[0] = ingressEdge("", m.from)
				}
				if to.legs > 0 {
					docs = append(docs, webWith(once))
				} else {
					docs = append(docs, brokerUpstream(to.kind, settings, once))
				}
				n.apply(nil, append(docs, route(m.from, to.route))...)
				defer n.resting()()
				if got := n.arrives(m.a); got.Result() != ingress.Succeeded {
					t.Fatalf("Run() = %+v, want that the message succeeds", got)
				}
				legs := n.ups.take()
				for _, s := range legs {
					if got, want := [][]string{s.header["Ruralz-Message-Null"], s.header["Ruralz-Client-Id"]}, [][]string{m.null, m.client}; !reflect.DeepEqual(got, want) {
						t.Errorf("%s has the fields %v, want %v", s.uri, got, want)
					}
				}
				if len(legs) != to.legs {
					t.Errorf("%d requests went out, want %d", len(legs), to.legs)
				}
				if to.legs > 0 {
					return
				}
				if got := messageText(t, b); !strings.Contains(got, m.headers+" ") || strings.Contains(got, "forged") {
					t.Errorf("the broker got %s, want the headers%s", got, m.headers)
				}
			})
		}
	}
}
