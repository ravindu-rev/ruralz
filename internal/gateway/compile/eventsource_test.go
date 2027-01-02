// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/discovery/discoverytest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// sourceDocs returns a Gateway with the event sources of the lines sources, the Upstreams
// that they name there, each of a broker with the topic letters, and a Route that takes
// the messages of every one of names.
func sourceDocs(sources string, names ...string) []string {
	return []string{
		doc("Gateway", "edge", "  listeners: [{name: web, protocol: http, port: 8080}]\n  eventSources:\n"+sources),
		upstreamDoc("web", "127.0.0.1:9001", ""),
		brokerDoc("kafka", "kafka", "    topic: letters\n", ""), brokerDoc("nats", "nats", "    topic: letters\n", ""), brokerDoc("mqtt", "mqtt", "    topic: letters\n", ""),
		topicDoc("all", "{all...}", "  eventSources: ["+strings.Join(names, ", ")+"]\n"),
	}
}

// TestFieldsOfEventSources covers what the consumers of an event source get from the
// snapshot: the fields of the source with their defaults, which differ between the
// protocols, and its own handles (docs/architecture/07-multi-protocol.md "Topic ingress").
func TestFieldsOfEventSources(t *testing.T) {
	const pause, skip, letter = v1alpha1.EventPoisonActionPause, v1alpha1.EventPoisonActionSkip, v1alpha1.EventPoisonActionDeadLetter
	h := brokerHarness(t, openFor(messagingtest.NewBroker().Open))
	s := h.mustCompile(h.validate(append(sourceDocs(`    - {name: kafka-plain, upstream: kafka, topics: [refunds, orders], group: shop}
    - {name: kafka-all, upstream: kafka, topics: [stock], group: shop, start: earliest, maxFetchBytes: 65536, attempts: 2, onPoison: {action: dead-letter, upstream: nats}}
    - {name: nats-plain, upstream: nats, topics: ["orders.>"], group: shop, stream: ORDERS}
    - {name: nats-all, upstream: nats, topics: [stock.b, stock.a], group: shop-stock, stream: STOCK, start: earliest, maxInFlight: 7, onPoison: {action: skip}}
    - {name: mqtt-plain, upstream: mqtt, topics: ["floors/#"], group: shop}
    - {name: mqtt-all, upstream: mqtt, topics: [doors/b, doors/a], group: shop, maxInFlight: 9, attempts: 100, onPoison: {action: pause}}
`, "kafka-plain", "kafka-all", "nats-plain", "nats-all"), topicDoc("devices", "{all...}", "  eventSources: [mqtt-plain, mqtt-all]\n"))...), nil).Snapshot

	const latest, earliest = v1alpha1.EventStartLatest, v1alpha1.EventStartEarliest
	want := map[string]snapshot.EventSource{
		"kafka-plain": {Upstream: "kafka", Protocol: "kafka", Topics: []string{"orders", "refunds"}, Group: "shop", Start: latest, MaxFetchBytes: 16 << 20, Attempts: 5, OnPoison: pause},
		"kafka-all":   {Upstream: "kafka", Protocol: "kafka", Topics: []string{"stock"}, Group: "shop", Start: earliest, MaxFetchBytes: 64 << 10, Attempts: 2, OnPoison: letter, DeadLetters: "nats"},
		"nats-plain":  {Upstream: "nats", Protocol: "nats", Topics: []string{"orders.>"}, Group: "shop", Stream: "ORDERS", Start: latest, MaxInFlight: 1, Attempts: 5, OnPoison: pause},
		"nats-all":    {Upstream: "nats", Protocol: "nats", Topics: []string{"stock.a", "stock.b"}, Group: "shop-stock", Stream: "STOCK", Start: earliest, MaxInFlight: 7, Attempts: 5, OnPoison: skip},
		"mqtt-plain":  {Upstream: "mqtt", Protocol: "mqtt", Topics: []string{"floors/#"}, Group: "shop", MaxInFlight: 1, Attempts: 5, OnPoison: pause},
		"mqtt-all":    {Upstream: "mqtt", Protocol: "mqtt", Topics: []string{"doors/a", "doors/b"}, Group: "shop", MaxInFlight: 9, Attempts: 100, OnPoison: pause},
	}
	if got, names := slices.Sorted(maps.Keys(s.EventSources)), slices.Sorted(maps.Keys(want)); !slices.Equal(got, names) {
		t.Fatalf("EventSources = %v, want %v", got, names)
	}
	for name, w := range want {
		got := s.EventSources[name]
		if got.Name != name || got.Upstream != w.Upstream || got.Protocol != w.Protocol || !slices.Equal(got.Topics, w.Topics) || got.Group != w.Group || got.Stream != w.Stream || got.Start != w.Start ||
			got.MaxInFlight != w.MaxInFlight || got.MaxFetchBytes != w.MaxFetchBytes || got.Attempts != w.Attempts || got.OnPoison != w.OnPoison || got.DeadLetters != w.DeadLetters {
			t.Errorf("%s = %+v, want %+v", name, got, w)
		}
		if got.Metrics != &s.Metrics.Listener(name).Source || got.Metrics.Messages[emit.IngressDone] == nil {
			t.Errorf("%s has not the handles of its name", name)
		}
		lease, err := got.Brokers.Lease(func() {})
		if err != nil {
			t.Errorf("%s has no way to its brokers: %v", name, err)
			continue
		}
		if addrs := lease.Connection().Addresses; !slices.Equal(addrs, []string{"127.0.0.1:9092"}) {
			t.Errorf("%s reads from %v, want the address of its Upstream", name, addrs)
		}
		lease.Release()
	}
}

