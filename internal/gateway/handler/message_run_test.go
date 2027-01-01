// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/retire"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The messages of event sources and of devices, each of which the Handler runs as a request
// (docs/architecture/07-multi-protocol.md "A message as a request").

// What a Node of these tests gets its messages from: an event source of each protocol, and a
// listener for devices.
const (
	kafkaSource = "orders"
	natsSource  = "events"
	mqttSource  = "floors"
	meterPort   = "meters"
)

// ingressSpec returns a Node with these three event sources, the listener for devices and one of
// HTTP, which has the Routes.
func ingressSpec(routes ...handlertest.Route) handlertest.Spec {
	return handlertest.Spec{
		Listeners: []*snapshot.Listener{handlertest.HTTPListener(handlertest.ListenerName), handlertest.MQTTListener(meterPort)},
		EventSources: []*snapshot.EventSource{
			{Name: kafkaSource, Protocol: v1alpha1.UpstreamProtocolKafka, Group: "shop"},
			{Name: natsSource, Protocol: v1alpha1.UpstreamProtocolNATS, Group: "shop-events"},
			{Name: mqttSource, Protocol: v1alpha1.UpstreamProtocolMQTT, Group: "shop-floors"},
		},
		Routes: routes,
	}
}

// onTopic returns the Route name for the messages of from whose topic matches topic.
func onTopic(name, topic string, f snapshot.Forwarder, from string, ps ...*snapshot.Policy) handlertest.Route {
	return handlertest.Route{Name: name, Match: &v1alpha1.RouteMatch{Topic: topic}, Listeners: []string{from}, Forward: f, Policies: ps}
}

// headersOf returns the headers that are given as name and value.
func headersOf(pairs []string) []messaging.Header {
	var hs []messaging.Header
	for i := 0; i+1 < len(pairs); i += 2 {
		hs = append(hs, messaging.Header{Name: pairs[i], Value: pairs[i+1]})
	}
	return hs
}

// fits is Arrival.Fits for a message that may run on every snapshot.
func fits(*snapshot.Snapshot) bool { return true }

// kafkaMessage returns the first attempt of the record 41 in partition 3 of the topic
// orders.created, with the headers given as name and value.
func kafkaMessage(value string, headers ...string) *ingress.Arrival {
	return &ingress.Arrival{
		Message: &ingress.Message{
			Topic: "orders.created", Key: []byte("k-7"), Value: []byte(value), Headers: headersOf(headers),
			Time: time.Date(2026, 9, 30, 8, 0, 0, 120_000_000, time.UTC), Position: "orders.created/3/41",
		},
		Listener: kafkaSource, Scheme: "kafka", Attempt: 1, Fits: fits,
	}
}

// deviceMessage returns the message that the device meter-7 publishes to topic.
func deviceMessage(topic, value string, headers ...string) *ingress.Arrival {
	peer := netip.MustParseAddrPort("192.0.2.7:50123")
	return &ingress.Arrival{
		Message:  &ingress.Message{Topic: topic, Value: []byte(value), Headers: headersOf(headers)},
		Listener: meterPort, Scheme: "mqtt", Fits: fits,
		Device: &ingress.Device{
			Source:   filter.Source{IP: peer.Addr(), Port: peer.Port(), Peer: peer},
			Identity: &filter.Identity{Method: filter.MethodBasic, Consumer: &expr.Consumer{Name: "meters", Tier: "gold"}, Principal: "meters"},
			ClientID: "meter-7",
		},
	}
}

// arrives has the Handler run a, and returns how that ended.
func (k *kit) arrives(a *ingress.Arrival) ingress.Ending {
	k.t.Helper()
	return k.h.Run(k.t.Context(), a)
}

