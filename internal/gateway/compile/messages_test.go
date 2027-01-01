// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// ingressSpec is the spec of a Gateway with a listener of HTTP, two of MQTT whose
// devices the Policy jwt signs in, and an event source at each kind of broker.
const ingressSpec = `  listeners:
    - {name: web, protocol: http, port: 8080}
    - {name: meters, protocol: mqtt, port: 1883, mqtt: {authentication: jwt}}
    - {name: cars, protocol: mqtt, port: 1884, mqtt: {authentication: jwt}}
  eventSources:
    - {name: orders, upstream: kafka, topics: [orders.created], group: shop}
    - {name: events, upstream: nats, topics: ["events.>"], group: shop-events, stream: EVENTS}
    - {name: bridge, upstream: mqtt, topics: ["floors/#"], group: shop-floors}
`

// topicDoc returns the Route name to the Upstream web whose match.topic is topic, with the
// spec lines extra.
func topicDoc(name, topic, extra string) string {
	return doc("Route", name, "  match: {topic: \""+topic+"\"}\n  upstreams: [{name: web}]\n"+extra)
}

// ingressDocs returns the Gateway of ingressSpec with the spec lines extra, its Upstreams
// and Policies, and routes, beside a Route for each event source that none of them names.
func ingressDocs(extra string, routes ...string) []string {
	docs := []string{
		doc("Gateway", "edge", ingressSpec+extra),
		upstreamDoc("web", "127.0.0.1:9001", ""),
		policyDoc("jwt", "auth.jwt", `{"issuers":[{"issuer":"https://id.example","jwksUrl":"https://id.example/jwks","audiences":["shop"]}]}`, ""),
	}
	for _, name := range []string{"kafka", "nats", "mqtt"} {
		docs = append(docs, doc("Upstream", name, "  protocol: "+name+"\n  endpoints: [{address: \"127.0.0.1:9092\"}]\n"))
	}
	docs = append(docs, routes...)
	for _, name := range []string{"orders", "events", "bridge"} {
		named := slices.ContainsFunc(routes, func(rt string) bool {
			_, sources, _ := strings.Cut(rt, "eventSources: [")
			sources, _, _ = strings.Cut(sources, "]")
			return slices.Contains(strings.Split(sources, ", "), name)
		})
		if !named {
			docs = append(docs, topicDoc("rest-of-"+name, "{all...}", "  eventSources: ["+name+"]\n"))
		}
	}
	return docs
}

// matchTopic returns the name of the Route that the Router of the listener or event source
// name matches for a message of topic, whose levels sep separates, and the names it takes
// out of the topic; "" for none.
func matchTopic(t *testing.T, s *snapshot.Snapshot, name, topic string, sep byte) (route string, params []expr.Param) {
	t.Helper()
	path, err := routematch.TopicPath(topic, sep)
	if err != nil {
		t.Fatal(err)
	}
	r := s.Routers[name]
	if r == nil {
		t.Fatalf("no Router for %s", name)
	}
	req := &expr.Request{Method: http.MethodPost, Scheme: "kafka", Path: path, Header: http.Header{}}
	res := r.Match(&snapshot.MatchRequest{Path: path, Method: http.MethodPost, Header: http.Header{}, Vars: &expr.Vars{Request: req, Now: t0}}, nil)
	if res.Err != nil {
		t.Fatalf("Match: %v", res.Err)
	}
	if res.Route < 0 {
		return "", nil
	}
	return s.Routes[res.Route].Name, res.Params
}

