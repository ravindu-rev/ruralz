// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/listener"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The request that a message becomes, as a Node serves a Bundle with topic ingress: the Filters of the
// release in their chain, and what the Upstream gets.

// newIngress returns a Node whose Upstreams of HTTP answer with answer, and whose clients of message
// brokers talk to the broker that it returns.
func newIngress(t *testing.T, replace map[v1alpha1.PolicyType]filter.Factory, answer func(sent) reply, mods ...func(*kitOptions)) (*served, *messagingtest.Broker) {
	t.Helper()
	b := messagingtest.NewBroker()
	return newServed(t, replace, answer, append(mods, func(o *kitOptions) {
		o.brokers = map[v1alpha1.UpstreamProtocol]messaging.Open{
			v1alpha1.UpstreamProtocolKafka: b.Open, v1alpha1.UpstreamProtocolNATS: b.Open, v1alpha1.UpstreamProtocolMQTT: b.Open,
		}
	})...), b
}

// ingressEdge returns the Gateway of such a Node, with the spec lines extra. It has a listener of HTTP,
// the MQTT listener meters, whose devices the Policy device-key signs in, and the event sources that
// from names.
func ingressEdge(extra string, from ...string) string {
	spec := "  listeners:\n    - {name: public, protocol: http, port: 8080}\n    - {name: meters, protocol: mqtt, port: 1883, mqtt: {authentication: device-key}}\n"
	docs := policy("device-key", v1alpha1.PolicyTypeAuthBasic, "{}", "")
	lines := map[string]string{
		kafkaSource: "kafka, topics: [orders.created], group: shop}",
		natsSource:  "nats, topics: [\"events.>\"], group: shop-events, stream: EVENTS}",
		mqttSource:  "mqtt, topics: [\"floors/#\"], group: shop-floors}",
	}
	for i, name := range from {
		if i == 0 {
			spec += "  eventSources:\n"
		}
		protocol, _, _ := strings.Cut(lines[name], ",")
		spec += "    - {name: " + name + ", upstream: " + protocol + "-broker, topics" + strings.SplitN(lines[name], "topics", 2)[1] + "\n"
		docs += "---\n" + resource("Upstream", protocol+"-broker", "  protocol: "+protocol+"\n  endpoints: [{address: \"broker.example:9092\"}]\n")
	}
	return resource("Gateway", "edge", spec+extra) + "---\n" + docs
}

// topicRoute returns the Route name for the messages of the event source from, or of the devices where it is
// "", whose topic matches topic: it goes to the Upstream web, with the spec lines extra.
func topicRoute(name, topic, from, extra string) string {
	spec := "  match: {topic: \"" + topic + "\"}\n  upstreams: [{name: web}]\n" + extra
	if from != "" {
		spec += "  eventSources: [" + from + "]\n"
	}
	return resource("Route", name, spec)
}

// webWith returns the Upstream web with the spec lines extra.
func webWith(extra string) string {
	return resource("Upstream", "web", "  protocol: http\n  endpoints: [{address: \"10.0.0.1:8080\"}]\n"+extra)
}

// fieldsOf writes h as lines of name and value, sorted by name.
func fieldsOf(h http.Header) string {
	var b strings.Builder
	for _, k := range slices.Sorted(maps.Keys(h)) {
		for _, v := range h[k] {
			fmt.Fprintf(&b, "%s: %s\n", k, v)
		}
	}
	return b.String()
}

