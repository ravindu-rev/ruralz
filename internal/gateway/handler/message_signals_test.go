// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cel/celtypes"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/rollout"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/redact"
	"github.com/ravindu-rev/ruralz/internal/telemetry/aggregate"
	"github.com/ravindu-rev/ruralz/internal/telemetry/aggregate/aggregatetest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// What a Node tells of a message: its signals, those of an attempt that turned out to be none, and what the Policies
// see of it (docs/architecture/10-observability.md "Naming and label rules", "Span model" and "Access logs").

// TestMessageSignals covers the signals of an attempt: the request metrics, where an event source stands in the place
// of a listener and the protocol is that of the message, the access record with the place of the message at its broker,
// the /tap event, the CONSUMER span and the count of a Rollout. Nobody gets the answer, so none of it has any bytes of
// that. A message of a device has its client and Consumer, and no place.
func TestMessageSignals(t *testing.T) {
	third := kafkaMessage(`{"n":1}`, "x-region", "eu")
	third.Attempt = 3
	subject := kafkaMessage(`{"n":1}`)
	subject.Listener, subject.Scheme, subject.Topic, subject.Position, subject.Key = natsSource, "nats", "events.new", "EVENTS/12", nil
	floors := kafkaMessage(`{"n":1}`)
	floors.Listener, floors.Scheme = mqttSource, "mqtt"
	*floors.Message = ingress.Message{Topic: "floors/3", Value: floors.Value}
	device := deviceMessage("state/7", `{"n":1}`)
	device.Scheme = "mqtts"
	for _, tt := range []struct {
		name  string
		a     *ingress.Arrival
		proto int
		label string
		path  string
		span  emit.MessageAttrs
		// client and consumer are those of the device.
		client, consumer string
	}{
		{
			name: "of Kafka", a: third, proto: emit.ProtoKafka, label: "kafka", path: "/orders.created",
			span: emit.MessageAttrs{Listener: kafkaSource, System: "kafka", Topic: "orders.created", ID: "orders.created/3/41", Group: "shop", Partition: "3", Offset: 41, Tentative: true},
		},
		{
			name: "of NATS", a: subject, proto: emit.ProtoNATS, label: "nats", path: "/events.new",
			span: emit.MessageAttrs{Listener: natsSource, System: "nats", Topic: "events.new", ID: "EVENTS/12", Group: "shop-events", Tentative: true},
		},
		{
			name: "of an MQTT broker", a: floors, proto: emit.ProtoMQTT, label: "mqtt", path: "/floors/3",
			span: emit.MessageAttrs{Listener: mqttSource, System: "mqtt", Topic: "floors/3", Group: "shop-floors", Tentative: true},
		},
		{
			name: "of a device", a: device, proto: emit.ProtoMQTT, label: "mqtt", path: "/state/7", client: "192.0.2.7", consumer: "meters",
			span: emit.MessageAttrs{Listener: meterPort, System: "mqtt", Topic: "state/7"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			counts := rollout.New(1)
			spec := ingressSpec(onTopic("taken", "{all...}", handlertest.Respond("orders", http.StatusOK, http.Header{}, "the answer"), tt.a.Listener))
			spec.Rollout = counts.Handle("rollout")
			counts.Activate(spec.Rollout)
			s := k.publish(spec)
			w := subscribe(t, k)
			if got, want := k.arrives(tt.a), (ingress.Ending{Status: http.StatusOK}); got != want {
				t.Fatalf("Run() = %+v, want %+v", got, want)
			}

			l, r := k.plan.ListenerHandles(tt.a.Listener), k.plan.RouteHandles("taken")
			if got := l.Requests.Events(); !slices.Equal(got, []handlertest.ListenerRequest{{Protocol: tt.proto, Status: 200, Origin: emit.OriginUpstream}}) {
				t.Errorf("%s has counted the requests %+v", tt.a.Listener, got)
			}
			if in, out := l.RequestBody.Values(), l.ResponseBody.Values(); !slices.Equal(in, []uint64{7}) || !slices.Equal(out, []uint64{0}) {
				t.Errorf("the bodies have the sizes %v and %v, want the 7 bytes of the value, and none of an answer that nobody got", in, out)
			}
			if got, n, d := r.Requests.Statuses(), len(r.Duration.Values()), len(l.Gateway.Values()); !slices.Equal(got, []int{200}) || n != 1 || d != 1 {
				t.Errorf("the Route has counted %v with %d durations, and the Node %d", got, n, d)
			}
			if got := counts.Counts()["rollout"]; got != (rollout.Counts{Requests: 1}) {
				t.Errorf("the Rollout has counted %+v, want one request", got)
			}

			rec := k.record()
			if rec.Listener != tt.a.Listener || rec.Protocol != tt.label || rec.Method != http.MethodPost || rec.Host != "" || rec.Path != tt.path || rec.Route != "taken" ||
				rec.Status != 200 || rec.Code != "" || rec.RequestBytes != 7 || rec.ResponseBytes != 0 || rec.Messages || rec.Upstream != "orders" {
				t.Errorf("record = %+v, want the POST of the message", rec)
			}
			if rec.MessagePosition != tt.a.Position || rec.MessageAttempt != tt.a.Attempt || rec.ClientAddress != tt.client || rec.Consumer != tt.consumer || rec.TLSVersion != "" {
				t.Errorf("record = attempt %d of %q from %q of %q, want %d of %q from %q of %q", rec.MessageAttempt, rec.MessagePosition, rec.ClientAddress, rec.Consumer, tt.a.Attempt, tt.a.Position, tt.client, tt.consumer)
			}

			<-w.lines
			for _, part := range []string{
				`"listener":"` + tt.a.Listener + `"`, `"protocol":"` + tt.label + `"`, `"route":"taken"`, `"method":"POST"`, `"path":"` + tt.path + `"`, `"status":200`, `"ruralz-topic":["` + tt.a.Topic + `"]`,
			} {
				if line := w.String(); !strings.Contains(line, part) {
					t.Errorf("the event lacks %s: %s", part, line)
				}
			}

			spans := k.tracer.Spans("message")
			if len(spans) != 1 || len(k.tracer.Spans("server")) != 0 {
				t.Fatalf("%d spans of messages and %d of a server, want one of the message alone", len(spans), len(k.tracer.Spans("server")))
			}
			if got := spans[0]; got.Message != tt.span || got.Attr(catalog.AttrRoute) != "taken" || got.Attr(catalog.AttrRevision) != s.Revision.Digest.Short() || got.Attr(catalog.AttrConsumer) != tt.consumer {
				t.Errorf("the span has %+v and %v, want %+v with the Route, the Revision and the Consumer %q", got.Message, got.Attributes(), tt.span, tt.consumer)
			}
			if ended, status, code := spans[0].Done(); !ended || status != 200 || code != "" {
				t.Errorf("the span ends (%t) with %d %q, want 200", ended, status, code)
			}
		})
	}
}

