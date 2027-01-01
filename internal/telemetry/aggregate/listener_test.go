// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package aggregate

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Recording through the emit helpers that live beside the contract
// (GatewayTimer and OriginOf) into this package's listener families.

// emit.GatewayTimer.Observe records the result into the listener's
// histogram, or counts a clock anomaly in
// ruralz_http_gateway_duration_skipped_total.
func TestGatewayTimerObserve(t *testing.T) {
	r, clk := newTestRegistry(t, nil)
	pl, b := admitBind(t, r, emit.Shape{Listeners: []string{"l"}})
	defer b.Release()
	h := pl.Listener("l").GatewayDuration
	skipped := r.Node().GatewayDurationSkipped
	var g emit.GatewayTimer
	g.Reset(epoch())
	g.Enter(epoch().Add(time.Millisecond))
	g.Leave(epoch().Add(3 * time.Millisecond))
	g.End(epoch().Add(3100 * time.Microsecond))
	if d, ok := g.Observe(0, h, skipped); !ok || d != 1100*time.Microsecond {
		t.Errorf("Observe = %v, %v", d, ok)
	}
	g.Reset(epoch())
	g.Leave(epoch())
	g.End(epoch().Add(time.Millisecond))
	if _, ok := g.Observe(0, h, skipped); ok {
		t.Error("anomaly recorded")
	}
	pts := collectNow(t, r, clk)
	if p := mustGet(t, pts, catalog.HTTPGatewayDurationSeconds+`{listener="l"}`); p.count != 1 || !approx(p.sum, 0.0011) {
		t.Errorf("gateway duration = %+v", p)
	}
	if got := mustGet(t, pts, catalog.HTTPGatewayDurationSkippedTotal+`{reason="clock_anomaly"}`).value; got != 1 {
		t.Errorf("skipped = %v", got)
	}
}

// A listener of devices has the series of MQTT, each at 0 from the start, and every other listener
// has all others (docs/architecture/10-observability.md "Metrics").
func TestDeviceListenerFamilies(t *testing.T) {
	r, clk := newTestRegistry(t, nil)
	_, b := admitBind(t, r, emit.Shape{Listeners: []string{"web", "devices"}, DeviceListeners: []string{"devices"}})
	defer b.Release()
	pts := collectNow(t, r, clk)
	of := func(name string) []string {
		var keys []string
		for k, p := range familySeries(pts, name) {
			if !strings.Contains(k, `listener="devices"`) {
				if strings.Contains(k, `protocol="mqtt"`) || strings.HasPrefix(k, "ruralz_mqtt_") {
					t.Errorf("the other listener has %s", k)
				}
				continue
			}
			if p.value != 0 || p.count != 0 {
				t.Errorf("%s is not at 0: %+v", k, p)
			}
			if strings.Contains(k, "protocol=") && !strings.Contains(k, `protocol="mqtt"`) {
				t.Errorf("the listener of devices has %s", k)
			}
			keys = append(keys, k)
		}
		return keys
	}
	for name, want := range map[string]int{
		catalog.HTTPListenerRequestsTotal:           5 * 3,
		catalog.HTTPSessionDurationSeconds:          0,
		catalog.HTTPGatewayDurationSeconds:          1,
		catalog.HTTPRequestBodyBytes:                1,
		catalog.HTTPResponseBodyBytes:               1,
		catalog.HTTPActiveRequests:                  1,
		catalog.ListenerOpenConnections:             1,
		catalog.ListenerConnectionsTotal:            3,
		catalog.ListenerTLSHandshakeDurationSeconds: 1,
		catalog.MQTTConnections:                     2,
		catalog.MQTTConnectsTotal:                   2 * 5,
		catalog.MQTTDisconnectsTotal:                11,
		catalog.IngressMessagesTotal:                3,
		catalog.IngressLagMessages:                  0,
		catalog.IngressHoldsTotal:                   0,
		catalog.IngressHeldMessages:                 0,
		catalog.IngressPausedPartitions:             0,
		catalog.IngressHoldExpiriesTotal:            0,
	} {
		if got := of(name); len(got) != want {
			t.Errorf("%s has the %d series %v, want %d", name, len(got), got, want)
		}
	}
}