// TestMessageRequest covers docs/architecture/07-multi-protocol.md "A message as a request" for a message of each
// kind: its method and path, its value as the body, the fields of the Node, and what it has itself. Nothing tells
// the Upstream of a hop of HTTP, which there was none of, and of a client only for the message of a device.
func TestMessageRequest(t *testing.T) {
	n, _ := newIngress(t, nil, func(sent) reply { return reply{status: http.StatusNoContent} })
	n.apply(nil, ingressEdge("", kafkaSource, natsSource, mqttSource), webWith(""),
		topicRoute("created", "{all...}", kafkaSource+", "+natsSource, ""), topicRoute("floors", "floors/{rest...}", mqttSource, ""),
		topicRoute("state", "state/{device}", "", ""))
	defer n.resting()()

	nats := kafkaMessage("text", "Nats-Msg-Id", "m-1", "x-region", "eu")
	nats.Listener, nats.Scheme, nats.Topic, nats.Position, nats.Key = natsSource, "nats", "events.a/b%2F", "EVENTS/12", nil
	floors := kafkaMessage("21.5", "unit", "C", "unit", "K")
	floors.Listener, floors.Scheme = mqttSource, "mqtt"
	*floors.Message = ingress.Message{Topic: "floors/3//é", Value: floors.Value, Headers: floors.Headers, ContentType: "text/plain"}
	device := deviceMessage("state/7", "on", "ruralz-message-id", "own")
	secure := deviceMessage("state/7", "on")
	secure.Scheme, secure.Device.TLS = "mqtts", &filter.ConnTLS{State: &tls.ConnectionState{Version: tls.VersionTLS13}}
	null, empty := kafkaMessage("", "ruralz-client-id", "forged"), kafkaMessage("", "ruralz-message-null", "true")
	null.Value = nil
	nameless := deviceMessage("state/7", "", "ruralz-client-id", "forged", "ruralz-message-null", "true")
	nameless.Device.ClientID = ""

	for _, tt := range []struct {
		name string
		a    *ingress.Arrival
		uri  string
		body string
		want string
	}{
		{
			"of Kafka", kafkaMessage(`{"n":1}`, "content-type", "application/json", "x-region", "eu"), "/orders.created", `{"n":1}`,
			"Content-Type: application/json\nRuralz-Message-Id: orders.created/3/41\nRuralz-Message-Key: k-7\nRuralz-Message-Time: 2026-09-30T08:00:00.12Z\n" +
				"Ruralz-Topic: orders.created\nX-Region: eu\n",
		},
		{
			"of Kafka without a value", null, "/orders.created", "",
			"Ruralz-Message-Id: orders.created/3/41\nRuralz-Message-Key: k-7\nRuralz-Message-Null: true\nRuralz-Message-Time: 2026-09-30T08:00:00.12Z\n" +
				"Ruralz-Topic: orders.created\n",
		},
		{
			"of Kafka with a value of no bytes", empty, "/orders.created", "",
			"Ruralz-Message-Id: orders.created/3/41\nRuralz-Message-Key: k-7\nRuralz-Message-Time: 2026-09-30T08:00:00.12Z\nRuralz-Topic: orders.created\n",
		},
		{
			"of NATS, whose subject is one segment", nats, "/events.a%2Fb%252F", "text",
			"Nats-Msg-Id: m-1\nRuralz-Message-Id: m-1\nRuralz-Message-Time: 2026-09-30T08:00:00.12Z\nRuralz-Topic: events.a/b%2F\nX-Region: eu\n",
		},
		{
			"of MQTT, whose levels are segments", floors, "/floors/3//%C3%A9", "21.5",
			"Content-Type: text/plain\nRuralz-Topic: floors/3//é\nUnit: C\nUnit: K\n",
		},
		{
			"of a device", device, "/state/7", "on",
			"Ruralz-Client-Id: meter-7\nRuralz-Message-Id: own\nRuralz-Topic: state/7\nX-Forwarded-For: 192.0.2.7\nX-Forwarded-Proto: mqtt\n",
		},
		{
			"of a device over TLS", secure, "/state/7", "on",
			"Ruralz-Client-Id: meter-7\nRuralz-Topic: state/7\nX-Forwarded-For: 192.0.2.7\nX-Forwarded-Proto: mqtts\n",
		},
		{
			"of a device that gave no Client Identifier", nameless, "/state/7", "",
			"Ruralz-Topic: state/7\nX-Forwarded-For: 192.0.2.7\nX-Forwarded-Proto: mqtt\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got, want := n.arrives(tt.a), (ingress.Ending{Status: http.StatusNoContent, Reached: true}); got != want {
				t.Fatalf("Run() = %+v, want %+v", got, want)
			}
			s := n.one()
			trace := s.header.Get("Traceparent")
			s.header.Del("Traceparent")
			// With an empty one net/http adds none of its own.
			if s.header.Get("User-Agent") == "" {
				s.header.Del("User-Agent")
			}
			if got := fieldsOf(s.header); got != tt.want {
				t.Errorf("the Upstream gets the fields\n%s\nwant\n%s", got, tt.want)
			}
			if s.method != http.MethodPost || s.host != "10.0.0.1:8080" || s.uri != tt.uri || s.body != tt.body || s.length != int64(len(tt.body)) {
				t.Errorf("the Upstream gets %s %s from %s with %q (%d bytes), want POST %s with %q", s.method, s.uri, s.host, s.body, s.length, tt.uri, tt.body)
			}
			if len(trace) != len(firstTrace) {
				t.Errorf("the trace context is %q, want one of the Node", trace)
			}
		})
	}
}

// spelled returns name as it is, in small and capital letters, in canonical form and in mixed case.
func spelled(name string) []string {
	mixed := []byte(strings.ToLower(name))
	for i := 1; i < len(mixed); i += 2 {
		if c := mixed[i]; 'a' <= c && c <= 'z' {
			mixed[i] = c - 'a' + 'A'
		}
	}
	return []string{name, strings.ToLower(name), strings.ToUpper(name), http.CanonicalHeaderKey(name), string(mixed)}
}

// ofMessages are the fields that only the request of a message has, which the Node writes.
var ofMessages = []string{"ruralz-topic", "ruralz-message-id", "ruralz-message-key", "ruralz-message-null", "ruralz-message-time", "ruralz-client-id"}

// alike returns name as spelled does, with each "-" and with "_" in the place of all of them and of the last one.
func alike(name string) []string {
	last := strings.LastIndex(name, "-")
	return slices.Concat(spelled(name), spelled(strings.ReplaceAll(name, "-", "_")), spelled(name[:last]+"_"+name[last+1:]))
}

// TestMessageFieldsLeftOut covers the headers of a message that its request does not have
// (docs/architecture/07-multi-protocol.md "A message as a request"): those of a hop of HTTP and of its framing,
// those with which an intermediary tells of a client, those of the Node, in any letter case and also with "_" for
// "-", and those that HTTP cannot carry. Each is left out alone: what stands beside it stays, in its order.
func TestMessageFieldsLeftOut(t *testing.T) {
	type header struct{ name, value string }
	var left []header
	for _, name := range []string{
		"Connection", "Keep-Alive", "Proxy-Connection", "Proxy-Authenticate", "Proxy-Authorization", "TE", "Trailer", "Transfer-Encoding", "Upgrade",
		"Host", "Content-Length", "Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Forwarded-Port", "X-Forwarded-Prefix", "X-Forwarded-",
	} {
		for _, s := range spelled(name) {
			left = append(left, header{s, "x-own"})
		}
	}
	for _, name := range ofMessages {
		for _, s := range alike(name) {
			left = append(left, header{s, "x-own"})
		}
	}
	for _, name := range []string{"", " ", "a b", "a:b", ":path", "a\r\nb", "\x00", "é", "(a)", "a\t"} {
		left = append(left, header{name, "1"})
	}
	for _, value := range []string{"\r\n", "a\r\nX-Injected: 1", "a\nb", "\x00", "a\x7f", "\x1b[0m", " a", "a ", "\ta", " "} {
		left = append(left, header{"X-Value", value})
	}
	for _, l := range left {
		a := &ingress.Arrival{Message: &ingress.Message{Topic: "t", Headers: headersOf([]string{"x-a", "1", l.name, l.value, "X-A", "2", "x-b", ""})}}
		h, whole := messageFields(a, 1<<20, MaxFieldLines)
		id := ""
		if strings.EqualFold(l.name, headerMessageID) {
			// It says what the ID is, which is the Node's field then.
			id = "Ruralz-Message-Id: x-own\n"
		}
		if got, want := fieldsOf(h), id+"Ruralz-Topic: t\nX-A: 1\nX-A: 2\nX-B: \n"; got != want || !whole {
			t.Errorf("a message with the header %q: %q has the fields\n%s\nwant\n%s", l.name, l.value, got, want)
		}
	}
	// Names that only look like those.
	for _, name := range []string{"X-Connection", "Te-St", "Hosts", "Content-Length-Was", "X-Forwarded", "XForwarded-For", "Ruralz-Topics", "Ruralz_topics", "Ruralz-Message-Nulls", "Ruralz-Client", "Ruralz", "X-Ruralz-Topic", "Ruralz-Dead-Letter-Topic", "Via", "Expect", "Date", "Cookie"} {
		a := &ingress.Arrival{Message: &ingress.Message{Topic: "t", Headers: headersOf([]string{strings.ToLower(name), "1"})}}
		h, whole := messageFields(a, 1<<20, MaxFieldLines)
		if got, want := len(h), 2; got != want || h.Get(name) != "1" || !whole {
			t.Errorf("a message with the header %s has the fields\n%s", name, fieldsOf(h))
		}
	}
}

