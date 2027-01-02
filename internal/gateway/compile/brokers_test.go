// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamcred"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/discovery/discoverytest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// openFor returns open for each broker protocol.
func openFor(open messaging.Open) map[v1alpha1.UpstreamProtocol]messaging.Open {
	return map[v1alpha1.UpstreamProtocol]messaging.Open{
		v1alpha1.UpstreamProtocolKafka: open, v1alpha1.UpstreamProtocolNATS: open, v1alpha1.UpstreamProtocolMQTT: open,
	}
}

// brokerHarness returns a harness of a build that serves broker Upstreams, whose Node
// has the clients of brokers for them, and consumers of the same protocols.
func brokerHarness(t *testing.T, brokers map[v1alpha1.UpstreamProtocol]messaging.Open, mods ...func(*Deps)) *harness {
	t.Helper()
	h := newHarnessOf(t, previewToolchain, func(d *Deps) {
		d.Upstreams = upstream.NewManager(upstream.Options{
			Clock: d.Clock, Resolver: discoverytest.NoNames{}, Rand: fixedSource{}, Dial: noDial,
			Brokers: brokers, Credentials: upstreamcred.NewRegistry(upstreamcred.Options{Clock: d.Clock}),
		})
		d.HasConsumer = func(p v1alpha1.UpstreamProtocol) bool { return brokers[p] != nil }
		for _, mod := range mods {
			mod(d)
		}
	})
	h.ups = h.deps.Upstreams
	return h
}

// brokerDoc returns the Upstream name of a broker protocol with the lines messaging
// below spec.messaging and the spec lines extra.
func brokerDoc(name, protocol, messaging, extra string) string {
	return doc("Upstream", name, "  protocol: "+protocol+"\n  endpoints:\n    - address: \"127.0.0.1:9092\"\n  messaging:\n"+messaging+extra)
}

// TestBrokerRoute covers a Route to a broker Upstream: the forwarder of its upstreams,
// behind a body that is always a gate, and the expressions of messaging, each compiled
// once at its place. The client is opened with the settings of the Upstream while the
// Revision compiles, and closed where that Revision never serves. Its connections are no
// part of the connections that the Upstreams may have.
func TestBrokerRoute(t *testing.T) {
	broker := messagingtest.NewBroker()
	h := brokerHarness(t, openFor(broker.Open))
	const topic, key, source, customer, id = `"orders-" + request.headers["x-region"]`, `request.headers["x-customer"]`, `"edge"`, `consumer.name`, `request.headers["idempotency-key"]`
	c := h.mustCompile(h.validate(
		gateway(""),
		brokerDoc("orders", "kafka", "    topicExpression: '"+topic+"'\n    key: '"+key+"'\n    headers: {source: '"+source+"', customer: '"+customer+"'}\n"+
			"    messageId: '"+id+"'\n    compression: zstd\n", "  timeout: 20s\n  retries: {attempts: 3, perTryTimeout: 4s}\n"),
		upstreamDoc("web", "127.0.0.1:9001", "  circuitBreaker:\n    maxConnections: 10\n"),
		routeDoc("publish", "/orders", "orders", "  timeout: 9s\n"), routeDoc("forward", "/web", "web", ""),
	), nil)
	rt := routeOf(t, c.Snapshot, "publish")
	if rt.Forward == nil || rt.Decoder != nil || rt.Transcoder != nil || rt.Upgrade != nil || rt.Calls != nil || rt.Protocol != v1alpha1.UpstreamProtocolKafka || rt.Timeout != 9*time.Second {
		t.Errorf("the Route serves its requests with %+v, want a Forwarder alone", rt)
	}
	if want := (snapshot.BodyNeeds{RequestGate: true}); rt.Body != want || routeOf(t, c.Snapshot, "forward").Body == want {
		t.Errorf("Body = %+v, want the gate of the request for the broker alone", rt.Body)
	}
	for src, place := range map[string]expr.PlaceID{
		topic: expr.PlaceMessagingTopic, key: expr.PlaceMessagingKey, source: expr.PlaceMessagingHeaders, customer: expr.PlaceMessagingHeaders, id: expr.PlaceMessagingID,
	} {
		if got := h.cel.sitesOf(src); len(got) != 1 || got[0].Place != place {
			t.Errorf("%s is compiled at %+v, want once at %s", src, got, place)
		}
	}
	open := broker.Clients()
	if len(open) != 1 {
		t.Fatalf("%d clients are open after the compile, want 1", len(open))
	}
	if p := open[0].Producer; p.Compression != v1alpha1.MessagingCompressionZstd || p.Repeats != 3 || p.RequestTimeout != 4*time.Second || p.Timeout != 20*time.Second {
		t.Errorf("the client is opened with %+v, want the settings of the Upstream", p)
	}
	if c.UpstreamConnections != 10 {
		t.Errorf("UpstreamConnections = %d, want the 10 of the http Upstream", c.UpstreamConnections)
	}
	c.Discard()
	if n := len(broker.Clients()); n != 0 || len(h.runtimes()) != 0 {
		t.Errorf("a Revision that never serves leaves %d clients and the runtimes %v", n, h.runtimes())
	}
}