// Every handle of a listener for its devices records into the series that its index names.
func TestDeviceHandles(t *testing.T) {
	r, clk := newTestRegistry(t, nil)
	pl, b := admitBind(t, r, emit.Shape{Listeners: []string{"devices"}, DeviceListeners: []string{"devices"}})
	defer b.Release()
	m := pl.Listener("devices")
	want := map[string]float64{}
	n := uint64(0)
	next := func(format string, args ...any) uint64 {
		n++
		want[fmt.Sprintf(format, args...)] = float64(n)
		return n
	}
	for v, version := range catalog.MQTTVersions() {
		m.Devices.Connections[v].Add(1, int64(next(catalog.MQTTConnections+`{listener="devices",version=%q}`, version))) //nolint:gosec // G115: a handful of series
		for res, result := range catalog.MQTTConnectResults() {
			m.Devices.Connects[v][res].Add(0, next(catalog.MQTTConnectsTotal+`{listener="devices",result=%q,version=%q}`, result, version))
		}
	}
	for i, reason := range catalog.MQTTDisconnectReasons() {
		m.Devices.Disconnects[i].Add(2, next(catalog.MQTTDisconnectsTotal+`{listener="devices",reason=%q}`, reason))
	}
	for i, result := range catalog.DeviceResults() {
		m.Devices.Messages[i].Add(3, next(catalog.IngressMessagesTotal+`{listener="devices",protocol="mqtt",result=%q}`, result))
	}
	for res, result := range []string{"accepted", "tls_failure", "refused"} {
		m.Conns[emit.ProtoMQTT][res].Add(0, next(catalog.ListenerConnectionsTotal+`{listener="devices",protocol="mqtt",result=%q}`, result))
	}
	m.OpenConns[emit.ProtoMQTT].Add(0, int64(next(catalog.ListenerOpenConnections+`{listener="devices",protocol="mqtt"}`))) //nolint:gosec // G115: a handful of series
	m.Requests.Inc(0, emit.ProtoMQTT, 200, emit.OriginUpstream)
	want[catalog.HTTPListenerRequestsTotal+`{listener="devices",origin="upstream",protocol="mqtt",status_class="2xx"}`] = 1
	pts := collectNow(t, r, clk)
	for key, v := range want {
		if got := mustGet(t, pts, key).value; got != v {
			t.Errorf("%s = %v, want %v", key, got, v)
		}
	}
	// What no listener of devices has is not there, whatever somebody records.
	m.Requests.Inc(0, emit.ProtoHTTP1, 200, emit.OriginUpstream)
	m.OpenConns[emit.ProtoHTTP2].Add(0, 1)
	m.Session(emit.ProtoSSE).Record(0, 1)
	m.Devices.Messages[emit.IngressDone].Add(0, 1)
	m.Source.Messages[emit.IngressDone].Add(0, 1)
	m.Source.Held.Add(0, 1)
	m.Source.Lag.Set(1)
	for k := range collectNow(t, r, clk) {
		if strings.Contains(k, `protocol="http`) || strings.Contains(k, `protocol="sse"`) || strings.Contains(k, `result="done"`) ||
			strings.HasPrefix(k, catalog.IngressHeldMessages) || strings.HasPrefix(k, catalog.IngressLagMessages) {
			t.Errorf("the listener of devices has %s", k)
		}
	}
}