// TestOnlyAMessageHasItsFields covers docs/architecture/07-multi-protocol.md "A message as a request": what a client
// of HTTP sends under the name of a field that only a message has is gone before the Router, an expression or a
// Policy reads the request, and before the Upstream gets it. What only looks like such a field stays, and a Policy
// may set one.
func TestOnlyAMessageHasItsFields(t *testing.T) {
	// The Policies and the condition of the access log tell of each field that they see.
	sees := func(answer, other string) string {
		terms := make([]string, len(ofMessages))
		for i, name := range ofMessages {
			terms[i] = `"` + name + `" in request.headers`
		}
		return strings.Join(terms, " || ") + answer + other
	}
	var byField []string
	for _, name := range ofMessages {
		byField = append(byField, resource("Route", "by-"+name, "  match:\n    path: {prefix: /}\n    headers: [{name: "+name+", present: true}]\n  upstreams: [{name: web}]\n"))
	}
	n, _ := newIngress(t, nil, func(sent) reply { return reply{status: http.StatusNoContent} })
	n.apply(nil, slices.Concat(byField, []string{
		ingressEdge("  telemetry:\n    accessLog:\n      when: '!("+sees("", "")+")'\n", kafkaSource), webWith(""),
		resource("Route", "plain", "  match:\n    path: {prefix: /}\n  upstreams: [{name: web}]\n"+attached("look")),
		resource("Route", "set", "  match:\n    path: {exact: /set}\n  upstreams: [{name: web}]\n"+attached("name")),
		topicRoute("created", "orders.created", kafkaSource, attached("look")),
		policy("look", v1alpha1.PolicyTypeHeaders, `{"request":{"set":[{"name":"X-Seen","valueExpression":`+strconv.Quote(sees(" ? ", `"yes" : "no"`))+`}]}}`, ""),
		policy("name", v1alpha1.PolicyTypeHeaders, `{"request":{"set":[{"name":"ruralz-topic","value":"of the Bundle"}]}}`, ""),
	})...)
	defer n.resting()()

	// own returns the fields under which the Upstream got something that looks like one of a message.
	own := func(s sent) []string {
		var names []string
		for name, values := range s.header {
			if strings.HasPrefix(strings.ToLower(name), "ruralz") {
				names = append(names, name+": "+strings.Join(values, ", "))
			}
		}
		slices.Sort(names)
		return names
	}
	for _, name := range ofMessages {
		for _, field := range alike(name) {
			before := len(n.alog.Records())
			if res := n.do(n.request(http.MethodGet, "/orders.created", "", field, "forged", "X-Kept", "1")); res.Code != http.StatusNoContent {
				t.Fatalf("a request with the field %s is answered %d %s", field, res.Code, res.Body)
			}
			s := n.one()
			if got := own(s); got != nil || s.header.Get("X-Kept") != "1" || s.header.Get("X-Seen") != "no" {
				t.Errorf("of a request with the field %s the Upstream gets %q, X-Kept %q and X-Seen %q", field, got, s.header.Get("X-Kept"), s.header.Get("X-Seen"))
			}
			if got := n.alog.Records(); len(got) != before+1 || got[before].Route != "plain" {
				t.Errorf("a request with the field %s has the access records %+v, want one of the Route plain", field, got[before:])
			}
		}
	}

	t.Run("all at once", func(t *testing.T) {
		var fields []string
		for _, name := range ofMessages {
			for _, field := range alike(name) {
				fields = append(fields, field, "forged")
			}
		}
		n.do(n.request(http.MethodPost, "/orders.created", "x", fields...))
		if got := own(n.one()); got != nil {
			t.Errorf("the Upstream gets %q", got)
		}
	})
	t.Run("names that look like them", func(t *testing.T) {
		n.do(n.request(http.MethodGet, "/", "", "ruralz-topics", "1", "ruralz-client", "2", "ruralz-dead-letter-topic", "3", "ruralz", "4"))
		if got, want := own(n.one()), []string{"Ruralz-Client: 2", "Ruralz-Dead-Letter-Topic: 3", "Ruralz-Topics: 1", "Ruralz: 4"}; !slices.Equal(got, want) {
			t.Errorf("the Upstream gets %q, want %q", got, want)
		}
	})
	t.Run("set by a Policy", func(t *testing.T) {
		n.do(n.request(http.MethodGet, "/set", "", "ruralz-topic", "forged"))
		if got, want := own(n.one()), []string{"Ruralz-Topic: of the Bundle"}; !slices.Equal(got, want) {
			t.Errorf("the Upstream gets %q, want %q", got, want)
		}
	})
	t.Run("of a request that is refused", func(t *testing.T) {
		before := len(n.alog.Records())
		wantProblem(t, n.do(n.request(http.MethodGet, "/%00", "", "ruralz-topic", "forged")), http.StatusBadRequest, codeRejected)
		if got := n.alog.Records(); len(got) != before+1 {
			t.Errorf("%d access records, want one: its condition sees no field of a message", len(got)-before)
		}
	})
	t.Run("of a message", func(t *testing.T) {
		before := len(n.alog.Records())
		if got, want := n.arrives(kafkaMessage("v", "ruralz_client_id", "forged")), (ingress.Ending{Status: http.StatusNoContent, Reached: true}); got != want {
			t.Fatalf("Run() = %+v, want %+v", got, want)
		}
		s := n.one()
		want := []string{"Ruralz-Message-Id: orders.created/3/41", "Ruralz-Message-Key: k-7", "Ruralz-Message-Time: 2026-09-30T08:00:00.12Z", "Ruralz-Topic: orders.created"}
		if got := own(s); !slices.Equal(got, want) || s.header.Get("X-Seen") != "yes" {
			t.Errorf("the Upstream gets %q and X-Seen %q, want %q and yes", got, s.header.Get("X-Seen"), want)
		}
		if got := len(n.alog.Records()); got != before {
			t.Errorf("%d access records, want none: their condition sees the fields of the message", got-before)
		}
	})
}