// upstreamSays is a Forwarder that returns what f says, a status or an error.
func upstreamSays(f func(ctx context.Context, o *snapshot.Outbound) (int, error)) snapshot.Forwarder {
	return handlertest.ForwardFunc(func(ctx context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		status, err := f(ctx, o)
		if err != nil {
			return nil, err
		}
		return &snapshot.UpstreamResponse{Status: status, Header: http.Header{}, Body: http.NoBody, Upstream: "orders"}, nil
	})
}

// silent checks that no signal of a request is there: no count, record, event or span.
func (k *kit) silent(listener string) {
	k.t.Helper()
	l := k.plan.ListenerHandles(listener)
	if n := len(l.Requests.Events()) + len(l.Gateway.Values()) + len(l.RequestBody.Values()) + len(l.ResponseBody.Values()); n != 0 {
		k.t.Errorf("%d metrics of %s have a value, want none", n, listener)
	}
	if v := l.Active.Value(); v != 0 {
		k.t.Errorf("%d requests of %s are active, want none", v, listener)
	}
	if n := len(k.alog.Records()); n != 0 {
		k.t.Errorf("%d access records, want none", n)
	}
	if s := k.tracer.Spans(""); len(s) != 0 {
		k.t.Errorf("%d spans, the first one %s, want none", len(s), s[0].Name)
	}
	if c := k.node.Responses.Codes(); len(c) != 0 {
		k.t.Errorf("the Node has counted its answers %v, want none", c)
	}
}

// TestMessageAttempt covers the life of an attempt: it pins the snapshot that is current when it
// begins, holds one in-flight unit, and runs the Route up to onLog with every Finish. Nothing is
// held once it is over.
func TestMessageAttempt(t *testing.T) {
	for _, tt := range []struct {
		name string
		a    *ingress.Arrival
		from string
	}{
		{"of an event source", kafkaMessage(`{"n":1}`, "content-type", "application/json"), kafkaSource},
		{"of a device", deviceMessage("orders.created", `{"n":1}`, "content-type", "application/json"), meterPort},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k, seen := newKit(t), &notes{}
			var s *snapshot.Snapshot
			watch := handlertest.Policy("watch", phase.ClassTransform, "", &finisher{f: func(x filter.Exchange) {
				seen.add("finish " + strconv.Itoa(x.Final().Status))
			}}, phase.OnRequestHeaders, phase.OnLog)
			note := handlertest.Policy("note", phase.ClassTransform, "", filterFunc(seen.noting("note")), phase.OnRequestHeaders, phase.OnRequestBody, phase.OnRoute, phase.OnLog)
			rt := onTopic("created", "{topic...}", upstreamSays(func(context.Context, *snapshot.Outbound) (int, error) {
				if p, u := pins(s), k.units.InUse(); p != 1 || u != 1 {
					t.Errorf("the attempt holds %d pins and %d in-flight units, want one of each", p, u)
				}
				seen.add("leg")
				return http.StatusOK, nil
			}), tt.from, note, watch)
			rt.Body = snapshot.BodyNeeds{RequestGate: true}
			s = k.publish(ingressSpec(rt))
			if got, want := k.arrives(tt.a), (ingress.Ending{Status: http.StatusOK}); got != want {
				t.Errorf("Run() = %+v, want %+v", got, want)
			}
			seen.want(t, "of a message", "note onRequestHeaders POST application/json", `note onRequestBody POST application/json {"n":1}`,
				"note onRoute", "leg", "note onLog 200", "finish 200")
			k.idle(s)
			if n := k.clk.Pending(); n != 0 {
				t.Errorf("%d timers are set after the attempt", n)
			}
		})
	}
}

// TestMessageStripe covers the metric stripe of a message, which has no connection to take it from:
// each has the next one of the Node.
func TestMessageStripe(t *testing.T) {
	k := newKit(t, func(o *kitOptions) { o.stripes = 3 })
	var got []emit.Stripe
	k.publish(ingressSpec(onTopic("created", "{topic...}", upstreamSays(func(_ context.Context, o *snapshot.Outbound) (int, error) {
		got = append(got, o.Stripe)
		return http.StatusOK, nil
	}), kafkaSource)))
	for range 4 {
		k.arrives(kafkaMessage("1"))
	}
	if want := []emit.Stripe{0, 1, 2, 0}; !slices.Equal(got, want) {
		t.Errorf("the messages have the stripes %v, want %v", got, want)
	}
}