// TestHeldMessageLeavesNoTrace covers an attempt that was none, since what the message needs has no room or is away: of a
// message of an event source there is no metric of a request, no count of a Rollout, no access record, no /tap event, no
// onLog and no span, however far it got. Every Policy that it met finishes all the same. The same answer to a message
// of a device, which nobody tries again, has all of them, and so has an attempt that an Upstream may have had.
func TestHeldMessageLeavesNoTrace(t *testing.T) {
	for _, tt := range []struct {
		name string
		// denies is the code with which a Policy of this Phase answers, and fails the one with which the leg ends,
		// which had reached the Upstream where reached is set.
		denies  string
		at      phase.Phase
		fails   string
		reached bool
		status  int
		held    bool
		// sees is what the Policy that watches notes ahead of its end.
		sees []string
	}{
		{name: "in onRequestHeaders", denies: "RZ-STS-001", at: phase.OnRequestHeaders, status: 503, held: true, sees: []string{"watch onRequestHeaders"}},
		{name: "in onRoute", denies: "RZ-RL-003", at: phase.OnRoute, status: 429, held: true, sees: []string{"watch onRequestHeaders", "watch onRoute"}},
		{name: "in its leg", fails: "RZ-UP-001", status: 502, held: true, sees: []string{"watch onRequestHeaders", "watch onRoute"}},
		{name: "in its leg, once it was out", fails: "RZ-UP-004", reached: true, status: 502, sees: []string{"watch onRequestHeaders", "watch onRoute"}},
		{name: "a denial", denies: "RZ-AUTH-010", at: phase.OnRequestHeaders, status: 403, sees: []string{"watch onRequestHeaders"}},
	} {
		for _, a := range []*ingress.Arrival{kafkaMessage("1"), deviceMessage("orders.created", "1")} {
			held := tt.held && a.Device == nil
			t.Run(tt.name+" at "+a.Listener, func(t *testing.T) {
				k, seen := newKit(t), &notes{}
				counts := rollout.New(1)
				var fails atomic.Bool
				fails.Store(true)
				watch := handlertest.Policy("watch", phase.ClassTransform, "", &watcher{seen}, phase.OnRequestHeaders, phase.OnRoute, phase.OnLog)
				deny := handlertest.Policy("deny", phase.ClassAdmission, "", filterFunc(func(_ context.Context, p phase.Phase, _ filter.Exchange) filter.Result {
					if tt.denies == "" || p != tt.at || !fails.Load() {
						return filter.Next()
					}
					return filter.Deny(tt.status, tt.denies, nil)
				}), phase.OnRequestHeaders, phase.OnRoute)
				spec := ingressSpec(onTopic("taken", "{all...}", upstreamSays(func(_ context.Context, o *snapshot.Outbound) (int, error) {
					if tt.fails == "" || !fails.Load() {
						return http.StatusOK, nil
					}
					o.Taken.Store(tt.reached)
					return 0, errUpstream(tt.fails)
				}), a.Listener, watch, deny))
				spec.Rollout = counts.Handle("rollout")
				counts.Activate(spec.Rollout)
				s := k.publish(spec)
				w := subscribe(t, k)

				code := tt.denies + tt.fails
				got, want := k.arrives(a), ingress.Ending{Status: tt.status, Code: code, Reached: tt.reached}
				if got != want || (got.Result() == ingress.Held) != tt.held {
					t.Errorf("Run() = %+v, want %+v, which is a hold: %t", got, want, tt.held)
				}
				k.idle(s)
				status := strconv.Itoa(tt.status)
				if held {
					seen.want(t, "of an attempt that was none", append(slices.Clone(tt.sees), "finish "+status)...)
					k.silent(a.Listener)
					if r := k.plan.RouteHandles("taken"); len(r.Requests.Statuses())+len(r.Duration.Values()) != 0 {
						t.Errorf("the Route has counted %v", r.Requests.Statuses())
					}
					if c := counts.Counts()["rollout"]; c != (rollout.Counts{}) {
						t.Errorf("the Rollout has counted %+v, want nothing", c)
					}
					// The event of the next attempt is the first one.
					fails.Store(false)
					k.arrives(a)
					<-w.lines
					if line := w.String(); strings.Contains(line, code) || !strings.Contains(line, `"status":200`) {
						t.Errorf("the first event is %s, want that of the attempt that counts", line)
					}
					return
				}
				seen.want(t, "of an attempt", append(slices.Clone(tt.sees), "watch onLog", "finish "+status)...)
				l := k.plan.ListenerHandles(a.Listener)
				if n := len(l.Requests.Events()); n != 1 {
					t.Errorf("%s has counted %d requests, want one", a.Listener, n)
				}
				if r := k.plan.RouteHandles("taken"); !slices.Equal(r.Requests.Statuses(), []int{tt.status}) {
					t.Errorf("the Route has counted %v, want %d", r.Requests.Statuses(), tt.status)
				}
				if c := counts.Counts()["rollout"]; c.Requests != 1 {
					t.Errorf("the Rollout has counted %+v, want one request", c)
				}
				if rec := k.record(); rec.Status != tt.status || rec.Code != code {
					t.Errorf("record = %d %s, want %d %s", rec.Status, rec.Code, tt.status, code)
				}
				if c := k.node.Responses.Codes(); !slices.Equal(c, []string{code}) {
					t.Errorf("the Node has counted its answers %v, want %s", c, code)
				}
				if spans := k.tracer.Spans("message"); len(spans) != 1 || spans[0].Code != code || len(k.tracer.Spans("filter")) == 0 {
					t.Errorf("%d spans of messages and %d of Filters, want one and those of its Policies", len(spans), len(k.tracer.Spans("filter")))
				}
				<-w.lines
				if line := w.String(); !strings.Contains(line, code) {
					t.Errorf("the event is %s, want one with %s", line, code)
				}
			})
		}
	}
}