// An event source has the series of its one protocol, each at 0 from the start but that of the messages
// that wait at its broker, and none that comes of the connections of clients, of their sessions or of
// devices, whatever somebody records. Only a stream of NATS takes a message back after a hold
// (docs/architecture/10-observability.md "Metrics").
func TestEventSourceFamilies(t *testing.T) {
	r, clk := newTestRegistry(t, nil)
	pl, b := admitBind(t, r, emit.Shape{
		Listeners: []string{"web", "devices", "orders", "events", "bridge"}, DeviceListeners: []string{"devices"},
		EventSources: []emit.EventSourceShape{
			{Name: "orders", Protocol: emit.ProtoKafka}, {Name: "events", Protocol: emit.ProtoNATS}, {Name: "bridge", Protocol: emit.ProtoMQTT},
		},
	})
	defer b.Release()
	for name, protocol := range map[string]string{"orders": "kafka", "events": "nats", "bridge": "mqtt"} {
		want := map[string]bool{}
		for _, class := range []string{"1xx", "2xx", "3xx", "4xx", "5xx"} {
			for _, origin := range []string{"upstream", "node", "dependency"} {
				want[fmt.Sprintf("%s{listener=%q,origin=%q,protocol=%q,status_class=%q}", catalog.HTTPListenerRequestsTotal, name, origin, protocol, class)] = true
			}
		}
		for _, family := range []string{catalog.HTTPGatewayDurationSeconds, catalog.HTTPRequestBodyBytes, catalog.HTTPResponseBodyBytes, catalog.HTTPActiveRequests} {
			want[fmt.Sprintf("%s{listener=%q}", family, name)] = true
		}
		for _, result := range []string{"done", "dead_letter", "skip", "dropped"} {
			want[fmt.Sprintf("%s{listener=%q,protocol=%q,result=%q}", catalog.IngressMessagesTotal, name, protocol, result)] = true
		}
		for _, family := range []string{catalog.IngressHoldsTotal, catalog.IngressHeldMessages, catalog.IngressPausedPartitions} {
			want[fmt.Sprintf("%s{listener=%q,protocol=%q}", family, name, protocol)] = true
		}
		if protocol == "nats" {
			want[fmt.Sprintf("%s{listener=%q,protocol=%q}", catalog.IngressHoldExpiriesTotal, name, protocol)] = true
		}
		check := func(pts map[string]point, when string) {
			t.Helper()
			n := 0
			for k := range pts {
				if !strings.Contains(k, fmt.Sprintf("listener=%q", name)) {
					continue
				}
				if n++; !want[k] {
					t.Errorf("%s: the event source has %s", when, k)
				}
			}
			if n != len(want) {
				t.Errorf("%s: %s has %d series, want %d", when, name, n, len(want))
			}
		}
		pts := collectNow(t, r, clk)
		check(pts, "admitted")
		for k := range want {
			if p := pts[k]; p.value != 0 || p.count != 0 {
				t.Errorf("%s is not at 0: %+v", k, p)
			}
		}
		m := pl.Listener(name)
		for p := range emit.NumRequestProtocols {
			m.Requests.Inc(0, p, 200, emit.OriginUpstream)
		}
		for p := range m.OpenConns {
			m.OpenConns[p].Add(0, 1)
			m.Conns[p][emit.ConnAccepted].Add(0, 1)
		}
		for p := range m.Sessions {
			m.Sessions[p].Record(0, 1)
		}
		m.TLSHandshake.Record(0, 1)
		for i := range emit.NumIngressResults {
			m.Devices.Messages[i].Add(0, 1)
			m.Source.Messages[i].Add(0, 1)
		}
		pts = collectNow(t, r, clk)
		check(pts, "recorded")
		if got := mustGet(t, pts, fmt.Sprintf(`%s{listener=%q,origin="upstream",protocol=%q,status_class="2xx"}`, catalog.HTTPListenerRequestsTotal, name, protocol)).value; got != 1 {
			t.Errorf("the requests of %s = %v, want 1", name, got)
		}
	}
	for k := range collectNow(t, r, clk) {
		if strings.Contains(k, `protocol="kafka"`) && !strings.Contains(k, `"orders"`) || strings.Contains(k, `protocol="nats"`) && !strings.Contains(k, `"events"`) {
			t.Errorf("%s is exported", k)
		}
	}
}