// TestMessageWithoutSnapshot covers a message that comes before the first snapshot or behind the
// last one: 503 RZ-RT-016, which the Node counts as its own, and nothing else.
func TestMessageWithoutSnapshot(t *testing.T) {
	k := newKit(t)
	a := kafkaMessage("1")
	a.Fits = func(*snapshot.Snapshot) bool { t.Error("Fits is asked without a snapshot"); return true }
	if got, want := k.arrives(a), (ingress.Ending{Status: 503, Code: codeDrain}); got != want || got.Result() != ingress.Failed {
		t.Errorf("Run() = %+v, want %+v", got, want)
	}
	if c := k.node.Responses.Codes(); !slices.Equal(c, []string{codeDrain}) {
		t.Errorf("the Node has counted %v, want its 503", c)
	}
	if n := len(k.alog.Records()); n != 0 || k.units.InUse() != 0 {
		t.Errorf("%d records and %d in-flight units, want none", n, k.units.InUse())
	}
}

// TestMessageAfterDrainDeadline covers a message that comes past the Drain deadline: it ends as it
// pins, as a request of HTTP does, without any work, whatever the snapshot is and however full the
// Node, and a source repeats it elsewhere.
func TestMessageAfterDrainDeadline(t *testing.T) {
	k := newKit(t, func(o *kitOptions) { o.units = 1 })
	s := k.publish(ingressSpec(onTopic("created", "{topic...}", upstreamSays(func(context.Context, *snapshot.Outbound) (int, error) {
		t.Error("the message reached an Upstream")
		return http.StatusOK, nil
	}), kafkaSource)))
	k.ended(t.Context())
	if !k.units.TryAcquire(1) {
		t.Fatal("no in-flight unit")
	}
	a := kafkaMessage("1")
	a.Fits = func(*snapshot.Snapshot) bool { t.Error("Fits is asked past the Drain deadline"); return false }
	if got, want := k.arrives(a), (ingress.Ending{Status: 503, Code: codeDrain}); got != want || got.Result() != ingress.Failed {
		t.Errorf("Run() = %+v, want %+v", got, want)
	}
	if rec := k.record(); rec.Status != 503 || rec.Code != codeDrain || rec.Listener != kafkaSource || rec.Protocol != "kafka" || rec.MessagePosition != a.Position {
		t.Errorf("record = %+v, want the 503 of the message", rec)
	}
	if n := k.units.InUse(); n != 1 {
		t.Errorf("%d in-flight units are in use, want the one of the test", n)
	}
	if p := pins(s); p != 0 {
		t.Errorf("%d pins are left", p)
	}
}

// TestMessageSuperseded covers Arrival.Fits, which Run asks about the snapshot that it has pinned
// before anything else, a free in-flight unit included: a message that does not fit has not run,
// and no signal knows of it.
func TestMessageSuperseded(t *testing.T) {
	for _, tt := range []struct {
		name string
		a    *ingress.Arrival
	}{{"of an event source", kafkaMessage("1")}, {"of a device", deviceMessage("orders.created", "1")}} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t, func(o *kitOptions) { o.units = 1 })
			s := k.publish(ingressSpec(onTopic("created", "{topic...}", upstreamSays(func(context.Context, *snapshot.Outbound) (int, error) {
				t.Error("the message reached an Upstream")
				return http.StatusOK, nil
			}), tt.a.Listener)))
			if !k.units.TryAcquire(1) {
				t.Fatal("no in-flight unit")
			}
			tt.a.Fits = func(of *snapshot.Snapshot) bool {
				if of != s || pins(s) != 1 {
					t.Errorf("Fits is asked about a snapshot with %d pins, want the one of the attempt", pins(of))
				}
				return false
			}
			if got, want := k.arrives(tt.a), (ingress.Ending{Superseded: true}); got != want || got.Result() != ingress.Superseded {
				t.Errorf("Run() = %+v, want %+v", got, want)
			}
			k.silent(tt.a.Listener)
			k.units.Release(1)
			k.idle(s)
		})
	}
}