// watcher is a Filter that notes the Phases it runs in, and its end.
type watcher struct{ seen *notes }

// Handle implements filter.Filter.
func (w *watcher) Handle(_ context.Context, p phase.Phase, _ filter.Exchange) filter.Result {
	w.seen.add("watch " + p.String())
	return filter.Next()
}

// Finish implements filter.Finisher.
func (w *watcher) Finish(_ context.Context, x filter.Exchange) {
	w.seen.add("finish " + strconv.Itoa(x.Final().Status))
}

// series returns what the registry of n has counted of the families whose names begin with one of prefixes, each as its
// name behind ruralz_ and the values of its labels.
func (n *served) series(prefixes ...string) []string {
	n.t.Helper()
	// A collection repeats the one before it for a moment.
	n.clk.Advance(aggregate.ReuseWindow)
	var out []string
	for _, prefix := range prefixes {
		moved, err := aggregatetest.Moved(n.t.Context(), n.meter, "ruralz_"+prefix)
		if err != nil {
			n.t.Fatal(err)
		}
		for _, s := range moved {
			line := strings.TrimPrefix(s.Name, "ruralz_") + " " + strings.Join(s.Labels, "/")
			if s.Count == 0 {
				line += fmt.Sprintf(" %v", s.Value)
			}
			out = append(out, line)
		}
	}
	slices.Sort(out)
	return out
}