// Every handle of an event source for its messages records into the series that its index names, by the
// protocol of the source.
func TestEventSourceHandles(t *testing.T) {
	r, clk := newTestRegistry(t, nil)
	sources := []emit.EventSourceShape{
		{Name: "orders", Protocol: emit.ProtoKafka}, {Name: "events", Protocol: emit.ProtoNATS}, {Name: "bridge", Protocol: emit.ProtoMQTT},
	}
	pl, b := admitBind(t, r, emit.Shape{Listeners: []string{"orders", "events", "bridge"}, EventSources: sources})
	defer b.Release()
	want := map[string]float64{}
	n := 0
	next := func(format string, args ...any) int {
		n++
		want[fmt.Sprintf(format, args...)] = float64(n)
		return n
	}
	for _, src := range sources {
		protocol := map[int]string{emit.ProtoKafka: "kafka", emit.ProtoNATS: "nats", emit.ProtoMQTT: "mqtt"}[src.Protocol]
		m := pl.Listener(src.Name).Source
		for i, result := range map[int]string{emit.IngressDone: "done", emit.IngressDeadLetter: "dead_letter", emit.IngressSkip: "skip", emit.IngressDropped: "dropped"} {
			m.Messages[i].Add(0, uint64(next(catalog.IngressMessagesTotal+`{listener=%q,protocol=%q,result=%q}`, src.Name, protocol, result))) //nolint:gosec // G115: a handful of series
		}
		m.Holds.Add(1, uint64(next(catalog.IngressHoldsTotal+`{listener=%q,protocol=%q}`, src.Name, protocol)))       //nolint:gosec // G115: a handful of series
		m.Held.Add(2, int64(next(catalog.IngressHeldMessages+`{listener=%q,protocol=%q}`, src.Name, protocol)))       // The stripes add up.
		m.Paused.Add(3, int64(next(catalog.IngressPausedPartitions+`{listener=%q,protocol=%q}`, src.Name, protocol))) // So do these.
		m.HoldExpiries.Add(0, uint64(1000+n))
		if protocol == "nats" {
			want[fmt.Sprintf(`%s{listener=%q,protocol=%q}`, catalog.IngressHoldExpiriesTotal, src.Name, protocol)] = float64(1000 + n)
		}
	}
	pts := collectNow(t, r, clk)
	for key, v := range want {
		if got := mustGet(t, pts, key).value; got != v {
			t.Errorf("%s = %v, want %v", key, got, v)
		}
	}
	if got := len(familySeries(pts, catalog.IngressHoldExpiriesTotal)); got != 1 {
		t.Errorf("%d sources count holds after which a message went back, want the one of NATS", got)
	}
}

// How many messages wait at the broker of an event source has a series from the time that somebody knows
// it, 0 included, until nobody does. No broker of MQTT says it. ruralz_telemetry_series counts a series
// while it is there, and the metric says how to add up what the Nodes tell
// (docs/architecture/10-observability.md "Metrics").
func TestEventSourceLag(t *testing.T) {
	r, clk := newTestRegistry(t, nil)
	pl, b := admitBind(t, r, emit.Shape{
		Listeners: []string{"orders", "events", "bridge"},
		EventSources: []emit.EventSourceShape{
			{Name: "orders", Protocol: emit.ProtoKafka}, {Name: "events", Protocol: emit.ProtoNATS}, {Name: "bridge", Protocol: emit.ProtoMQTT},
		},
	})
	defer b.Release()
	series := 0.0
	expect := func(when string, want map[string]float64) {
		t.Helper()
		pts := collectNow(t, r, clk)
		got := familySeries(pts, catalog.IngressLagMessages)
		for k, p := range got {
			if v, ok := want[k]; !ok || p.value != v || p.kind != "gauge" {
				t.Errorf("%s: %s is %+v, want %v", when, k, p, want)
			}
		}
		if len(got) != len(want) {
			t.Errorf("%s: %d series, want %v", when, len(got), want)
		}
		live := mustGet(t, pts, catalog.TelemetrySeries+`{state="live"}`).value
		if series == 0 {
			series = live
		}
		if live != series+float64(len(want)) {
			t.Errorf("%s: %v series are live, want %v", when, live, series+float64(len(want)))
		}
	}
	const orders, events = catalog.IngressLagMessages + `{listener="orders",protocol="kafka"}`, catalog.IngressLagMessages + `{listener="events",protocol="nats"}`
	expect("before anybody knows a number", nil)
	pl.Listener("orders").Source.Lag.Set(0)
	expect("with an empty topic", map[string]float64{orders: 0})
	pl.Listener("orders").Source.Lag.Set(12)
	pl.Listener("events").Source.Lag.Set(3)
	pl.Listener("bridge").Source.Lag.Set(4)
	expect("with messages at each broker", map[string]float64{orders: 12, events: 3})
	pl.Listener("orders").Source.Lag.Clear()
	pl.Listener("bridge").Source.Lag.Clear()
	expect("once nobody knows how many wait in the topic", map[string]float64{events: 3})
	// The next Revision has other handles of the same series.
	next, b2 := admitBind(t, r, emit.Shape{Listeners: []string{"events"}, EventSources: []emit.EventSourceShape{{Name: "events", Protocol: emit.ProtoNATS}}})
	defer b2.Release()
	pl.Listener("events").Source.Lag.Clear()
	next.Listener("events").Source.Lag.Set(5)
	if got := mustGet(t, collectNow(t, r, clk), events).value; got != 5 {
		t.Errorf("%s = %v in the next Revision, want 5", events, got)
	}

	sm := produce(t, r, clk)
	defer r.Producer().Release(sm)
	for _, s := range sm {
		for _, m := range s.Metrics {
			if m.Description != catalog.Help(m.Name) || m.Name == catalog.IngressLagMessages && m.Description == "" {
				t.Errorf("%s has the description %q, want %q", m.Name, m.Description, catalog.Help(m.Name))
			}
		}
	}
}