// TestUpstreamsOfEventSources covers which Upstreams an event source brings into the
// snapshot: the one that it reads from, which opens no client to publish with, and the one
// that its dead letters go to, which has one, as an Upstream that a Route publishes to.
// One that nothing names is not there. Each has its label sets
// (docs/architecture/07-multi-protocol.md "Connections to brokers"). On a Node whose dead
// letters go to no broker only what Routes publish to has a client.
func TestUpstreamsOfEventSources(t *testing.T) {
	const reads = "    - {name: in, upstream: nats, topics: [\"orders.>\"], group: shop, stream: ORDERS"
	const letters, back = ", onPoison: {action: dead-letter, upstream: kafka}}\n", ", onPoison: {action: dead-letter, upstream: nats}}\n"
	toKafka, toNATS := routeDoc("publish", "/orders", "kafka", ""), routeDoc("publish", "/orders", "nats", "")
	for _, tt := range []struct {
		name, sources string
		routes        []string
		// upstreams are those of the snapshot, and clients those that publish, of which the
		// Node has those in routed when it keeps the dead letters.
		upstreams, clients, routed []string
	}{
		{"it is only read", reads + "}\n", nil, []string{"nats", "web"}, nil, nil},
		{"its dead letters go to another one", reads + letters, nil, []string{"kafka", "nats", "web"}, []string{"kafka"}, nil},
		{"a Route publishes to it", reads + "}\n", []string{toNATS}, []string{"nats", "web"}, []string{"nats"}, []string{"nats"}},
		{"its dead letters go to the same one", reads + back, nil, []string{"nats", "web"}, []string{"nats"}, nil},
		{"its dead letters go where a Route publishes to", reads + letters, []string{toKafka}, []string{"kafka", "nats", "web"}, []string{"kafka"}, []string{"kafka"}},
		{"a Route publishes to it and its dead letters go to another one", reads + letters, []string{toNATS}, []string{"kafka", "nats", "web"}, []string{"kafka", "nats"}, []string{"nats"}},
	} {
		for _, keeps := range []bool{false, true} {
			name, want := tt.name, tt.clients
			if keeps {
				name, want = name+" on a Node that keeps them", tt.routed
			}
			t.Run(name, func(t *testing.T) {
				broker := messagingtest.NewBroker()
				h := brokerHarness(t, openFor(broker.Open), func(d *Deps) { d.KeepsLetters = keeps })
				c := h.mustCompile(h.validate(append(sourceDocs(tt.sources, "in"), tt.routes...)...), nil)
				if got := h.meter.lastShape(t).Upstreams; !slices.Equal(got, tt.upstreams) {
					t.Errorf("Shape.Upstreams = %v, want %v", got, tt.upstreams)
				}
				if got := h.runtimes(); !slices.Equal(got, tt.upstreams) {
					t.Errorf("the Node has the Upstreams %v, want %v", got, tt.upstreams)
				}
				if got := len(broker.Clients()); got != len(want) {
					t.Errorf("%d clients publish, want those of %v", got, want)
				}
				if c.Snapshot.Letters == nil {
					t.Error("the snapshot publishes no dead letters")
				}
			})
		}
	}
}