// TestMessageWithoutRoom covers a message that finds the ceiling of in-flight units full: 503
// RZ-RT-005 without waiting. It is a hold of a message of an event source, which counts nowhere, and
// for a device it counts as the same does for a request of HTTP.
func TestMessageWithoutRoom(t *testing.T) {
	type counts struct {
		listener  []handlertest.ListenerRequest
		node      []string
		unmatched []int
		records   int
	}
	// full returns what a Node without a free unit counts at listener while do runs.
	full := func(t *testing.T, listener string, do func(k *kit)) counts {
		k := newKit(t, func(o *kitOptions) { o.units = 1 })
		k.conn.MetricsV = k.plan.Listener(handlertest.ListenerName)
		s := k.publish(ingressSpec(onTopic("created", "{topic...}", ok(), kafkaSource), onTopic("state", "{topic...}", ok(), meterPort)))
		if !k.units.TryAcquire(1) {
			t.Fatal("no in-flight unit")
		}
		do(k)
		if p, u := pins(s), k.units.InUse(); p != 0 || u != 1 {
			t.Errorf("%d pins and %d units are in use, want the unit of the test alone", p, u)
		}
		return counts{k.plan.ListenerHandles(listener).Requests.Events(), k.node.Responses.Codes(), k.plan.RouteHandles(unmatchedRoute).Requests.Statuses(), len(k.alog.Records())}
	}
	refused := func(a *ingress.Arrival, want ingress.Result) func(*kit) {
		return func(k *kit) {
			got := k.arrives(a)
			if got != (ingress.Ending{Status: 503, Code: codeFull}) || a.Device == nil && got.Result() != want {
				t.Errorf("Run() = %+v, want 503 %s", got, codeFull)
			}
		}
	}
	if got := full(t, kafkaSource, refused(kafkaMessage("1"), ingress.Held)); len(got.listener)+len(got.node)+len(got.unmatched)+got.records != 0 {
		t.Errorf("a message of an event source that finds no room counts as %+v, want nothing", got)
	}
	got := full(t, meterPort, refused(deviceMessage("state", "1"), 0))
	want := full(t, handlertest.ListenerName, func(k *kit) { wantProblem(t, k.get("/"), 503, codeFull) })
	if len(want.listener) != 1 || len(got.listener) != 1 || got.listener[0].Protocol != emit.ProtoMQTT {
		t.Fatalf("a message of a device counts as %+v, and a request as %+v", got, want)
	}
	got.listener[0].Protocol = want.listener[0].Protocol
	if !reflect.DeepEqual(got, want) || len(got.unmatched) != 1 {
		t.Errorf("a message of a device counts as %+v, want %+v as a request", got, want)
	}
}

// TestMessageEndedByTheNode covers an attempt that the ending protocol ends: its answer is the one
// for the end, whatever the leg says, and what the message met so far does not matter.
func TestMessageEndedByTheNode(t *testing.T) {
	k := newKit(t)
	s := k.publish(ingressSpec(onTopic("created", "{topic...}", upstreamSays(func(ctx context.Context, o *snapshot.Outbound) (int, error) {
		o.Taken.Store(true)
		k.ended(ctx)
		<-ctx.Done()
		return 0, errcode.Wrap("RZ-UP-004", ctx.Err())
	}), kafkaSource)))
	if got, want := k.arrives(kafkaMessage("1")), (ingress.Ending{Status: 503, Code: codeDrain, Reached: true}); got != want || got.Result() != ingress.Failed {
		t.Errorf("Run() = %+v, want %+v", got, want)
	}
	if rec := k.record(); rec.Code != codeDrain || rec.Status != 503 {
		t.Errorf("record = %d %s, want 503 %s", rec.Status, rec.Code, codeDrain)
	}
	k.idle(s)
}