// A Revision without an event source takes its series away once the one before is gone, and a handle
// that somebody still has records nothing that is exported.
func TestEventSourceGoes(t *testing.T) {
	r, clk := newTestRegistry(t, nil)
	before, b1 := admitBind(t, r, emit.Shape{Listeners: []string{"web", "in"}, EventSources: []emit.EventSourceShape{{Name: "in", Protocol: emit.ProtoNATS}}})
	gone := before.Listener("in").Source
	gone.Held.Add(0, 1)
	gone.Lag.Set(1)
	_, b2 := admitBind(t, r, emit.Shape{Listeners: []string{"web"}})
	defer b2.Release()
	b1.Retire()
	if got := mustGet(t, collectNow(t, r, clk), catalog.IngressHeldMessages+`{listener="in",protocol="nats"}`).value; got != 1 {
		t.Errorf("%v messages wait while the Revision with the source retires, want 1", got)
	}
	b1.Release()
	gone.Held.Add(0, -1)
	gone.Lag.Set(2)
	gone.Messages[emit.IngressDone].Add(0, 1)
	for k := range collectNow(t, r, clk) {
		if strings.Contains(k, `listener="in"`) {
			t.Errorf("%s outlives the last Revision with the source", k)
		}
	}
}

// A new Revision can give a name to a listener of the other kind. While the Revision before retires,
// both kinds are exported, no series twice, and what both have goes on counting.
func TestListenerChangesItsKind(t *testing.T) {
	r, clk := newTestRegistry(t, nil)
	web, b1 := admitBind(t, r, emit.Shape{Listeners: []string{"edge"}})
	before := web.Listener("edge")
	before.Conns[emit.ProtoHTTP1][emit.ConnAccepted].Add(0, 4)
	before.RequestBody.Record(0, 10)
	devices, b2 := admitBind(t, r, emit.Shape{Listeners: []string{"edge"}, DeviceListeners: []string{"edge"}})
	b1.Retire()
	after := devices.Listener("edge")
	after.Conns[emit.ProtoMQTT][emit.ConnAccepted].Add(0, 2)
	after.RequestBody.Record(0, 20)

	sm := produce(t, r, clk)
	seen := map[string]int{}
	for _, s := range sm {
		for _, m := range s.Metrics {
			if d, ok := m.Data.(metricdata.Sum[float64]); ok {
				for _, dp := range d.DataPoints {
					seen[seriesKey(m.Name, dp.Attributes)]++
				}
			}
		}
	}
	for k, n := range seen {
		if n != 1 {
			t.Errorf("%s is exported %d times", k, n)
		}
	}
	pts := flatten(t, sm)
	r.Producer().Release(sm)
	for key, want := range map[string]float64{
		catalog.ListenerConnectionsTotal + `{listener="edge",protocol="http1",result="accepted"}`: 4,
		catalog.ListenerConnectionsTotal + `{listener="edge",protocol="mqtt",result="accepted"}`:  2,
	} {
		if got := mustGet(t, pts, key).value; got != want {
			t.Errorf("%s = %v, want %v", key, got, want)
		}
	}
	if got := mustGet(t, pts, catalog.HTTPRequestBodyBytes+`{listener="edge"}`).count; got != 2 {
		t.Errorf("the bodies of both kinds = %d, want 2", got)
	}

	b1.Release()
	pts = collectNow(t, r, clk)
	for k := range pts {
		if strings.Contains(k, `listener="edge"`) && strings.Contains(k, `protocol="http1"`) {
			t.Errorf("%s is still there", k)
		}
	}
	if got := mustGet(t, pts, catalog.ListenerConnectionsTotal+`{listener="edge",protocol="mqtt",result="accepted"}`).value; got != 2 {
		t.Errorf("the connections of the devices = %v, want 2", got)
	}
	b2.Release()
}