// TestMessageRouters covers the Routers of messages: one for each event source and each
// MQTT listener, under its name, over the levels of its protocol. A Route binds what it
// names, and without a name every listener of its kind: a Route with match.topic the MQTT
// listeners and no event source, and every other Route the rest.
func TestMessageRouters(t *testing.T) {
	h := brokerHarness(t, openFor(messagingtest.NewBroker().Open))
	s := h.mustCompile(h.validate(ingressDocs("",
		routeDoc("site", "/", "web", ""),
		routeDoc("shop", "/shop", "web", "  listeners: [web]\n"),
		topicDoc("every-device", "state/{device}", ""),
		topicDoc("one-listener", "state/{device}/door", "  listeners: [cars]\n"),
		topicDoc("created", "orders.{event}", "  eventSources: [orders]\n"),
		topicDoc("both", "{all...}", "  eventSources: [orders, events]\n"),
		topicDoc("floors", "floors/{floor}/{rest...}", "  eventSources: [bridge]\n"),
	)...), nil).Snapshot

	for name, want := range map[string][]string{
		"site": {"web"}, "shop": {"web"}, "every-device": {"cars", "meters"}, "one-listener": {"cars"},
		"created": {"orders"}, "both": {"events", "orders"}, "floors": {"bridge"},
	} {
		if got := routeOf(t, s, name).Listeners; !slices.Equal(got, want) {
			t.Errorf("Route %s takes its requests from %v, want %v", name, got, want)
		}
	}
	if got, want := slices.Sorted(maps.Keys(s.Routers)), []string{"bridge", "cars", "events", "meters", "orders", "web"}; !slices.Equal(got, want) {
		t.Fatalf("Routers of %v, want those of %v", got, want)
	}
	if got := match(t, s, "web", http.MethodPost, "/state/7"); got != "site" {
		t.Errorf("a request of the listener web matches %q, want site", got)
	}
	for _, tt := range []struct {
		at, topic string
		sep       byte
		want      string
		params    []expr.Param
	}{
		{"meters", "state/7", '/', "every-device", []expr.Param{{Name: "device", Value: "7", Raw: "7"}}},
		{"meters", "state/7/door", '/', "", nil},
		{"cars", "state/7/door", '/', "one-listener", []expr.Param{{Name: "device", Value: "7", Raw: "7"}}},
		{"cars", "floors/1/2", '/', "", nil},
		{"orders", "orders.created", '.', "created", []expr.Param{{Name: "event", Value: "created", Raw: "created"}}},
		{"orders", "refunds.created", '.', "both", []expr.Param{{Name: "all", Value: "refunds.created", Raw: "refunds.created"}}},
		{"events", "orders.created", '.', "both", []expr.Param{{Name: "all", Value: "orders.created", Raw: "orders.created"}}},
		{"bridge", "floors/1/door/open", '/', "floors", []expr.Param{{Name: "floor", Value: "1", Raw: "1"}, {Name: "rest", Value: "door/open", Raw: "door/open"}}},
		{"bridge", "floors/1", '/', "", nil},
	} {
		if got, params := matchTopic(t, s, tt.at, tt.topic, tt.sep); got != tt.want || !slices.Equal(params, tt.params) {
			t.Errorf("%s: the topic %s matches %q with %v, want %q with %v", tt.at, tt.topic, got, params, tt.want, tt.params)
		}
	}
}

// TestMessageRouterRefusals covers a Router that the Router package refuses, such as that
// of two Routes with the same levels, which validation refuses first: a finding at the
// event source or the listener.
func TestMessageRouterRefusals(t *testing.T) {
	h := brokerHarness(t, openFor(messagingtest.NewBroker().Open))
	res := h.validate(ingressDocs("",
		topicDoc("a", "orders.created", "  eventSources: [orders]\n"), topicDoc("b", "orders.changed", "  eventSources: [orders]\n"),
		topicDoc("c", "state/{device}", "  listeners: [cars]\n"), topicDoc("d", "state/open", "  listeners: [cars]\n"),
	)...)
	for from, to := range map[string]string{"a": "b", "c": "d"} {
		x, _ := res.Validated.Bundle.Route(from)
		y, _ := res.Validated.Bundle.Route(to)
		y.Spec.Match = x.Spec.Match
	}
	got := h.rejects(res)
	if len(got) != 2 || !strings.Contains(got[0], `error RZ-CFG-023 Gateway/edge spec.listeners[name=cars]: router: routes "c" and "d" have identical match criteria`) ||
		!strings.Contains(got[1], `error RZ-CFG-023 Gateway/edge spec.eventSources[name=orders]: router: routes "a" and "b" have identical match criteria`) {
		t.Errorf("findings\n%s\nwant one at the listener and one at the event source", strings.Join(got, "\n"))
	}
}

// TestEventSources covers what the snapshot knows of an event source, and the label sets
// that it and the MQTT listeners ask for: those of their one protocol, with connections
// for the listeners alone.
func TestEventSources(t *testing.T) {
	h := brokerHarness(t, openFor(messagingtest.NewBroker().Open))
	s := h.mustCompile(h.validate(ingressDocs("", topicDoc("any", "{all...}", "  eventSources: [orders, events]\n"), topicDoc("floors", "{all...}", "  eventSources: [bridge]\n"),
		topicDoc("devices", "{all...}", ""))...), nil).Snapshot
	type source struct {
		name, group string
		protocol    v1alpha1.UpstreamProtocol
	}
	var got []source
	for _, name := range slices.Sorted(maps.Keys(s.EventSources)) {
		src := s.EventSources[name]
		got = append(got, source{src.Name, src.Group, src.Protocol})
		if name != src.Name || src.Requests != s.Metrics.Listener(name) || src.Requests.Requests == nil {
			t.Errorf("the event source %s has not the handles of its name", name)
		}
	}
	if want := []source{{"bridge", "shop-floors", "mqtt"}, {"events", "shop-events", "nats"}, {"orders", "shop", "kafka"}}; !slices.Equal(got, want) {
		t.Errorf("EventSources = %v, want %v", got, want)
	}
	shape := h.meter.lastShape(t)
	if got, want := shape.Listeners, []string{"cars", "meters", "web", "bridge", "events", "orders"}; !slices.Equal(got, want) {
		t.Errorf("Shape.Listeners = %v, want %v", got, want)
	}
	if got, want := shape.DeviceListeners, []string{"cars", "meters"}; !slices.Equal(got, want) {
		t.Errorf("Shape.DeviceListeners = %v, want %v", got, want)
	}
	if got, want := shape.EventSources, []emit.EventSourceShape{{Name: "bridge", Protocol: emit.ProtoMQTT}, {Name: "events", Protocol: emit.ProtoNATS}, {Name: "orders", Protocol: emit.ProtoKafka}}; !slices.Equal(got, want) {
		t.Errorf("Shape.EventSources = %v, want %v", got, want)
	}
}