// TestMessageNodeFields covers the fields of the Node and the content type: what a message does not say, and what
// HTTP cannot carry, is absent and not empty.
func TestMessageNodeFields(t *testing.T) {
	zone := time.FixedZone("somewhere", -5*3600)
	for _, tt := range []struct {
		name string
		m    ingress.Message
		want string
	}{
		{"nothing but a topic", ingress.Message{Topic: "a/b"}, "Ruralz-Topic: a/b\n"},
		{"a topic that no field can have", ingress.Message{Topic: "a\x01b", Position: "1"}, "Ruralz-Message-Id: 1\n"},
		{"a topic of other letters", ingress.Message{Topic: "straße"}, "Ruralz-Topic: straße\n"},
		{"a key of no bytes", ingress.Message{Topic: "t", Key: []byte{}}, "Ruralz-Topic: t\n"},
		{"a key that no field can have", ingress.Message{Topic: "t", Key: []byte{0, 0, 0, 7}}, "Ruralz-Topic: t\n"},
		{"a key with a space at its end", ingress.Message{Topic: "t", Key: []byte("k ")}, "Ruralz-Topic: t\n"},
		{"the ID of a publisher before the position", ingress.Message{Topic: "t", Position: "t/0/1", Headers: headersOf([]string{"NATS-MSG-ID", "m-1"})}, "Nats-Msg-Id: m-1\nRuralz-Message-Id: m-1\nRuralz-Topic: t\n"},
		{"an ID that no field can have", ingress.Message{Topic: "t", Position: "t/0/1", Headers: headersOf([]string{"Ruralz-Message-Id", "m\n1"})}, "Ruralz-Message-Id: t/0/1\nRuralz-Topic: t\n"},
		{"a time of another zone", ingress.Message{Topic: "t", Time: time.Date(2026, 9, 30, 3, 0, 0, 0, zone)}, "Ruralz-Message-Time: 2026-09-30T08:00:00Z\nRuralz-Topic: t\n"},
		{"the content type before a header", ingress.Message{Topic: "t", ContentType: "application/json", Headers: headersOf([]string{"content-type", "text/plain", "CONTENT-TYPE", "text/html"})}, "Content-Type: application/json\nRuralz-Topic: t\n"},
		{"a header in the place of a content type that no field can have", ingress.Message{Topic: "t", ContentType: "a\nb", Headers: headersOf([]string{"content-type", "text/plain"})}, "Content-Type: text/plain\nRuralz-Topic: t\n"},
		{"a content type in headers alone", ingress.Message{Topic: "t", Headers: headersOf([]string{"content-type", "text/plain"})}, "Content-Type: text/plain\nRuralz-Topic: t\n"},
	} {
		if h, whole := messageFields(&ingress.Arrival{Message: &tt.m}, 1<<20, MaxFieldLines); fieldsOf(h) != tt.want || !whole {
			t.Errorf("%s: the fields are\n%s\nwant\n%s", tt.name, fieldsOf(h), tt.want)
		}
	}
}

// TestMessageWithoutValue covers ruralz-message-null (docs/architecture/07-multi-protocol.md "A message as a
// request"): a record of Kafka without a value has it, and no other message, however empty it is.
func TestMessageWithoutValue(t *testing.T) {
	for _, tt := range []struct {
		name, scheme string
		value        []byte
		want         string
	}{
		{"a record without a value", "kafka", nil, "true"},
		{"a record of no bytes", "kafka", []byte{}, ""},
		{"a record", "kafka", []byte("v"), ""},
		{"a message of nats", "nats", nil, ""},
		{"a message of mqtt", "mqtt", nil, ""},
		{"a message of a device over TLS", "mqtts", []byte{}, ""},
	} {
		h, whole := messageFields(&ingress.Arrival{Message: &ingress.Message{Topic: "t", Value: tt.value}, Scheme: tt.scheme}, 1<<20, MaxFieldLines)
		if got := h.Get("ruralz-message-null"); got != tt.want || len(h[headerMessageNull]) > 1 || !whole {
			t.Errorf("%s has ruralz-message-null %q, want %q", tt.name, got, tt.want)
		}
	}
}

// TestClientIdentifierAsAField covers ruralz-client-id (docs/architecture/07-multi-protocol.md "MQTT listeners"): it has
// the Client Identifier that the device gave, byte for byte, where a field can have it.
func TestClientIdentifierAsAField(t *testing.T) {
	for _, tt := range []struct {
		name string
		id   string
		want string
	}{
		{"one of letters", "meter-7", "meter-7"},
		{"one of other letters", "zähler/7 links", "zähler/7 links"},
		{"none", "", ""},
		{"one with a line break", "meter\r\nx-injected: 1", ""},
		{"one with a control character", "meter\x01", ""},
		{"one that ends with a space", "meter ", ""},
	} {
		a := deviceMessage("t", "1")
		a.Device.ClientID = tt.id
		h, whole := messageFields(a, 1<<20, MaxFieldLines)
		if got := h.Get("ruralz-client-id"); got != tt.want || len(h["X-Injected"]) != 0 || !whole {
			t.Errorf("%s: the field is %q, want %q", tt.name, got, tt.want)
		}
		if _, ok := h[headerClientID]; ok != (tt.want != "") {
			t.Errorf("%s: the field is there: %t", tt.name, ok)
		}
	}
}