// TestMessageOnARetiredSnapshot covers Hot Reloads in the middle of attempts: each attempt goes on
// with the snapshot that it began on, and a new one runs on the newest. The Node keeps two retired
// snapshots, so the attempt on the oldest of three ends with RZ-RT-014 once its grace period is over.
func TestMessageOnARetiredSnapshot(t *testing.T) {
	k := newKit(t)
	ctx, cancel := context.WithCancel(t.Context())
	stop := make(chan error, 1)
	go func() { stop <- k.holder.Run(ctx) }()
	const kept = retire.DefaultK + 1
	release := make(chan struct{})
	ends := make([]chan ingress.Ending, kept)
	for i := range ends {
		entered := make(chan struct{})
		rt := onTopic("created", "{topic...}", upstreamSays(func(ctx context.Context, _ *snapshot.Outbound) (int, error) {
			close(entered)
			select {
			case <-ctx.Done():
				return 0, errcode.Wrap("RZ-UP-004", ctx.Err())
			case <-release:
				return http.StatusAccepted, nil
			}
		}), kafkaSource)
		rt.Timeout = time.Hour
		k.publish(ingressSpec(rt))
		ends[i] = make(chan ingress.Ending, 1)
		go func() { ends[i] <- k.arrives(kafkaMessage("1")) }()
		<-entered
	}
	k.publish(ingressSpec(onTopic("created", "{topic...}", ok(), kafkaSource)))
	if got, want := k.arrives(kafkaMessage("2")), (ingress.Ending{Status: http.StatusOK}); got != want {
		t.Errorf("Run() on the newest snapshot = %+v, want %+v", got, want)
	}
	k.clk.Advance(retire.DefaultGrace)
	if got, want := <-ends[0], (ingress.Ending{Status: 503, Code: codeGrace}); got != want || got.Result() != ingress.Failed {
		t.Errorf("Run() on the oldest snapshot = %+v, want %+v", got, want)
	}
	close(release)
	for i, end := range ends[1:] {
		if got, want := <-end, (ingress.Ending{Status: http.StatusAccepted}); got != want {
			t.Errorf("Run() on the retired snapshot %d = %+v, want %+v", i+1, got, want)
		}
	}
	cancel()
	if err := <-stop; err != nil {
		t.Errorf("the retirer: %v", err)
	}
}

// TestMessageRouteTimeout covers the Route timeout, which holds as for a client's request: it counts
// from the start of the attempt and cuts the leg off, which the code of that says.
func TestMessageRouteTimeout(t *testing.T) {
	k := newKit(t)
	entered := make(chan struct{})
	rt := onTopic("slow", "{topic...}", upstreamSays(func(ctx context.Context, o *snapshot.Outbound) (int, error) {
		if want := epoch().Add(2 * time.Second); !o.Deadline.Equal(want) {
			t.Errorf("the deadline of the leg is %v, want %v", o.Deadline, want)
		}
		o.Taken.Store(true)
		close(entered)
		<-ctx.Done()
		if c := context.Cause(ctx); !errors.Is(c, context.DeadlineExceeded) {
			t.Errorf("the leg ends by %v", c)
		}
		return 0, errcode.Wrap("RZ-UP-003", context.Cause(ctx))
	}), kafkaSource)
	rt.Timeout = 2 * time.Second
	s := k.publish(ingressSpec(rt))
	end := make(chan ingress.Ending, 1)
	go func() { end <- k.arrives(kafkaMessage("1")) }()
	<-entered
	k.clk.Advance(2 * time.Second)
	if got, want := <-end, (ingress.Ending{Status: 504, Code: "RZ-UP-003", Reached: true}); got != want || got.Result() != ingress.Failed {
		t.Errorf("Run() = %+v, want %+v", got, want)
	}
	k.idle(s)
}