// TestMessageSeries covers what the registry of a Node exports of messages: an attempt that was none moves no series of
// a request, while those of the Upstream that is away, and of the Rate Limit that let it pass, tell why the message
// waits. One that counts moves those of a request, under the name of its event source and its protocol.
func TestMessageSeries(t *testing.T) {
	var says atomic.Pointer[reply]
	n, _ := newIngress(t, nil, func(sent) reply { return *says.Load() })
	n.apply(nil, ingressEdge("", kafkaSource), webWith(once), policy("slow", v1alpha1.PolicyTypeRateLimit, `{localOnly: true, limits: [{requests: 10, window: 1m}]}`, ""),
		topicRoute("created", "orders.{event}", kafkaSource, attached("slow")))
	n.meter.Bind(n.active.Metrics)
	before := n.series("http_", "upstream_attempts", "ratelimit_decisions")
	if len(before) != 0 {
		t.Fatalf("the registry has counted %q before the first message", before)
	}
	says.Store(&reply{err: noConnection()})
	wantEnding(t, n.arrives(kafkaMessage("1")), ingress.Ending{Status: 502, Code: "RZ-UP-001"}, ingress.Held)
	if got := n.series("http_"); len(got) != 0 {
		t.Errorf("a hold moves the series of a request %q", got)
	}
	why := []string{"ratelimit_decisions_total slow/allow_local 1", "upstream_attempts_total web/5xx/connect 1"}
	if got := n.series("upstream_attempts", "ratelimit_decisions"); !slices.Equal(got, why) {
		t.Errorf("a hold moves %q, want %q", got, why)
	}
	says.Store(&reply{status: http.StatusOK, body: "the answer"})
	wantEnding(t, n.arrives(kafkaMessage("1")), ingress.Ending{Status: 200, Reached: true}, ingress.Succeeded)
	want := []string{
		"http_gateway_duration_seconds orders",
		"http_listener_requests_total orders/kafka/2xx/upstream 1",
		"http_request_body_bytes orders",
		"http_request_duration_seconds created",
		"http_requests_total created/2xx 1",
		"http_response_body_bytes orders",
	}
	if got := n.series("http_"); !slices.Equal(got, want) {
		t.Errorf("an attempt moves\n\t%s\nwant\n\t%s", strings.Join(got, "\n\t"), strings.Join(want, "\n\t"))
	}
}