// TestMessageFieldsFit checks over random messages that messageFields counts as request hardening does: all
// fields are there as long as their size and number, which fieldListSize tells, are within the bounds, and where they
// are not, those that are there are still within them.
func TestMessageFieldsFit(t *testing.T) {
	r := rand.New(rand.NewPCG(7, 15)) //nolint:gosec // G404: a fixed seed makes every run check the same messages; nothing is secret.
	text := func(most int) string { return strings.Repeat("v", r.IntN(most+1)) }
	names := []string{"x-a", "X-A", "x-long-name", "content-type", "traceparent", "connection", "ruralz-topic", "a b", "b"}
	cut := 0
	for range 4000 {
		m := &ingress.Message{Topic: "t" + text(30), ContentType: text(3), Position: text(20), Key: []byte(text(9))}
		a := &ingress.Arrival{Message: m, Scheme: "kafka"}
		if r.IntN(2) == 0 {
			m.Value, a.Device = []byte("v"), &ingress.Device{ClientID: text(20)}
		}
		for range r.IntN(12) {
			m.Headers = append(m.Headers, messaging.Header{Name: names[r.IntN(len(names))], Value: text(40)})
		}
		all, whole := messageFields(a, 1<<30, 1<<30)
		if !whole {
			t.Fatal("a message does not fit any bound")
		}
		of := func(h http.Header) (int64, int) {
			size, lines := int64(0), 0
			for k, vs := range h {
				s, n := fieldSize(k, vs)
				size, lines = size+s, lines+n
			}
			return size, lines
		}
		size, lines := of(all)
		room, most := size-50+int64(r.IntN(100)), lines-2+r.IntN(4)
		got, whole := messageFields(a, room, most)
		if fits := size <= room && lines <= most; whole != fits || fits && !reflect.DeepEqual(got, all) {
			t.Fatalf("a message with %d bytes in %d fields, for which there is room for %d in %d, has\n%s(whole %t), want\n%s", size, lines, room, most, fieldsOf(got), whole, fieldsOf(all))
		}
		if s, n := of(got); s > max(room, 0) || n > max(most, 0) {
			t.Fatalf("the fields of a message have %d bytes in %d lines, more than the %d in %d that there is room for", s, n, room, most)
		}
		if !whole {
			cut++
		}
	}
	if cut < 500 || cut > 3500 {
		t.Errorf("%d of 4000 messages did not fit, which tells little", cut)
	}
}

// program returns the program of src for the place, which every test at a kit compiles itself.
func program(t *testing.T, place expr.PlaceID, src string) expr.Program {
	t.Helper()
	return celtest.Program(t, expr.Site{Place: place}, src)
}

// watched is a program that shows f what it is evaluated over.
type watched struct {
	expr.Program
	f func(v *expr.Vars)
}

// EvalBool implements expr.Program.
func (p *watched) EvalBool(v *expr.Vars) (bool, error) {
	p.f(v)
	return p.Program.EvalBool(v)
}

// TestMessageVariables covers what CEL reads of a message (docs/architecture/02-configuration-model.md
// "Variables") in match.when, in the when of a Policy and in accessLog.when: the request that the topic makes, with
// the names in match.topic as the topic has them and as the path has them, and who sent it, which nobody is for a
// message of an event source.
func TestMessageVariables(t *testing.T) {
	record := kafkaMessage("1", "X-Region", "eu")
	record.Topic, record.Position = "orders.a%b.c d", "orders/3/41"
	gone := kafkaMessage("")
	gone.Value = nil
	state := deviceMessage("state/a%b//c d", "1", "x-region", "eu")
	for _, tt := range []struct {
		name, topic          string
		a                    *ingress.Arrival
		match, policy, after string
	}{
		{
			"of an event source", "orders.{one}.{rest...}", record,
			`request.method == "POST" && request.scheme == "kafka" && request.host == "" && request.path == "/orders.a%25b.c%20d" && ` +
				`request.headers["ruralz-topic"] == "orders.a%b.c d" && request.headers["ruralz-message-id"] == "orders/3/41" && ` +
				`request.headers["ruralz-message-key"] == "k-7" && request.headers["x-region"] == "eu" && size(request.query) == 0 && ` +
				`!("ruralz-message-null" in request.headers) && !("ruralz-client-id" in request.headers) && ` +
				`source.ip == "" && source.port == 0 && source.tlsVersion == "" && now == timestamp("2026-10-01T12:00:00Z")`,
			`request.pathParams.one == "a%b" && request.rawPathParams.one == "a%25b" && request.pathParams.rest == "c d" && request.rawPathParams.rest == "c%20d" && ` +
				`route.name == "taken" && consumer == null && auth == null`,
			`route.name == "taken" && consumer == null && auth == null && source.ip == "" && response.status == 200 && response.code == ""`,
		},
		{
			"without a value", "orders.{event}", gone,
			`request.headers["ruralz-message-null"] == "true"`,
			`request.headers["ruralz-message-null"] == "true" && request.pathParams.event == "created"`,
			`request.headers["ruralz-message-null"] == "true" && response.status == 200`,
		},
		{
			"of a device", "state/{one}/{rest...}", state,
			`request.method == "POST" && request.scheme == "mqtt" && request.host == "" && request.path == "/state/a%25b//c%20d" && ` +
				`request.headers["ruralz-topic"] == "state/a%b//c d" && !("ruralz-message-id" in request.headers) && ` +
				`request.headers["ruralz-client-id"] == "meter-7" && !("ruralz-message-null" in request.headers) && ` +
				`source.ip == "192.0.2.7" && source.port == 50123 && source.tlsVersion == ""`,
			`request.pathParams.one == "a%b" && request.rawPathParams.one == "a%25b" && request.pathParams.rest == "/c d" && request.rawPathParams.rest == "/c%20d" && ` +
				`consumer.name == "meters" && consumer.tier == "gold" && auth.method == "basic"`,
			`consumer.name == "meters" && auth.method == "basic" && source.ip == "192.0.2.7" && response.status == 200`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			ran := false
			p := handlertest.Policy("p", phase.ClassTransform, "", filterFunc(func(context.Context, phase.Phase, filter.Exchange) filter.Result {
				ran = true
				return filter.Next()
			}), phase.OnRequestHeaders)
			p.When = program(t, expr.PlacePolicyWhen, tt.policy)
			rt := onTopic("taken", tt.topic, ok(), tt.a.Listener, p)
			rt.Match.When, rt.When = tt.match, program(t, expr.PlaceRouteMatchWhen, tt.match)
			spec := ingressSpec(rt)
			spec.AccessLogWhen = program(t, expr.PlaceAccessLogWhen, tt.after)
			k.publish(spec)
			if got, want := k.arrives(tt.a), (ingress.Ending{Status: http.StatusOK}); got != want {
				t.Errorf("Run() = %+v, want that match.when holds", got)
			}
			if !ran {
				t.Error("the when of the Policy does not hold")
			}
			if n := k.node.CELErrors.Value(); len(k.alog.Records()) != 1 || n != 0 {
				t.Errorf("%d records after %d errors, want that accessLog.when holds", len(k.alog.Records()), n)
			}
		})
	}
}