// TestMessageChain covers the compiled chain of a Route for messages: what no message runs
// is not in it. The Policy that signs in the devices of every listener of the Route is
// gone, and so is the response Phase of one that has others, which keeps them; the chain of
// an HTTP Route on the same Gateway has both.
func TestMessageChain(t *testing.T) {
	h := brokerHarness(t, openFor(messagingtest.NewBroker().Open))
	s := h.mustCompile(h.validate(ingressDocs("  policies: [{name: jwt}, {name: hdr}]\n",
		routeDoc("site", "/", "web", ""), topicDoc("devices", "{all...}", ""),
		topicDoc("orders", "{all...}", "  eventSources: [orders, events]\n  excludePolicies: [{name: jwt}]\n"),
		topicDoc("bridge", "{all...}", "  eventSources: [bridge]\n  excludePolicies: [{name: jwt}]\n"),
		policyDoc("hdr", "headers", `{"request":{"set":[{"name":"x-a","value":"1"}]},"response":{"set":[{"name":"x-b","value":"1"}]}}`, ""),
	)...), nil).Snapshot
	site, devices := routeOf(t, s, "site"), routeOf(t, s, "devices")
	if got := names(site.Chain.Policies); !slices.Equal(got, []string{"jwt", "hdr"}) || site.Chain.AuthPolicies != 1 || len(site.Chain.Client[phase.OnResponse]) != 1 {
		t.Fatalf("the HTTP Route runs %v with %d auth Policies and %d at the response", got, site.Chain.AuthPolicies, len(site.Chain.Client[phase.OnResponse]))
	}
	if got := names(devices.Chain.Policies); !slices.Equal(got, []string{"hdr"}) || devices.Chain.AuthPolicies != 0 {
		t.Errorf("the Route for messages runs %v with %d auth Policies, want hdr alone", got, devices.Chain.AuthPolicies)
	}
	if got := names(devices.Chain.Client[phase.OnRequestHeaders]); !slices.Equal(got, []string{"hdr"}) {
		t.Errorf("onRequestHeaders runs %v, want hdr", got)
	}
	if n := len(devices.Chain.Client[phase.OnResponse]); n != 0 {
		t.Errorf("%d Policies run at the response to a message", n)
	}
	if devices.Timeout != 15*time.Second || devices.Body != (snapshot.BodyNeeds{}) {
		t.Errorf("the Route for messages has the timeout %v and the body needs %+v, want 15s and none", devices.Timeout, devices.Body)
	}
}

// TestMessagesInvalidateNothing covers a Route for messages beside a cache Route: it
// shares no URI with one, since no request comes to both, so a message makes no stored
// response old.
func TestMessagesInvalidateNothing(t *testing.T) {
	h := brokerHarness(t, openFor(messagingtest.NewBroker().Open))
	s := h.mustCompile(h.validate(ingressDocs("",
		routeDoc("site", "/", "web", attach("store")), routeDoc("writer", "/orders", "web", ""),
		topicDoc("devices", "{all...}", ""), topicDoc("orders", "{all...}", "  eventSources: [orders]\n"),
		policyDoc("store", "cache", cacheConfig, ""),
	)...), nil).Snapshot
	if got := names(entries(routeOf(t, s, "writer"))); !slices.Equal(got, []string{"store"}) {
		t.Fatalf("the HTTP Route beside the cache Route invalidates %v, want store", got)
	}
	for _, name := range []string{"devices", "orders"} {
		if got := names(routeOf(t, s, name).Chain.Policies); len(got) != 0 {
			t.Errorf("the Route %s for messages has the Policies %v, want none", name, got)
		}
	}
}