// TestBrokerBody covers the expressions of messaging that read request.body: each of them has
// every Route that names its Upstream, alone or beside others, hold a JSON body to strict
// JSON. A Route whose Upstreams read anything else of a request does not.
func TestBrokerBody(t *testing.T) {
	h := brokerHarness(t, openFor(messagingtest.NewBroker().Open))
	docs := []string{gateway("")}
	want := map[string]bool{}
	route := func(name string, strict bool, upstreams ...string) {
		want[name] = strict
		spec := "  match:\n    path:\n      prefix: /" + name + "\n  upstreams:\n"
		for _, u := range upstreams {
			spec += "    - {name: " + u + ", weight: 1}\n"
		}
		docs = append(docs, doc("Route", name, spec))
	}
	for _, tt := range []struct {
		name, messaging string
		strict          bool
	}{
		{"topic", "    topicExpression: string(request.body.topic)\n", true},
		{"key", "    topic: a\n    key: string(request.body.id)\n", true},
		{"header", "    topic: a\n    headers: {a: '\"a\"', b: string(request.body.id)}\n", true},
		{"id", "    topic: a\n    messageId: string(request.body.id)\n", true},
		{"plain", "    topic: a\n    key: request.path\n", false},
	} {
		docs = append(docs, brokerDoc(tt.name, "kafka", tt.messaging, ""))
		route("to-"+tt.name, tt.strict, tt.name)
	}
	route("to-both", true, "plain", "key")
	s := h.mustCompile(h.validate(docs...), nil).Snapshot
	for name, strict := range want {
		if got, body := routeOf(t, s, name).Body, (snapshot.BodyNeeds{RequestGate: true, StrictJSON: strict}); got != body {
			t.Errorf("%s: Body = %+v, want %+v", name, got, body)
		}
	}
}

// TestBrokerProtocols covers the other protocols of brokers, and an Upstream that no Route
// reaches, which has no client.
func TestBrokerProtocols(t *testing.T) {
	broker := messagingtest.NewBroker()
	h := brokerHarness(t, openFor(broker.Open))
	c := h.mustCompile(h.validate(
		gateway(""), brokerDoc("events", "nats", "    topic: orders.created\n    stream: ORDERS\n", ""), brokerDoc("devices", "mqtt", "    topic: devices/state\n    retain: true\n", ""),
		brokerDoc("idle", "nats", "    topic: idle\n", ""),
		routeDoc("a", "/a", "events", ""), routeDoc("b", "/b", "devices", ""),
	), nil)
	for _, name := range []string{"a", "b"} {
		if rt := routeOf(t, c.Snapshot, name); rt.Forward == nil || !rt.Body.RequestGate {
			t.Errorf("Route %s has the Forwarder %v and the body needs %+v", name, rt.Forward, rt.Body)
		}
	}
	var got []string
	for _, cl := range broker.Clients() {
		got = append(got, cl.Producer.Stream+" "+map[bool]string{true: "retained"}[cl.Producer.Retain])
	}
	slices.Sort(got)
	if want := []string{" retained", "ORDERS "}; !slices.Equal(got, want) {
		t.Errorf("the clients are %q, want those of devices and events", got)
	}
}