// TestHeldMessageGivesItsTokensBack covers a Rate Limit that admits a message whose Upstream is away: the message takes
// nothing of the limit for as long as it waits, so that it is not the limit in the end that it waits for. An attempt that
// failed has had its token, and the next one waits for another.
func TestHeldMessageGivesItsTokensBack(t *testing.T) {
	k := newKit(t)
	one := int64(1)
	limit := rateLimitPolicy(t, k, "slow", v1alpha1.RateLimitResponseHeadersNone, v1alpha1.RateLimit{Requests: 1, Window: v1alpha1.Duration(time.Hour), Burst: &one})
	code, reached := "RZ-UP-001", false
	k.publish(ingressSpec(onTopic("created", "{all...}", upstreamSays(func(_ context.Context, o *snapshot.Outbound) (int, error) {
		o.Taken.Store(reached)
		return 0, errUpstream(code)
	}), kafkaSource, limit)))
	for range 5 {
		wantEnding(t, k.arrives(kafkaMessage("1")), ingress.Ending{Status: 502, Code: "RZ-UP-001"}, ingress.Held)
	}
	code, reached = "RZ-UP-004", true
	wantEnding(t, k.arrives(kafkaMessage("1")), ingress.Ending{Status: 502, Code: "RZ-UP-004", Reached: true}, ingress.Failed)
	wantEnding(t, k.arrives(kafkaMessage("1")), ingress.Ending{Status: 429, Code: "RZ-RL-001"}, ingress.Held)
}