// TestMessageOfAGoneCaller covers an attempt whose context ends: it has no status and no code, what
// the Node itself says by then included, and is over once the leg is. An Upstream that has answered
// has the last word all the same.
func TestMessageOfAGoneCaller(t *testing.T) {
	for _, tt := range []struct {
		name string
		// leg is what the leg returns once the context has ended.
		leg  func(ctx context.Context) (int, error)
		ps   []*snapshot.Policy
		want ingress.Ending
	}{
		{name: "the leg fails", leg: func(ctx context.Context) (int, error) { return 0, errcode.Wrap("RZ-UP-003", ctx.Err()) }},
		{name: "the leg has an answer", leg: func(context.Context) (int, error) { return http.StatusNoContent, nil }, want: ingress.Ending{Status: http.StatusNoContent}},
		{
			name: "a Policy denies", leg: func(context.Context) (int, error) { return 0, errors.New("unreachable") },
			ps: []*snapshot.Policy{handlertest.Policy("deny", phase.ClassAuthz, v1alpha1.PolicyTypeAuthzCEL, filterFunc(func(context.Context, phase.Phase, filter.Exchange) filter.Result {
				return filter.Deny(http.StatusForbidden, "RZ-AUTH-010", nil)
			}), phase.OnRequestHeaders)},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			ctx, cancel := context.WithCancel(t.Context())
			if tt.ps != nil {
				cancel()
			}
			s := k.publish(ingressSpec(onTopic("created", "{topic...}", upstreamSays(func(c context.Context, _ *snapshot.Outbound) (int, error) {
				cancel()
				<-c.Done()
				return tt.leg(c)
			}), kafkaSource, tt.ps...)))
			if got := k.h.Run(ctx, kafkaMessage("1")); got != tt.want {
				t.Errorf("Run() = %+v, want %+v", got, tt.want)
			}
			if rec := k.record(); rec.Status != tt.want.Status || rec.Code != "" {
				t.Errorf("record = %d %q, want %d without a code", rec.Status, rec.Code, tt.want.Status)
			}
			k.idle(s)
		})
	}
}

// TestMessageFault covers a fault in the middle of an attempt: it stays there, is logged, and the
// attempt is one that the Node lost, RZ-RT-025, which its signals say too.
func TestMessageFault(t *testing.T) {
	k := newKit(t)
	s := k.publish(ingressSpec(onTopic("created", "{topic...}", upstreamSays(func(context.Context, *snapshot.Outbound) (int, error) { panic("boom") }), kafkaSource)))
	if got, want := k.arrives(kafkaMessage("1")), (ingress.Ending{Status: 500, Code: codeFault}); got != want || got.Result() != ingress.Failed {
		t.Errorf("Run() = %+v, want %+v", got, want)
	}
	if !k.logs.has("ERROR request handling panic recovered") {
		t.Errorf("logs = %v, want the panic at error", k.logs.recs)
	}
	if n := k.plan.RouteHandles("created").Requests.Statuses(); !slices.Equal(n, []int{500}) {
		t.Errorf("the Route has counted %v, want [500]", n)
	}
	if got := k.plan.ListenerHandles(kafkaSource).Requests.Events(); !slices.Equal(got, []handlertest.ListenerRequest{{Protocol: emit.ProtoKafka, Status: 500, Origin: emit.OriginNode}}) {
		t.Errorf("the event source has counted %+v", got)
	}
	if spans := k.tracer.Spans("message"); len(spans) != 1 || !spans[0].Ended || spans[0].Code != codeFault {
		t.Errorf("spans = %+v, want one that ended with %s", spans, codeFault)
	}
	k.idle(s)
}