// An event source that reads from another kind of broker with a new Revision keeps its name: the
// requests of the old protocol retire, those of the new one begin at 0, and what has no protocol goes
// on counting. One that stays as it is keeps all it has counted.
func TestEventSourceChangesItsBroker(t *testing.T) {
	r, clk := newTestRegistry(t, nil)
	shape := func(protocol int) emit.Shape {
		return emit.Shape{Listeners: []string{"in"}, EventSources: []emit.EventSourceShape{{Name: "in", Protocol: protocol}}}
	}
	requests := func(protocol string) string {
		return fmt.Sprintf(`%s{listener="in",origin="node",protocol=%q,status_class="4xx"}`, catalog.HTTPListenerRequestsTotal, protocol)
	}
	record := func(pl *Plan, protocol int) {
		pl.Listener("in").Requests.Inc(0, protocol, 404, emit.OriginNode)
		pl.Listener("in").RequestBody.Record(0, 10)
	}
	before, b1 := admitBind(t, r, shape(emit.ProtoKafka))
	record(before, emit.ProtoKafka)
	same, b2 := admitBind(t, r, shape(emit.ProtoKafka))
	b1.Retire()
	b1.Release()
	record(same, emit.ProtoKafka)
	if got := mustGet(t, collectNow(t, r, clk), requests("kafka")).value; got != 2 {
		t.Errorf("messages of Kafka over two Revisions = %v, want 2", got)
	}
	after, b3 := admitBind(t, r, shape(emit.ProtoNATS))
	defer b3.Release()
	b2.Retire()
	record(same, emit.ProtoKafka)
	record(after, emit.ProtoNATS)
	pts := collectNow(t, r, clk)
	if kafka, nats := mustGet(t, pts, requests("kafka")).value, mustGet(t, pts, requests("nats")).value; kafka != 3 || nats != 1 {
		t.Errorf("messages of Kafka %v and of NATS %v while the Revision before retires, want 3 and 1", kafka, nats)
	}
	b2.Release()
	pts = collectNow(t, r, clk)
	if _, ok := pts[requests("kafka")]; ok {
		t.Error("the messages of Kafka outlive the last Revision with them")
	}
	if got := mustGet(t, pts, catalog.HTTPRequestBodyBytes+`{listener="in"}`).count; got != 4 {
		t.Errorf("bodies of both = %d, want 4", got)
	}
}