// TestBrokerRefusals covers what step 10 refuses of broker Upstreams: an expression of
// messaging is a finding at its field, and an Upstream whose client takes no settings
// such as its own is one at the Upstream, each of them, with the code of the client or,
// where the Upstream signs in, that of a secret, which depends on the Node. No client
// outlives the Revision.
func TestBrokerRefusals(t *testing.T) {
	broker := messagingtest.NewBroker()
	cause := errors.New("no such thing")
	brokers := openFor(broker.Open)
	brokers[v1alpha1.UpstreamProtocolNATS] = func(p messaging.Producer) (messaging.Publisher, error) {
		if p.Stream != "" {
			return nil, errcode.Wrap("RZ-CFG-040", cause)
		}
		return nil, cause
	}
	h := brokerHarness(t, brokers)
	h.env.set("RURALZ_SECRET_TOKEN", "t0ken")
	signed := brokerDoc("signed", "nats", "    topic: a\n    credentials: {token: {secretRef: {provider: env, name: RURALZ_SECRET_TOKEN}}}\n", "")
	docs := []string{gateway(""), brokerDoc("fine", "mqtt", "    topic: a\n", ""), routeDoc("a", "/a", "fine", ""), signed, routeDoc("b", "/b", "signed", "")}

	c, ds, err := h.compile(h.validate(docs...), nil)
	const ofClient = "the client of protocol nats: no such thing"
	if want := []string{"error RZ-CFG-026 Upstream/signed spec: " + ofClient}; c != nil || !errors.Is(err, ErrTransient) || !alike(lines(ds), want) {
		t.Errorf("Compile = %v, %v with\n%s\nwant a transient refusal with %q", c, err, text(ds), want)
	}
	docs = append(docs, brokerDoc("plain", "nats", "    topic: a\n", ""), routeDoc("c", "/c", "plain", ""),
		brokerDoc("streamed", "nats", "    topic: a\n    stream: ORDERS\n", ""), routeDoc("d", "/d", "streamed", ""))
	c, ds, err = h.compile(h.validate(docs...), nil)
	if want := []string{
		"error RZ-CFG-026 Upstream/signed spec: " + ofClient, "error RZ-CFG-005 Upstream/plain spec: " + ofClient, "error RZ-CFG-040 Upstream/streamed spec: no such thing",
	}; c != nil || err != nil || !alike(lines(ds), want) {
		t.Errorf("Compile = %v, %v with\n%s\nwant a refusal with %q", c, err, text(ds), want)
	}

	const topic, key, header, id = `request.path + "a"`, `request.path + "b"`, `request.path + "c"`, `request.path + "d"`
	h.cel.refuse(topic, "RZ-CFG-014")
	h.cel.refuse(key, "RZ-CFG-015")
	h.cel.refuse(header, "RZ-CFG-014")
	h.cel.refuse(id, "RZ-CFG-015")
	got := h.rejects(h.validate(
		gateway(""), brokerDoc("orders", "kafka", "    topicExpression: '"+topic+"'\n    key: '"+key+"'\n    headers: {x-a: '\"a\"', x-c: '"+header+"'}\n    messageId: '"+id+"'\n", ""),
		routeDoc("a", "/a", "orders", ""),
	))
	slices.Sort(got)
	want := []string{
		"error RZ-CFG-014 Upstream/orders spec.messaging.topicExpression: " + refusedMessage, "error RZ-CFG-015 Upstream/orders spec.messaging.key: " + refusedMessage,
		"error RZ-CFG-014 Upstream/orders spec.messaging.headers.x-c: " + refusedMessage, "error RZ-CFG-015 Upstream/orders spec.messaging.messageId: " + refusedMessage,
	}
	if !alike(got, want) {
		t.Errorf("findings\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if n := len(broker.Clients()); n != 0 || len(h.runtimes()) != 0 {
		t.Errorf("refused Revisions leave %d clients and the runtimes %v", n, h.runtimes())
	}
}

// alike reports whether got holds the findings of want and no other, each of which ends
// with its text there, in any order.
func alike(got, want []string) bool {
	return len(got) == len(want) && !slices.ContainsFunc(want, func(w string) bool {
		return !slices.ContainsFunc(got, func(g string) bool { return strings.HasSuffix(g, " "+w) })
	})
}

// TestBrokersOfBuilds covers which builds serve the Upstreams of message brokers: one that
// serves the track in progress has a Route to each of the protocols, and a build of the
// milestone before refuses the same Bundle with RZ-CFG-040 for every protocol and every
// messaging, whatever clients its Node has.
func TestBrokersOfBuilds(t *testing.T) {
	protocols := []string{"kafka", "nats", "mqtt"}
	docs := []string{gateway("")}
	var refused []string
	for _, p := range protocols {
		docs = append(docs, brokerDoc(p, p, "    topic: orders\n", ""), routeDoc("to-"+p, "/"+p, p, ""))
		for _, use := range [][2]string{{"protocol", `protocol "` + p + `"`}, {"messaging", `field "messaging"`}} {
			refused = append(refused, "error RZ-CFG-040 Upstream/"+p+" spec."+use[0]+": "+use[1]+" is not served by this release (Planned (M4: Event publishing))")
		}
	}
	h := brokerHarness(t, openFor(messagingtest.NewBroker().Open))
	c := h.mustCompile(h.validate(docs...), nil)
	for _, p := range protocols {
		if rt := routeOf(t, c.Snapshot, "to-"+p); rt.Forward == nil || string(rt.Protocol) != p {
			t.Errorf("a preview build serves the Route to %s with the Forwarder %v and the protocol %q", p, rt.Forward, rt.Protocol)
		}
	}
	h = newHarnessOf(t, m3Toolchain, func(d *Deps) {
		d.Upstreams = upstream.NewManager(upstream.Options{
			Clock: d.Clock, Resolver: discoverytest.NoNames{}, Rand: fixedSource{}, Dial: noDial, Brokers: openFor(messagingtest.NewBroker().Open),
		})
	})
	if got := h.rejects(h.validate(docs...)); !alike(got, refused) {
		t.Errorf("a build without the track reports\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(refused, "\n"))
	}
}

// TestBrokerWithoutClient covers the serve check for a Node that has no client for the
// protocol of an Upstream: RZ-CFG-040 at the protocol, whether a Route reaches the
// Upstream or not. What the release itself does not serve is one finding, in the words of
// that.
func TestBrokerWithoutClient(t *testing.T) {
	docs := []string{
		gateway(""), brokerDoc("orders", "kafka", "    topic: orders\n", ""), brokerDoc("idle", "mqtt", "    topic: idle\n", ""),
		brokerDoc("events", "nats", "    topic: events\n", ""), routeDoc("a", "/a", "orders", ""), routeDoc("b", "/b", "events", ""),
	}
	h := brokerHarness(t, map[v1alpha1.UpstreamProtocol]messaging.Open{v1alpha1.UpstreamProtocolNATS: messagingtest.NewBroker().Open})
	got := h.rejects(h.validate(docs...))
	if want := []string{
		"error RZ-CFG-040 Upstream/orders spec.protocol: this build has no client for the protocol kafka",
		"error RZ-CFG-040 Upstream/idle spec.protocol: this build has no client for the protocol mqtt",
	}; !alike(got, want) {
		t.Errorf("findings\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	h = newHarnessOf(t, m3Toolchain)
	res := h.validate(docs[:2]...)
	got = h.rejects(res)
	if len(got) != 2 || !strings.Contains(got[0], "spec.protocol: protocol \"kafka\" is not served by this release") || !strings.Contains(got[1], "spec.messaging: ") {
		t.Errorf("a release without the track refuses it with\n%s\nwant the protocol and messaging, once each", strings.Join(got, "\n"))
	}
}

// TestBrokerShape covers the metric label sets of broker Upstreams: each one that a Route
// reaches, and whether the Node fetches what it signs in with.
func TestBrokerShape(t *testing.T) {
	h := brokerHarness(t, openFor(messagingtest.NewBroker().Open))
	ref := func(name string) string {
		h.env.set("RURALZ_SECRET_"+name, name)
		return "{secretRef: {provider: env, name: RURALZ_SECRET_" + name + "}}"
	}
	const tls = "  tls: {}\n"
	credentials := func(c string) string { return "    topic: a\n    credentials: {" + c + "}\n" }
	h.mustCompile(h.validate(
		gateway(""), upstreamDoc("web", "127.0.0.1:9001", ""), brokerDoc("idle", "nats", "    topic: a\n", ""),
		brokerDoc("plain", "nats", "    topic: a\n", ""),
		brokerDoc("basic", "kafka", credentials("basic: {username: u, password: "+ref("PASSWORD")+", mechanism: plain}"), tls),
		brokerDoc("oauth", "kafka", credentials("oauth2: {tokenUrl: \"https://id.example.com/token\", clientId: ruralz, clientSecret: "+ref("CLIENT")+"}"), tls),
		brokerDoc("static", "kafka", credentials("sigv4: {region: eu-west-1, source: static, accessKeyId: AKIDEXAMPLE, secretAccessKey: "+ref("KEY")+"}"), tls),
		brokerDoc("instance", "kafka", credentials("sigv4: {region: eu-west-1, source: instance-metadata}"), tls),
		routeDoc("r1", "/1", "web", ""), routeDoc("r2", "/2", "plain", ""), routeDoc("r3", "/3", "basic", ""),
		routeDoc("r4", "/4", "oauth", ""), routeDoc("r5", "/5", "static", ""), routeDoc("r6", "/6", "instance", ""),
	), nil)
	want := []emit.BrokerShape{{Upstream: "basic"}, {Upstream: "instance", Fetches: true}, {Upstream: "oauth", Fetches: true}, {Upstream: "plain"}, {Upstream: "static"}}
	if got := h.meter.lastShape(t).Brokers; !reflect.DeepEqual(got, want) {
		t.Errorf("Shape.Brokers = %+v, want %+v", got, want)
	}
}