// TestMessageMirrors covers the mirrors of a Route for messages (docs/architecture/09-traffic-management-and-resilience.md
// "Mirroring"). That of an event source gets its copy, which is what the Upstream got, only once the attempt is over and
// was one, so a message that waits for its Upstream sends none. That of a device gets its copy at once.
func TestMessageMirrors(t *testing.T) {
	type answer struct {
		reply
		goOn chan struct{}
	}
	var says atomic.Pointer[answer]
	asked := make(chan struct{}, 1)
	n, _ := newIngress(t, nil, func(s sent) reply {
		if s.host == mirrorHost {
			return reply{status: http.StatusOK}
		}
		a := says.Load()
		asked <- struct{}{}
		<-a.goOn
		return a.reply
	}, func(o *kitOptions) { o.start, o.mirrors = beyondDeadlines(), true })
	const mirrors = "  mirrors: [{upstream: shadow}]\n"
	n.apply(nil, ingressEdge("", kafkaSource), webWith(once), resource("Upstream", "shadow", "  protocol: http\n  endpoints: [{address: \""+mirrorHost+"\"}]\n"),
		topicRoute("created", "orders.{event}", kafkaSource, mirrors), topicRoute("state", "state/{device}", "", mirrors))
	defer n.resting()()
	for _, tt := range []struct {
		name string
		a    *ingress.Arrival
		says reply
		// early says that the copy is out before the Upstream has answered, and copies how many there are in the end.
		early  bool
		copies int
		want   ingress.Ending
		means  ingress.Result
	}{
		{"a message that waits for its Upstream", kafkaMessage("1"), reply{err: noConnection()}, false, 0, ingress.Ending{Status: 502, Code: "RZ-UP-001"}, ingress.Held},
		{"an attempt that fails", kafkaMessage("1"), reply{status: http.StatusServiceUnavailable}, false, 1, ingress.Ending{Status: 503, Reached: true}, ingress.Failed},
		{"an attempt that succeeds", kafkaMessage("1"), reply{status: http.StatusOK}, false, 1, ingress.Ending{Status: 200, Reached: true}, ingress.Succeeded},
		{"a message of a device", deviceMessage("state/7", "1"), reply{status: http.StatusOK}, true, 1, ingress.Ending{Status: 200, Reached: true}, ingress.Succeeded},
		{"a message of a device whose Upstream is away", deviceMessage("state/7", "1"), reply{err: noConnection()}, true, 1, ingress.Ending{Status: 502, Code: "RZ-UP-001"}, ingress.Held},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := &answer{tt.says, make(chan struct{})}
			says.Store(a)
			ended := make(chan ingress.Ending, 1)
			go func() { ended <- n.h.Run(t.Context(), tt.a) }()
			<-asked
			copied := func() int {
				n.ups.mu.Lock()
				defer n.ups.mu.Unlock()
				return len(n.ups.got) - 1
			}
			if tt.early {
				waitUntil(t, "the copy", func() bool { return copied() == 1 })
			} else if c := copied(); c != 0 {
				t.Errorf("%d copies are out before the attempt is over, want none", c)
			}
			close(a.goOn)
			wantEnding(t, <-ended, tt.want, tt.means)
			attempts, copies := n.apart()
			if len(attempts) != 1 || len(copies) != tt.copies {
				t.Fatalf("the Upstream got %d requests and the mirror %d, want 1 and %d", len(attempts), len(copies), tt.copies)
			}
			if tt.copies == 1 {
				if a, c := attempts[0], copies[0]; c.method != a.method || c.uri != a.uri || c.body != a.body || fieldsOf(c.header) != fieldsOf(a.header) {
					t.Errorf("the mirror got\n%+v, want what the Upstream got\n%+v", c, a)
				}
			}
		})
	}
}

// TestMessagePhases covers the chain of a Route for messages (docs/architecture/07-multi-protocol.md "Routes of an event
// source"): the Policies of the Gateway and of the Route run in the request Phases and in onLog, and in no response
// Phase, since nobody gets the answer, and those of the Upstream run in every Phase of its leg. An HTTP request has all
// of them, with the same Policies on the same Node.
func TestMessagePhases(t *testing.T) {
	seen := &notes{}
	note := func(who string) func(context.Context, phase.Phase, filter.Exchange) filter.Result {
		return func(_ context.Context, p phase.Phase, _ filter.Exchange) filter.Result {
			seen.add(who + " " + p.String())
			return filter.Next()
		}
	}
	events := false
	n, _ := newIngress(t, plugins{"gateway": note("gateway"), "route": note("route"), "leg": note("leg")}.as(), func(sent) reply {
		if events {
			return reply{status: http.StatusOK, header: http.Header{"Content-Type": {"text/event-stream"}}, body: "data: 1\n\ndata: 2\n\n"}
		}
		return jsonReply("{}")
	})
	const all = "onRequestHeaders, onRequestBody, onRoute, onResponse, onChunk, onLog"
	n.apply(nil, ingressEdge(attached("gateway"), kafkaSource), webWith(attached("leg")),
		pluginPolicy("gateway", all, ""), pluginPolicy("route", all, ""),
		pluginPolicy("leg", "onUpstreamRequest, onUpstreamResponseHeaders, onUpstreamResponseBody, onChunk", ""),
		topicRoute("created", "orders.{event}", kafkaSource, attached("route")), topicRoute("state", "state/{device}", "", attached("route")),
		resource("Route", "site", "  match: {path: {prefix: /}}\n  upstreams: [{name: web}]\n"+attached("route")))
	defer n.resting()()
	request := []string{"gateway onRequestHeaders", "route onRequestHeaders", "gateway onRequestBody", "route onRequestBody", "gateway onRoute", "route onRoute", "leg onUpstreamRequest", "leg onUpstreamResponseHeaders"}
	logs := []string{"gateway onLog", "route onLog"}
	message := func(a *ingress.Arrival) func() {
		return func() {
			wantEnding(t, n.arrives(a), ingress.Ending{Status: 200, Reached: true}, ingress.Succeeded)
		}
	}
	client := func() {
		if res := n.ask("/orders", "{}"); res.Code != http.StatusOK {
			t.Errorf("answered %d %s, want 200", res.Code, res.Body)
		}
	}
	for _, tt := range []struct {
		name   string
		does   func()
		events bool
		// answer is what runs on the answer.
		answer []string
	}{
		{"a message of an event source", message(kafkaMessage("{}", "content-type", "application/json")), false, []string{"leg onUpstreamResponseBody"}},
		{"a message of a device", message(deviceMessage("state/7", "{}")), false, []string{"leg onUpstreamResponseBody"}},
		{"a request", client, false, []string{"leg onUpstreamResponseBody", "route onResponse", "gateway onResponse"}},
		{"a message that an event stream answers", message(kafkaMessage("{}")), true, []string{"leg onUpstreamResponseBody", "leg onChunk", "leg onChunk"}},
	} {
		events = tt.events
		tt.does()
		seen.want(t, tt.name+":", slices.Concat(request, tt.answer, logs)...)
	}
}