// The series of a listener count as many as it exports, which the sum in
// ruralz_telemetry_series and the budget of a Revision are made of.
func TestListenerSeriesAreCounted(t *testing.T) {
	r, _ := newTestRegistry(t, nil)
	s := emit.Shape{
		Listeners: []string{"web", "devices", "orders", "events", "bridge"}, DeviceListeners: []string{"devices"},
		EventSources: []emit.EventSourceShape{{Name: "orders", Protocol: emit.ProtoKafka}, {Name: "events", Protocol: emit.ProtoNATS}, {Name: "bridge", Protocol: emit.ProtoMQTT}},
	}
	got := map[string]int{}
	for _, u := range decideShape(t, r, s) {
		got[u.res] += u.series
	}
	hist := 0
	for _, f := range r.fams {
		if f.cat.Name == catalog.HTTPGatewayDurationSeconds {
			hist = f.seriesPerSet()
		}
	}
	// Requests, active requests, connections and open connections, and what devices do.
	const device = 5*3 + 1 + 3 + 1 + 2 + 2*5 + 11 + 3
	const web = httpRequestSets + 1 + 9 + 3
	// Requests and active requests, the ends of messages and what the Node holds or is paused at, and the
	// histograms but that of the TLS handshakes. Brokers of Kafka and NATS say what waits at them, and
	// those of NATS take messages back.
	const source = 5*3 + 1 + 4 + 3
	if want := device + 4*hist; got["devices"] != want {
		t.Errorf("the listener of devices has %d series, want %d", got["devices"], want)
	}
	if want := web + 4*hist + emit.NumSessionProtocols*hist; got["web"] != want {
		t.Errorf("the other listener has %d series, want %d", got["web"], want)
	}
	if want := source + 3*hist; got["bridge"] != want || got["orders"] != want+1 || got["events"] != want+2 {
		t.Errorf("the event sources of MQTT, Kafka and NATS have %d, %d and %d series, want %d, one more and two more", got["bridge"], got["orders"], got["events"], want)
	}

	text, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "architecture", "10-observability.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		fmt.Sprintf("[MQTT listener](07-multi-protocol.md#mqtt-listeners): each of these adds %d series.", got["devices"]),
		fmt.Sprintf("[event source](07-multi-protocol.md#topic-ingress): one of MQTT adds %d series, one of Kafka %d and one of NATS %d.", got["bridge"], got["orders"], got["events"]),
	} {
		if !strings.Contains(string(text), want) {
			t.Errorf("the section Cardinality budget does not say %q", want)
		}
	}
}

// The origin emit.OriginOf classifies indexes the origin label of
// ruralz_http_listener_requests_total.
func TestOriginLabel(t *testing.T) {
	r, clk := newTestRegistry(t, nil)
	pl, b := admitBind(t, r, emit.Shape{Listeners: []string{"public"}})
	defer b.Release()
	lr := pl.Listener("public").Requests
	lr.Inc(0, emit.ProtoHTTP1, 200, emit.OriginOf("", true))
	lr.Inc(0, emit.ProtoHTTP1, 502, emit.OriginOf("RZ-UP-001", false))
	lr.Inc(0, emit.ProtoHTTP1, 503, emit.OriginOf("RZ-STS-001", false))
	pts := collectNow(t, r, clk)
	for _, tt := range []struct{ class, origin string }{{"2xx", "upstream"}, {"5xx", "dependency"}, {"5xx", "node"}} {
		key := fmt.Sprintf(`%s{listener="public",origin=%q,protocol="http1",status_class=%q}`, catalog.HTTPListenerRequestsTotal, tt.origin, tt.class)
		if got := mustGet(t, pts, key).value; got != 1 {
			t.Errorf("%s = %v, want 1", key, got)
		}
	}
	// The catalog enumeration order is the emit index order.
	var origins []string
	for _, l := range catalog.Families() {
		if l.Name != catalog.HTTPListenerRequestsTotal {
			continue
		}
		for _, lab := range l.Labels {
			if lab.Name == "origin" {
				origins = lab.Values
			}
		}
	}
	if strings.Join(origins, ",") != "upstream,node,dependency" || emit.OriginUpstream != 0 || emit.OriginNode != 1 || emit.OriginDependency != 2 {
		t.Errorf("origin values %v do not match the emit indexes", origins)
	}
}