// TestMessagesShareNothing checks that an attempt of a message leaves nothing in the pooled parts for
// the request of a client behind it, and the other way round.
func TestMessagesShareNothing(t *testing.T) {
	k := newKit(t)
	s := k.publish(ingressSpec(onTopic("created", "{topic...}", ok(), kafkaSource), onTopic("state", "{topic...}", ok(), meterPort), route("site", ok())))
	get := func(name string) {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://api.example/", nil)
		if res := k.do(r); res.Code != http.StatusOK || res.Body.String() != "hello" {
			t.Errorf("%s is answered with %d %q, want 200 hello", name, res.Code, res.Body)
		}
		if rec := k.alog.Records(); rec[len(rec)-1].MessagePosition != "" || rec[len(rec)-1].MessageAttempt != 0 || rec[len(rec)-1].ResponseBytes != 5 {
			t.Errorf("record of %s = %+v", name, rec[len(rec)-1])
		}
	}
	for range 3 {
		get("a request")
		for _, a := range []*ingress.Arrival{kafkaMessage("1"), deviceMessage("state", "1")} {
			if got, want := k.arrives(a), (ingress.Ending{Status: http.StatusOK}); got != want {
				t.Errorf("Run() = %+v, want %+v", got, want)
			}
		}
		get("a request behind a message")
	}
	k.idle(s)
}

// TestMessagesAtOnce runs messages of both kinds while Revisions change, and then past a Drain
// deadline: each ends once, in a way that the document knows, and nothing is held after them.
func TestMessagesAtOnce(t *testing.T) {
	k := newKit(t, func(o *kitOptions) { o.units, o.stripes = 6, 4 })
	ctx, cancel := context.WithCancel(t.Context())
	stop := make(chan error, 1)
	go func() { stop <- k.holder.Run(ctx) }()
	var legs atomic.Int64
	spec := func() handlertest.Spec {
		f := upstreamSays(func(ctx context.Context, o *snapshot.Outbound) (int, error) {
			o.Taken.Store(true)
			switch legs.Add(1) % 4 {
			case 0:
				return 0, errUpstream("RZ-UP-004")
			case 1:
				return http.StatusServiceUnavailable, ctx.Err()
			default:
				return http.StatusOK, nil
			}
		})
		return ingressSpec(onTopic("created", "{topic...}", f, kafkaSource), onTopic("state", "{topic...}", f, meterPort), route("site", f))
	}
	k.publish(spec())
	const workers, each = 8, 60
	var (
		all     sync.WaitGroup
		results [6]atomic.Int64
	)
	for w := range workers {
		all.Go(func() {
			for i := range each {
				a := kafkaMessage("1")
				switch w % 4 {
				case 2:
					a = deviceMessage("state", "1")
				case 3:
					k.get("/")
					continue
				}
				// Every eighth does not fit.
				a.Fits = func(*snapshot.Snapshot) bool { return i%8 != 0 }
				end := k.h.Run(t.Context(), a)
				results[end.Result()].Add(1)
			}
		})
	}
	for range 20 {
		if err := k.holder.WaitActivate(t.Context()); err != nil {
			t.Errorf("WaitActivate: %v", err)
			break
		}
		k.publish(spec())
	}
	k.ended(t.Context())
	all.Wait()
	sum := int64(0)
	for r := range results {
		sum += results[r].Load()
	}
	if want := int64(workers * each * 3 / 4); sum != want || results[ingress.Poison].Load() != 0 || results[0].Load() != 0 {
		t.Errorf("%d attempts ended, want %d, with no poison among them: %v", sum, want, &results)
	}
	if got, want := k.arrives(kafkaMessage("1")), (ingress.Ending{Status: 503, Code: codeDrain}); got != want {
		t.Errorf("Run() past the Drain deadline = %+v, want %+v", got, want)
	}
	k.idle(k.holder.Active())
	cancel()
	if err := <-stop; err != nil {
		t.Errorf("the retirer: %v", err)
	}
}