// TestDeviceIsKnown covers the identity that the sign-in of a device found, on a Node that serves a Bundle: the Policies
// of its messages have it before the first Phase, such as the rule of authz.cel and the quota of its Consumer, and the
// access record and the span name it. Nothing of it reaches a message of an event source, which has none.
func TestDeviceIsKnown(t *testing.T) {
	n, _ := newIngress(t, nil, func(sent) reply { return reply{status: http.StatusOK} })
	n.apply(nil, ingressEdge("", kafkaSource), webWith(""),
		resource("Consumer", "meters", "  tier: gold\n  credentials: {apiKeys: [{name: a, hash: \"sha256:"+digestOf("a key")+"\"}]}\n  quotas: [{name: messages, unit: requests, limit: 2, window: 24h}]\n"),
		policy("gold", v1alpha1.PolicyTypeAuthzCEL, `{rule: "consumer.name == 'meters' && consumer.tier == 'gold' && auth.method == 'basic' && source.ip == '192.0.2.7'"}`, ""),
		policy("calls", v1alpha1.PolicyTypeQuota, `{consumerQuota: messages}`, ""),
		policy("nobody", v1alpha1.PolicyTypeAuthzCEL, `{rule: "consumer == null && auth == null"}`, ""),
		topicRoute("state", "state/{device}", "", attached("gold", "calls")), topicRoute("created", "orders.{event}", kafkaSource, attached("nobody")))
	known := deviceMessage("state/7", "1")
	known.Device.Identity.Consumer = n.active.Consumers["meters"]
	for i, want := range []ingress.Ending{{Status: 200, Reached: true}, {Status: 200, Reached: true}, {Status: 429, Code: "RZ-RL-003"}} {
		if got := n.arrives(known); got != want {
			t.Errorf("message %d: Run() = %+v, want %+v", i+1, got, want)
		}
		if rec := n.last(); rec.Consumer != "meters" || rec.Tier != "gold" || rec.AuthMethod != string(filter.MethodBasic) {
			t.Errorf("record %d is one of %q of the tier %q by %q, want meters of gold by basic", i+1, rec.Consumer, rec.Tier, rec.AuthMethod)
		}
	}
	other := deviceMessage("state/7", "1")
	other.Device.Identity = &filter.Identity{Method: filter.MethodBasic, Principal: "stranger"}
	if got, want := n.arrives(other), (ingress.Ending{Status: 403, Code: "RZ-AUTH-015"}); got != want {
		t.Errorf("Run() for a device without a Consumer = %+v, want %+v", got, want)
	}
	wantEnding(t, n.arrives(kafkaMessage("1")), ingress.Ending{Status: 200, Reached: true}, ingress.Succeeded)
	if rec := n.last(); rec.Consumer != "" || rec.AuthMethod != "" {
		t.Errorf("the record of a message of an event source is one of %q by %q", rec.Consumer, rec.AuthMethod)
	}
}