// TestEventSourcesWithoutConsumer covers a Node that cannot read from the brokers of a
// protocol: each event source there is a finding, and the others are none. In a build that
// serves no event sources the field is the one finding, and no source of it another.
func TestEventSourcesWithoutConsumer(t *testing.T) {
	const sources = `    - {name: orders, upstream: kafka, topics: [orders], group: shop}
    - {name: stock, upstream: kafka, topics: [stock], group: shop}
    - {name: events, upstream: nats, topics: ["events.>"], group: shop, stream: EVENTS}
`
	refusal := func(name, protocol string) string {
		return "error RZ-CFG-040 Gateway/edge spec.eventSources[name=" + name + "].upstream: this build has no consumer for the protocol " + protocol
	}
	for _, tt := range []struct {
		name      string
		consumers func(v1alpha1.UpstreamProtocol) bool
		want      []string
	}{
		{"none for kafka", func(p v1alpha1.UpstreamProtocol) bool { return p != v1alpha1.UpstreamProtocolKafka }, []string{refusal("orders", "kafka"), refusal("stock", "kafka")}},
		{"none at all", nil, []string{refusal("orders", "kafka"), refusal("stock", "kafka"), refusal("events", "nats")}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarnessOf(t, previewToolchain, func(d *Deps) {
				d.Upstreams = upstream.NewManager(upstream.Options{
					Clock: d.Clock, Resolver: discoverytest.NoNames{}, Rand: fixedSource{}, Dial: noDial, Brokers: openFor(messagingtest.NewBroker().Open),
				})
				d.HasConsumer = tt.consumers
			})
			if got := h.rejects(h.validate(sourceDocs(sources, "orders", "stock", "events")...)); !alike(got, tt.want) {
				t.Errorf("findings\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tt.want, "\n"))
			}
		})
	}
	t.Run("a build without event sources", func(t *testing.T) {
		h := newHarnessOf(t, m3Toolchain)
		got := h.rejects(h.validate(sourceDocs(sources, "orders", "stock", "events")...))
		got = slices.DeleteFunc(got, func(d string) bool { return !strings.Contains(d, " Gateway/edge ") })
		if want := []string{`error RZ-CFG-040 Gateway/edge spec.eventSources: field "eventSources" is not served by this release (Planned (M4: Event ingress))`}; !alike(got, want) {
			t.Errorf("findings at the Gateway\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	})
}

// TestReturningLetters covers whether the Upstream of a source's dead letters leads to a
// broker that the source reads from, where a letter for one of its topics would come back:
// its own Upstream does, and another one with an address of it.
func TestReturningLetters(t *testing.T) {
	const computed = "    topicExpression: '\"rejected.\" + request.headers[\"x-region\"]'\n"
	elsewhere := func(name, protocol string) string {
		return strings.Replace(brokerDoc(name, protocol, computed, ""), "127.0.0.1:9092", "127.0.0.1:9093", 1)
	}
	for _, tt := range []struct {
		name, poison string
		want         bool
	}{
		{"its own Upstream", "{action: dead-letter, upstream: nats}", true},
		{"another Upstream with its address", "{action: dead-letter, upstream: beside}", true},
		{"another broker", "{action: dead-letter, upstream: elsewhere}", false},
		{"another protocol at its address", "{action: dead-letter, upstream: kafka}", false},
		{"no dead letters", "{action: pause}", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := brokerHarness(t, openFor(messagingtest.NewBroker().Open))
			source := "    - {name: in, upstream: nats, topics: [\"orders.>\"], group: shop, stream: ORDERS, onPoison: " + tt.poison + "}\n"
			s := h.mustCompile(h.validate(append(sourceDocs(source, "in"), brokerDoc("beside", "nats", computed, ""), elsewhere("elsewhere", "nats"))...), nil).Snapshot
			if got := s.EventSources["in"].Returns; got != tt.want {
				t.Errorf("Returns = %t, want %t", got, tt.want)
			}
		})
	}
}