// TestMessagePath covers the topics that no path can have (docs/architecture/07-multi-protocol.md "A message as a
// request"): 400 RZ-RT-017 before the Router, which no later attempt changes. The records show the topic all the
// same, escaped whole. What only looks like one of them has a path.
func TestMessagePath(t *testing.T) {
	for _, tt := range []struct {
		scheme, topic, path string
		refused             bool
	}{
		{"kafka", ".", "/.", true},
		{"kafka", "..", "/..", true},
		{"kafka", "a..b", "/a..b", false},
		{"kafka", "...", "/...", false},
		{"nats", `a\b`, "/a%5Cb", true},
		{"nats", "a\x00", "/a%00", true},
		{"nats", "a\x1fb", "/a%1Fb", true},
		{"nats", "a\x7fb", "/a%7Fb", true},
		{"nats", "a/../b", "/a%2F..%2Fb", false},
		{"nats", "a%2Fb?c#d", "/a%252Fb%3Fc%23d", false},
		{"mqtt", "a/./b", "/a/./b", true},
		{"mqtt", "a/../b", "/a/../b", true},
		{"mqtt", "..", "/..", true},
		{"mqtt", "a/b/..", "/a/b/..", true},
		{"mqtt", `a/\`, "/a/%5C", true},
		{"mqtt", "a/\n", "/a/%0A", true},
		{"mqtt", "a/..b/.c", "/a/..b/.c", false},
		{"mqtt", "/a//", "//a//", false},
	} {
		t.Run(tt.scheme+" "+tt.topic, func(t *testing.T) {
			k := newKit(t)
			var asked, legs atomic.Int64
			a := kafkaMessage("1")
			a.Topic, a.Scheme, a.Listener = tt.topic, tt.scheme, map[string]string{"kafka": kafkaSource, "nats": natsSource, "mqtt": mqttSource}[tt.scheme]
			rt := onTopic("all", "{all...}", counted(&legs), a.Listener)
			rt.Match.When, rt.When = "true", &watched{program(t, expr.PlaceRouteMatchWhen, "true"), func(*expr.Vars) { asked.Add(1) }}
			k.publish(ingressSpec(rt))
			want, ran := ingress.Ending{Status: http.StatusOK}, int64(1)
			if tt.refused {
				want, ran = ingress.Ending{Status: http.StatusBadRequest, Code: codeRejected}, 0
			}
			if got := k.arrives(a); got != want || tt.refused && got.Result() != ingress.Poison {
				t.Errorf("Run() = %+v, want %+v", got, want)
			}
			if asked.Load() != ran || legs.Load() != ran {
				t.Errorf("match.when ran %d times and a leg %d times, want %d", asked.Load(), legs.Load(), ran)
			}
			if rec := k.record(); rec.Path != tt.path || rec.Code != want.Code || rec.Method != http.MethodPost {
				t.Errorf("record = %s %s %q, want POST %s %q", rec.Method, rec.Path, rec.Code, tt.path, want.Code)
			}
		})
	}
}

// sizeOf returns the size of the header section of a message, with its path and these fields given as name and value,
// as docs/architecture/03-data-plane.md "Listeners and protocols" counts it.
func sizeOf(scheme, path string, fields ...string) int64 {
	n := int64(len(":method") + len("POST") + 32 + len(":scheme") + len(scheme) + 32 + len(":authority") + 32 + len(":path") + len(path) + 32)
	for i := 0; i+1 < len(fields); i += 2 {
		n += int64(len(fields[i]) + len(fields[i+1]) + 32)
	}
	return n
}

// TestMessageHeaderLimit covers limits.maxRequestHeaderBytes and the 256 field lines for a message, which hold for
// its path and every field of its request, those of the Node included: what is over them is 431 RZ-RT-002, and
// nothing has read it by then, neither match.when nor the Route. A snapshot with a lower limit holds for the next
// attempt of a message that an earlier one let through.
func TestMessageHeaderLimit(t *testing.T) {
	source, gone := kafkaMessage("1", "x-region", "eu"), kafkaMessage("")
	gone.Value = nil
	device := deviceMessage("state/7", "1", "x-region", "eu")
	// The topic and the Client Identifier take one line each.
	lines := make([]string, 0, 2*MaxFieldLines)
	for i := range MaxFieldLines - 2 {
		lines = append(lines, "x-l", strconv.Itoa(i))
	}
	for _, tt := range []struct {
		name string
		a    *ingress.Arrival
		// at is the limit that the message just fits, and lower one that it does not.
		at, lower int64
	}{
		{
			name: "of an event source", a: source,
			at: sizeOf("kafka", "/orders.created", headerTopic, source.Topic, headerMessageID, source.Position, headerMessageKey, "k-7",
				headerMessageTime, "2026-09-30T08:00:00.12Z", "X-Region", "eu"),
		},
		{
			name: "without a value", a: gone,
			at: sizeOf("kafka", "/orders.created", headerTopic, gone.Topic, headerMessageID, gone.Position, headerMessageKey, "k-7",
				headerMessageNull, "true", headerMessageTime, "2026-09-30T08:00:00.12Z"),
		},
		{name: "of a device", a: device, at: sizeOf("mqtt", "/state/7", headerTopic, "state/7", headerClientID, "meter-7", "X-Region", "eu")},
		{name: "with 256 field lines", a: deviceMessage("t", "1", lines...), at: 64 << 10, lower: -1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			var asked, legs atomic.Int64
			serve := func(limit int64) {
				rt := onTopic("all", "{all...}", counted(&legs), tt.a.Listener)
				rt.Match.When, rt.When = "true", &watched{program(t, expr.PlaceRouteMatchWhen, "true"), func(*expr.Vars) { asked.Add(1) }}
				spec := ingressSpec(rt)
				spec.Limits.MaxRequestHeaderBytes = limit
				k.publish(spec)
			}
			serve(tt.at)
			if got, want := k.arrives(tt.a), (ingress.Ending{Status: http.StatusOK}); got != want || asked.Load() != 1 || legs.Load() != 1 {
				t.Fatalf("Run() at the limit = %+v after %d evaluations of match.when, want %+v after one", got, asked.Load(), want)
			}
			if tt.lower < 0 {
				tt.a.Headers = append(tt.a.Headers, messaging.Header{Name: "x-l"})
			} else {
				serve(tt.at - 1)
			}
			if got, want := k.arrives(tt.a), (ingress.Ending{Status: 431, Code: codeHeaderTooLarge}); got != want || got.Result() != ingress.Poison {
				t.Errorf("Run() over the limit = %+v, want %+v", got, want)
			}
			if asked.Load() != 1 || legs.Load() != 1 {
				t.Errorf("match.when ran %d times and a leg %d times, want neither for the refused message", asked.Load()-1, legs.Load()-1)
			}
			if recs := k.alog.Records(); len(recs) != 2 || recs[1].Code != codeHeaderTooLarge || recs[1].Route != unmatchedRoute {
				t.Errorf("records = %+v, want one of the refusal", recs)
			}
		})
	}
}

// TestRefusedMessageIsReadInPart covers what accessLog.when may read of a message that is refused for its header
// section, which is what it may read of such a request of HTTP: as much as net/http takes of any, 256 KiB with the
// path and 500 fields, however much the message has.
func TestRefusedMessageIsReadInPart(t *testing.T) {
	many := make([]string, 0, 4000)
	for range cap(many) / 2 {
		many = append(many, "x-m", "1")
	}
	for _, tt := range []struct {
		name string
		a    *ingress.Arrival
		// last says that there is room for the field x-last behind the large one.
		last bool
	}{
		{"a large field", kafkaMessage("1", "x-large", strings.Repeat("v", 1<<20), "x-last", "1"), true},
		{"many fields", kafkaMessage("1", append(many, "x-last", "1")...), false},
		{"a topic that takes all the room", func() *ingress.Arrival {
			a := kafkaMessage("1", "x-last", "1")
			a.Topic, a.Scheme, a.Listener = strings.Repeat("s", 1<<20), "nats", natsSource
			return a
		}(), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			read := 0
			spec := ingressSpec(onTopic("all", "{all...}", ok(), tt.a.Listener))
			// The largest limit that a Gateway can have is the ceiling itself.
			spec.Limits.MaxRequestHeaderBytes = listener.MaxHeaderBytes
			spec.AccessLogWhen = &watched{program(t, expr.PlaceAccessLogWhen, `response.code == "RZ-RT-002" && route == null`), func(v *expr.Vars) {
				read++
				size, lines := sizeOf(v.Request.Scheme, v.Request.Path), 0
				for name, vs := range v.Request.Header {
					s, n := fieldSize(name, vs)
					size, lines = size+s, lines+n
				}
				if size > listener.MaxHeaderBytes || lines > http.DefaultMaxHeaderValueCount {
					t.Errorf("the condition reads %d bytes in %d fields, more than of any request", size, lines)
				}
				if got := v.Request.Header.Get("X-Last") != ""; got != tt.last {
					t.Errorf("the condition reads the last field: %t, want %t", got, tt.last)
				}
			}}
			k.publish(spec)
			if got, want := k.arrives(tt.a), (ingress.Ending{Status: 431, Code: codeHeaderTooLarge}); got != want {
				t.Errorf("Run() = %+v, want %+v", got, want)
			}
			if rec := k.record(); read != 1 || rec.Code != codeHeaderTooLarge || len(rec.Path) > listener.MaxHeaderBytes {
				t.Errorf("the condition ran %d times, and the record has the code %q and a path of %d bytes", read, rec.Code, len(rec.Path))
			}
		})
	}
}

// bodyPolicy returns the Policy name, which shows f the message in onRequestBody.
func bodyPolicy(name string, f func(ctx context.Context, m filter.Message)) *snapshot.Policy {
	return handlertest.Policy(name, phase.ClassTransform, "", filterFunc(func(ctx context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
		f(ctx, x.Message())
		return filter.Next()
	}), phase.OnRequestBody)
}

// TestMessageBody covers the body of a message, its value: Policies read the bytes where the caller has them, which has
// reserved them, so nothing is copied and nothing reserved twice. What a Policy writes in their place has its own room
// and goes to the Upstream, and the message is as it was.
func TestMessageBody(t *testing.T) {
	const value, written = `{"n":1}`, `{"n":2,"more":true}`
	for _, tt := range []struct {
		name     string
		replaced bool
		want     string
	}{{"read by two Policies", false, value}, {"replaced between them", true, written}} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			a := kafkaMessage(value)
			mine := a.Value
			reads := 0
			read := func(ctx context.Context, m filter.Message) {
				b, err := m.Body(ctx)
				if err != nil {
					t.Errorf("Body: %v", err)
					return
				}
				if reads++; reads == 1 || !tt.replaced {
					if string(b) != value || &b[0] != &mine[0] || k.budget.Used() != 0 {
						t.Errorf("the Policy reads %q with %d bytes reserved, want the caller's own bytes and no reservation", b, k.budget.Used())
					}
				} else if string(b) != written || k.budget.Used() < int64(len(written)) {
					t.Errorf("the Policy reads %q with %d bytes reserved, want %q with its room", b, k.budget.Used(), written)
				}
			}
			ps := []*snapshot.Policy{bodyPolicy("first", read), bodyPolicy("write", func(ctx context.Context, m filter.Message) {
				if !tt.replaced {
					return
				}
				if err := m.SetBody(ctx, []byte(written)); err != nil {
					t.Errorf("SetBody: %v", err)
				}
			}), bodyPolicy("last", read)}
			rt := onTopic("all", "{all...}", upstreamSays(func(_ context.Context, o *snapshot.Outbound) (int, error) {
				r, err := o.Body.Open()
				if err != nil {
					return 0, err
				}
				b, err := io.ReadAll(r)
				if _ = r.Close(); err != nil || string(b) != tt.want || o.Body.ContentLength() != int64(len(tt.want)) {
					t.Errorf("the leg gets %q of %d bytes (%v), want %q", b, o.Body.ContentLength(), err, tt.want)
				}
				return http.StatusOK, nil
			}), kafkaSource, ps...)
			rt.Body = snapshot.BodyNeeds{RequestGate: true}
			s := k.publish(ingressSpec(rt))
			if got, want := k.arrives(a), (ingress.Ending{Status: http.StatusOK}); got != want || reads != 2 {
				t.Errorf("Run() = %+v after %d reads, want %+v after two", got, reads, want)
			}
			if string(a.Value) != value || &a.Value[0] != &mine[0] {
				t.Errorf("the message has the value %q behind the attempt, want its own", a.Value)
			}
			k.idle(s)
		})
	}
}

// TestMessageBodyLimit covers limits.maxRequestBodyBytes for a message: a value over it is 413 RZ-RT-003, and poison,
// whether a Policy reads the body or not, and however little room the Node has.
func TestMessageBodyLimit(t *testing.T) {
	for _, gated := range []bool{false, true} {
		k := newKit(t)
		var legs atomic.Int64
		rt := onTopic("all", "{all...}", counted(&legs), kafkaSource)
		rt.Body = snapshot.BodyNeeds{RequestGate: gated}
		spec := ingressSpec(rt)
		spec.Limits.MaxRequestBodyBytes = 8
		k.publish(spec)
		if got, want := k.arrives(kafkaMessage("12345678")), (ingress.Ending{Status: http.StatusOK}); got != want {
			t.Errorf("gated %t: Run() at the limit = %+v, want %+v", gated, got, want)
		}
		k.budget.SetExternal(k.budget.Total())
		if got, want := k.arrives(kafkaMessage("123456789")), (ingress.Ending{Status: 413, Code: codeBodyTooLarge}); got != want || got.Result() != ingress.Poison {
			t.Errorf("gated %t: Run() over the limit = %+v, want %+v", gated, got, want)
		}
		if legs.Load() != 1 {
			t.Errorf("gated %t: %d messages reached the Upstream, want the first", gated, legs.Load())
		}
	}
}

// TestMessageTrace covers the trace context of a message (docs/architecture/07-multi-protocol.md "A message as a
// request"): the headers decide as those of a client do, in any letter case, and the request goes on in that trace.
func TestMessageTrace(t *testing.T) {
	const trace = "0af7651916cd43dd8448eb211c80319c"
	for name, state := range map[string]string{"traceparent": "tracestate", "TRACEPARENT": "TRACESTATE", "Traceparent": "Tracestate", "traceParent": "traceState"} {
		n, _ := newIngress(t, nil, func(sent) reply { return reply{status: http.StatusNoContent} })
		n.apply(nil, ingressEdge("", kafkaSource), webWith(""), topicRoute("created", "{all...}", kafkaSource, ""))
		n.arrives(kafkaMessage("1", name, "00-"+trace+"-b7ad6b7169203331-01", state, "vendor=1"))
		s := n.one()
		if got := s.header.Values("Tracestate"); !slices.Equal(got, []string{"vendor=1"}) {
			t.Errorf("%s: the Upstream gets the trace state %q, want that of the message", name, got)
		}
		if got := s.header.Get("Traceparent"); !strings.HasPrefix(got, "00-"+trace+"-") || !strings.HasSuffix(got, "-01") || strings.Contains(got, "b7ad6b7169203331") {
			t.Errorf("%s: the Upstream gets the trace context %q, want that of the trace under another span", name, got)
		}
		if rec := n.last(); hex.EncodeToString(rec.TraceID[:]) != trace || !rec.Sampled {
			t.Errorf("%s: the record has the trace %x (sampled %t), want %s", name, rec.TraceID, rec.Sampled, trace)
		}
	}
}

// TestMessageIsNoCall checks that what a message says of itself makes no call, session or preflight of it: a content type
// of gRPC, an Upgrade or an Origin. The Route for HTTP takes it, and a refusal counts under the protocol of the source.
func TestMessageIsNoCall(t *testing.T) {
	headers := []string{
		"content-type", "application/grpc", "upgrade", "websocket", "connection", "upgrade", "sec-websocket-key", "a", "origin", "https://a.example",
		"access-control-request-method", "PUT", "x-http-method-override", "GET",
	}
	k := newKit(t)
	var legs atomic.Int64
	k.publish(ingressSpec(onTopic("created", "orders.{event}", counted(&legs), kafkaSource)))
	if got, want := k.arrives(kafkaMessage("1", headers...)), (ingress.Ending{Status: http.StatusOK}); got != want || legs.Load() != 1 {
		t.Errorf("Run() = %+v, want %+v", got, want)
	}
	other := kafkaMessage("1", headers...)
	other.Topic = "refunds"
	if got, want := k.arrives(other), (ingress.Ending{Status: http.StatusNotFound, Code: codeNoRoute}); got != want || got.Result() != ingress.Poison {
		t.Errorf("Run() without a Route = %+v, want %+v", got, want)
	}
	if got, want := k.plan.ListenerHandles(kafkaSource).Requests.Events(), []handlertest.ListenerRequest{
		{Protocol: emit.ProtoKafka, Status: 200, Origin: emit.OriginUpstream}, {Protocol: emit.ProtoKafka, Status: 404, Origin: emit.OriginNode},
	}; !slices.Equal(got, want) {
		t.Errorf("the event source has counted %+v, want %+v", got, want)
	}
}