// TestAPolicyBindsTheClientIdentifier covers the rule of authz.cel that docs/architecture/07-multi-protocol.md "MQTT
// listeners" gives: the Client Identifier of a device counts only where it is what the sign-in knows, and not where the
// device gives that of another one, or none.
func TestAPolicyBindsTheClientIdentifier(t *testing.T) {
	n, _ := newIngress(t, nil, func(sent) reply { return reply{status: http.StatusOK} })
	n.apply(nil, ingressEdge(""), webWith(""),
		policy("own-name", v1alpha1.PolicyTypeAuthzCEL, `{rule: '"ruralz-client-id" in request.headers && request.headers["ruralz-client-id"] == auth.claims.sub'}`, ""),
		topicRoute("state", "state/{device}", "", attached("own-name")))
	for _, tt := range []struct {
		name, id string
		want     ingress.Ending
	}{
		{"its own", "meter-7", ingress.Ending{Status: 200, Reached: true}},
		{"that of another one", "meter-8", ingress.Ending{Status: 403, Code: "RZ-AUTH-010"}},
		{"none", "", ingress.Ending{Status: 403, Code: "RZ-AUTH-010"}},
	} {
		a := deviceMessage("state/7", "1")
		a.Device.Identity = &filter.Identity{Method: filter.MethodJWT, Claims: celtypes.FromNative(map[string]any{"sub": "meter-7"})}
		a.Device.ClientID = tt.id
		if got := n.arrives(a); got != tt.want {
			t.Errorf("Run() for a device that gives %s = %+v, want %+v", tt.name, got, tt.want)
		}
	}
}

// TestNoSignalShowsAClientIdentifier covers docs/architecture/07-multi-protocol.md "MQTT listeners": the Client
// Identifier of a device reaches its Upstream, and neither /tap nor the access log, a span or the log of the process,
// whose record of a fault has more to say than any other. The event of /tap has the name of the field, as it has those
// of credentials.
func TestNoSignalShowsAClientIdentifier(t *testing.T) {
	const canary = "canary-0f1e2d3c"
	k := newKit(t)
	reached, faulty := "", false
	k.publish(ingressSpec(onTopic("taken", "{all...}", upstreamSays(func(_ context.Context, o *snapshot.Outbound) (int, error) {
		reached = o.X.Header().Get("ruralz-client-id")
		if faulty {
			panic("a fault, of which the log tells")
		}
		return http.StatusOK, nil
	}), meterPort)))
	w := subscribe(t, k)
	a := deviceMessage("state/7", "{}")
	a.Device.ClientID = canary
	wantEnding(t, k.arrives(a), ingress.Ending{Status: 200}, ingress.Succeeded)
	if reached != canary {
		t.Errorf("the Upstream layer gets the Client Identifier %q, want %q", reached, canary)
	}
	<-w.lines
	if line, want := w.String(), `"ruralz-client-id":["`+redact.Marker+`"]`; !strings.Contains(line, want) {
		t.Errorf("the event lacks %s: %s", want, line)
	}
	said := []string{w.String(), fmt.Sprintf("%+v", k.record())}
	faulty = true
	if got, want := k.arrives(a), (ingress.Ending{Status: 500, Code: codeFault}); got != want || len(k.logs.with("")) == 0 {
		t.Errorf("Run() = %+v with %d records in the log, want %+v and a record", got, len(k.logs.with("")), want)
	}
	said = append(said, k.logs.with("")...)
	for _, span := range k.tracer.Spans("") {
		said = append(said, fmt.Sprintf("%s %+v %v %v", span.Name, span.Message, span.Attributes(), span.Events))
	}
	for _, s := range said {
		if strings.Contains(s, canary) {
			t.Errorf("a signal shows the Client Identifier: %s", s)
		}
	}
}
