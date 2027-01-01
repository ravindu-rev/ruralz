// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && unix

package testrun

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// eventIngress is what a ruralzd has to serve to read topics and to take devices.
func eventIngress() milestone.Item {
	return milestone.Item{Milestone: 4, Track: milestone.EventIngress}
}

// shop is the HTTP Upstream of messages. It refuses one whose content says refused, has no
// time for one that says busy, and has some for one that says late at its fifth attempt.
type shop struct {
	address string

	mu   sync.Mutex
	got  []string
	late int
}

// newShop starts a shop. What it keeps of a request are the method, the path, those of fields
// that it has, and the content.
func newShop(t *testing.T, fields ...string) *shop {
	t.Helper()
	s := &shop{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		content, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		line := r.Method + " " + r.URL.Path
		for _, name := range fields {
			if v := r.Header.Values(name); v != nil {
				line += " " + name + "=" + strings.Join(v, ", ")
			}
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.got = append(s.got, line+" "+string(content))
		switch says := string(content); {
		case strings.Contains(says, "refused"):
			w.WriteHeader(http.StatusUnprocessableEntity)
		case strings.Contains(says, "busy"):
			w.WriteHeader(http.StatusServiceUnavailable)
		case strings.Contains(says, "late"):
			if s.late++; s.late < 5 {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		}
	}))
	t.Cleanup(srv.Close)
	s.address = srv.Listener.Addr().String()
	return s
}

// requests returns what the shop has got.
func (s *shop) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.got)
}

// unvisited returns the address of a broker to which nobody may connect until the test ends.
func unvisited(t *testing.T, broker string) string {
	t.Helper()
	var visits atomic.Int32
	address := strings.TrimPrefix(listen(t, func(net.Conn) { visits.Add(1) }), "http://")
	t.Cleanup(func() {
		// The listener takes connections in their order, so once it closes this one it has
		// counted every other.
		c, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", address)
		if err != nil {
			t.Errorf("the listener of the broker %s does not answer: %v", broker, err)
			return
		}
		defer func() { _ = c.Close() }()
		_, _ = c.Read(make([]byte, 1))
		if n := visits.Load(); n != 1 {
			t.Errorf("somebody connected %d times to the broker %s, want nobody", n-1, broker)
		}
	})
	return address
}

// messagesBundle has an event source of each protocol whose dead letters go to a broker of
// another one, one source that skips poison and one that pauses at it, and a Route that
// publishes what a source reads. The names in capitals are addresses.
const messagesBundle = `apiVersion: ruralz/v1beta1
kind: Gateway
metadata: {name: edge}
spec:
  listeners:
    - {name: http, protocol: http, port: 8080}
  eventSources:
    - name: orders
      upstream: kafka
      topics: [shop.orders.eu, shop.returns, shop.unknown]
      group: edge
      attempts: 5
      onPoison: {action: dead-letter, upstream: rejected-orders}
    - name: stock
      upstream: nats
      stream: STOCK
      topics: ["stock.>"]
      group: edge
      onPoison: {action: dead-letter, upstream: rejected-stock}
    - name: sensors
      upstream: mqtt
      topics: ["sensors/#"]
      group: edge
      onPoison: {action: dead-letter, upstream: rejected-readings}
    - {name: offers, upstream: kafka, topics: [shop.offers], group: edge, onPoison: {action: skip}}
    - {name: alarms, upstream: mqtt, topics: ["alarms/#"], group: edge}
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata: {name: kafka}
spec: {protocol: kafka, endpoints: [{address: "KAFKA"}]}
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata: {name: nats}
spec: {protocol: nats, endpoints: [{address: "NATS"}]}
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata: {name: mqtt}
spec: {protocol: mqtt, endpoints: [{address: "MQTT"}]}
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata: {name: rejected-orders}
spec:
  protocol: nats
  endpoints: [{address: "REJECTED-ORDERS"}]
  messaging:
    topicExpression: '"rejected." + request.pathParams.region'
    headers: {tenant: '"edge of " + request.headers["tenant"]'}
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata: {name: rejected-stock}
spec:
  protocol: mqtt
  endpoints: [{address: "REJECTED-STOCK"}]
  messaging:
    topic: rejected/stock
    messageId: '"again:" + request.headers["ruralz-message-id"]'
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata: {name: rejected-readings}
spec:
  protocol: kafka
  endpoints: [{address: "REJECTED-READINGS"}]
  messaging: {topic: rejected-readings, key: request.pathParams.room}
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata: {name: returns}
spec:
  protocol: kafka
  endpoints: [{address: "RETURNS"}]
  messaging: {topic: returns, key: 'request.headers["ruralz-message-key"]'}
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata: {name: shop}
spec: {protocol: http, endpoints: [{address: "SHOP"}]}
---
apiVersion: ruralz/v1beta1
kind: Route
metadata: {name: orders}
spec: {match: {topic: "shop.orders.{region}"}, eventSources: [orders], upstreams: [{name: shop}]}
---
apiVersion: ruralz/v1beta1
kind: Route
metadata: {name: returns}
spec: {match: {topic: shop.returns}, eventSources: [orders], upstreams: [{name: returns}]}
---
apiVersion: ruralz/v1beta1
kind: Route
metadata: {name: offers}
spec: {match: {topic: shop.offers}, eventSources: [offers], upstreams: [{name: shop}]}
---
apiVersion: ruralz/v1beta1
kind: Route
metadata: {name: stock}
spec: {match: {topic: "stock.{item}.{event}"}, eventSources: [stock], upstreams: [{name: shop}]}
---
apiVersion: ruralz/v1beta1
kind: Route
metadata: {name: sensors}
spec: {match: {topic: "sensors/{room}/{kind}"}, eventSources: [sensors], upstreams: [{name: shop}]}
---
apiVersion: ruralz/v1beta1
kind: Route
metadata: {name: alarms}
spec: {match: {topic: "alarms/{room}"}, eventSources: [alarms], upstreams: [{name: shop}]}
`

// noBrokers is the line of the command on the event sources of messagesBundle.
const noBrokers = "event sources connected to no broker, which take the messages of the cases alone: alarms, offers, orders, sensors and stock\n"

// messageCases are messages with each result that a case can expect.
const messageCases = `format: ruralz.test.v1
name: messages
cases:
  - name: hands an order over
    protocol: message
    request:
      source: orders
      topic: shop.orders.eu
      key: "42"
      id: order-42
      time: 2027-01-31T08:00:00Z
      headers: {tenant: acme}
      json: {id: 42}
    expect: {result: done, status: 200, code: "", attempts: 1}
  - name: counts the stock
    protocol: message
    request: {source: stock, topic: stock.7.counted, id: count-7, time: 2027-01-31T08:00:01Z, headers: {tenant: acme}, body: "12"}
  - name: takes a temperature
    protocol: message
    request: {source: sensors, topic: sensors/kitchen/temperature, id: reading-7, headers: {content-type: text/plain, tenant: acme}, body: "21.5"}
    expect: {status: 200}
  - name: takes an order at the last of five attempts
    protocol: message
    request: {source: orders, topic: shop.orders.eu, json: {state: late}}
    expect: {result: done, status: 200, attempts: 5}
  - name: puts an order aside after five attempts
    protocol: message
    request: {source: orders, topic: shop.orders.eu, key: "44", id: order-44, headers: {tenant: acme}, json: {id: 44, state: busy}}
    expect:
      result: dead-letter
      status: 503
      attempts: 5
      deadLetter:
        topic: rejected.eu
        headers:
          Nats-Msg-Id: order-44
          content-type: application/json
          tenant: edge of acme
          ruralz-dead-letter-source: orders
          ruralz-dead-letter-topic: shop.orders.eu
          ruralz-dead-letter-status: "503"
          ruralz-dead-letter-attempts: "5"
        json: {state: busy}
  - name: puts a count aside that the shop refuses
    protocol: message
    request: {source: stock, topic: stock.8.counted, id: count-8, body: refused}
    expect:
      result: dead-letter
      status: 422
      attempts: 1
      deadLetter:
        topic: rejected/stock
        headers: {ruralz-message-id: "again:count-8", ruralz-dead-letter-source: stock}
        bodyContains: refused
  - name: puts a temperature aside that the shop refuses
    protocol: message
    request: {source: sensors, topic: sensors/kitchen/temperature, headers: {content-type: text/plain}, body: refused}
    expect:
      result: dead-letter
      deadLetter: {topic: rejected-readings, key: kitchen, headers: {content-type: text/plain, ruralz-dead-letter-source: sensors}, bodyContains: refused}
      status: 422
  - name: pauses at an order for which no dead letter can be made
    protocol: message
    request: {source: orders, topic: shop.unknown, body: "1"}
    expect: {result: pause, status: 404, code: RZ-RT-001}
  - name: skips an offer that the shop refuses
    protocol: message
    request: {source: offers, topic: shop.offers, body: refused}
    expect: {result: skip, status: 422, attempts: 1}
  - name: takes an offer that is withdrawn
    protocol: message
    request: {source: offers, topic: shop.offers, key: "9", time: 2027-01-31T08:00:02Z, "null": true}
  - name: pauses at an alarm that the shop refuses
    protocol: message
    request: {source: alarms, topic: alarms/kitchen, body: refused}
    expect: {result: pause, status: 422}
  - name: takes the next alarm
    protocol: message
    request: {source: alarms, topic: alarms/cellar, body: "on"}
  - name: publishes a return
    protocol: message
    request: {source: orders, topic: shop.returns, key: "42", json: {id: 42}}
    expect: {status: 202}
`

// messagesAt returns messagesBundle with the addresses of the shop and of the broker of the
// returns. Nobody may connect to another broker of it until the test ends.
func messagesAt(t *testing.T, shop, returns string) string {
	t.Helper()
	addresses := []string{"SHOP", shop, "RETURNS", returns}
	// The longer names come first, since a Replacer takes the first that fits.
	for _, broker := range []string{"REJECTED-ORDERS", "REJECTED-STOCK", "REJECTED-READINGS", "KAFKA", "NATS", "MQTT"} {
		addresses = append(addresses, `"`+broker+`"`, `"`+unvisited(t, broker)+`"`)
	}
	return strings.NewReplacer(addresses...).Replace(messagesBundle)
}

// TestBundleRunMessages checks the message cases of a Bundle with an event source of each
// protocol: every result, five attempts, and a dead letter to each protocol. Each message that a
// source is done with was a request as on any Node. Nobody connects to the brokers of the sources
// and of the dead letters, and the command says so, while the broker that a Route publishes to has
// its message.
func TestBundleRunMessages(t *testing.T) {
	builtRuralzd.NeedServed(t, eventIngress())
	s := newShop(t, "ruralz-topic", "ruralz-message-id", "ruralz-message-key", "ruralz-message-time", "content-type", "tenant")
	broker, returns := kafkaWith(t, "returns")
	dir := t.TempDir()
	write(t, dir, "bundle/ruralz.yaml", messagesAt(t, s.address, broker))
	code, stdout, stderr := runCases(t, nil, filepath.Join(dir, "bundle"), write(t, dir, "messages.yaml", messageCases))
	if code != command.ExitOK || !strings.Contains(stdout, "13/13 cases passed\n") {
		t.Errorf("exit %d, want 0 with every case passed\n--- stdout ---\n%s\n--- stderr ---\n%s", code, stdout, stderr)
	}
	if strings.Count(stderr, noBrokers) != 1 {
		t.Errorf("stderr does not have once %q:\n%s", noBrokers, stderr)
	}

	got := s.requests()
	for _, want := range []string{
		"POST /shop.orders.eu ruralz-topic=shop.orders.eu ruralz-message-id=order-42 ruralz-message-key=42 ruralz-message-time=2027-01-31T08:00:00Z content-type=application/json tenant=acme {\"id\":42}",
		"POST /stock.7.counted ruralz-topic=stock.7.counted ruralz-message-id=count-7 ruralz-message-time=2027-01-31T08:00:01Z tenant=acme 12",
		"POST /sensors/kitchen/temperature ruralz-topic=sensors/kitchen/temperature ruralz-message-id=reading-7 content-type=text/plain tenant=acme 21.5",
		"POST /alarms/cellar ruralz-topic=alarms/cellar on",
	} {
		if !slices.Contains(got, want) {
			t.Errorf("the shop did not get %q, but\n%s", want, strings.Join(got, "\n"))
		}
	}
	// 5 messages had one attempt and ended well, 2 had five, and 4 were refused at once.
	if len(got) != 5+2*5+4 {
		t.Errorf("the shop got %d requests, want 19:\n%s", len(got), strings.Join(got, "\n"))
	}

	if r := returns(); len(r) != 1 || string(r[0].Key) != "42" || string(r[0].Value) != `{"id":42}` {
		t.Errorf("the topic of the returns has %v, want the one of the order 42", r)
	}
}

// TestBundleRunOfAnotherBuild: a ruralz that serves no event source, beside a ruralzd that does,
// connects those of messagesBundle to no broker either, and the case for the listener runs.
func TestBundleRunOfAnotherBuild(t *testing.T) {
	builtRuralzd.NeedServed(t, eventIngress())
	dir := t.TempDir()
	write(t, dir, "bundle/ruralz.yaml", messagesAt(t, "127.0.0.1:9", "127.0.0.1:9"))
	serving := another()
	code, stdout, stderr := startCases(t, func(o *Options) { o.Serving, o.Serves = &serving, serving.Serves }, nil,
		filepath.Join(dir, "bundle"), write(t, dir, "cases.yaml", caseFileOf(oneRequest))).end()
	if code != command.ExitOK || !strings.Contains(stdout, "1/1 cases passed\n") || strings.Count(stderr, noBrokers) != 1 {
		t.Errorf("exit %d, want 0 with the case passed and %q\n--- stdout ---\n%s\n--- stderr ---\n%s", code, noBrokers, stdout, stderr)
	}
}

// devicesBundle has an MQTT listener and one over TLS, where devices sign in with a key, and a
// Route for their messages. The names in capitals are the address of the shop and the SHA-256 of
// the key.
const devicesBundle = `apiVersion: ruralz/v1beta1
kind: Gateway
metadata: {name: edge}
spec:
  listeners:
    - {name: devices, protocol: mqtt, port: 1883, mqtt: {authentication: device-key}}
    - name: devices-tls
      protocol: mqtts
      port: 8883
      tls:
        certificates:
          - name: devices
            certificate: {secretRef: {provider: file, name: /etc/ruralz/tls/tls.crt}}
            privateKey: {secretRef: {provider: file, name: /etc/ruralz/tls/tls.key}}
      mqtt: {authentication: device-key}
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: device-key}
spec: {type: auth.api-key, config: {header: x-api-key}}
---
apiVersion: ruralz/v1beta1
kind: Consumer
metadata: {name: kitchen-sensor}
spec: {credentials: {apiKeys: [{name: primary, hash: "sha256:HASH"}]}}
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: device-name}
spec: {type: headers, config: {request: {set: [{name: x-device, valueExpression: consumer.name}]}}}
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata: {name: shop}
spec: {protocol: http, endpoints: [{address: "SHOP"}]}
---
apiVersion: ruralz/v1beta1
kind: Route
metadata: {name: readings}
spec: {match: {topic: "sensors/{room}/temperature"}, policies: [{name: device-name}], upstreams: [{name: shop}]}
`

// documentedBundle has what the cases name that the documents show for devices and event sources: a
// listener where sensors sign in, and the topics of the orders, where one without an ID is poison, and
// of their events. The names in capitals are those of devicesBundle and messagesBundle.
const documentedBundle = `apiVersion: ruralz/v1beta1
kind: Gateway
metadata: {name: edge}
spec:
  listeners:
    - {name: devices, protocol: mqtt, port: 1883, mqtt: {authentication: device-key}}
  eventSources:
    - {name: orders, upstream: kafka, topics: [shop.orders], group: edge, onPoison: {action: dead-letter, upstream: rejected-orders}}
    - {name: order-events, upstream: kafka, topics: [shop.order-events], group: edge}
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: device-key}
spec: {type: auth.api-key, config: {header: x-api-key}}
---
apiVersion: ruralz/v1beta1
kind: Consumer
metadata: {name: kitchen-sensor}
spec: {credentials: {apiKeys: [{name: primary, hash: "sha256:HASH"}]}}
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: order}
spec: {type: validation.json-schema, config: {schema: {type: object, required: [id]}}}
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata: {name: kafka}
spec: {protocol: kafka, endpoints: [{address: "KAFKA"}]}
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata: {name: rejected-orders}
spec: {protocol: kafka, endpoints: [{address: "REJECTED-ORDERS"}], messaging: {topic: shop.orders.dead}}
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata: {name: shop}
spec: {protocol: http, endpoints: [{address: "SHOP"}]}
---
apiVersion: ruralz/v1beta1
kind: Route
metadata: {name: readings}
spec: {match: {topic: "sensors/{room}/temperature"}, upstreams: [{name: shop}]}
---
apiVersion: ruralz/v1beta1
kind: Route
metadata: {name: orders}
spec: {match: {topic: shop.orders}, eventSources: [orders], policies: [{name: order}], upstreams: [{name: shop}]}
---
apiVersion: ruralz/v1beta1
kind: Route
metadata: {name: order-events}
spec: {match: {topic: shop.order-events}, eventSources: [order-events], upstreams: [{name: shop}]}
`

// TestBundleRunDocumentedMessages checks that the cases that the documents show for devices and for
// event sources pass, as they are, against a Bundle that has what they name.
func TestBundleRunDocumentedMessages(t *testing.T) {
	builtRuralzd.NeedServed(t, eventIngress())
	const key = "key-of-the-sensor-in-the-kitchen"
	s, sum, dir := newShop(t, "ruralz-message-id", "partner", "unit"), sha256.Sum256([]byte(key)), t.TempDir()
	write(t, dir, "bundle/ruralz.yaml", strings.NewReplacer("REJECTED-ORDERS", unvisited(t, "REJECTED-ORDERS"), "KAFKA", unvisited(t, "KAFKA"),
		"SHOP", s.address, "HASH", hex.EncodeToString(sum[:])).Replace(documentedBundle))
	write(t, dir, "tests/secrets/sensor-7.key", key)
	write(t, dir, "tests/a.yaml", documented(t, reference, "sensors"))
	write(t, dir, "tests/b.yaml", documented(t, reference, "orders"))
	write(t, dir, "tests/c.yaml", documented(t, eventsDocument, "order-events"))
	code, stdout, stderr := runCases(t, nil, filepath.Join(dir, "bundle"), filepath.Join(dir, "tests"))
	if code != command.ExitOK || !strings.Contains(stdout, "5/5 cases passed\n") {
		t.Errorf("exit %d, want 0 with every case passed\n--- stdout ---\n%s\n--- stderr ---\n%s", code, stdout, stderr)
	}
	want := []string{
		`POST /sensors/kitchen/temperature unit=celsius {"celsius":21.5}`,
		`POST /shop.orders ruralz-message-id=0f8e7c {"id":"42","total":10}`,
		`POST /shop.order-events ruralz-message-id=parcel-service:tour-17 partner=parcel-service {"orderId":4711,"state":"shipped"}`,
	}
	if got := s.requests(); !slices.Equal(got, want) {
		t.Errorf("the shop got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// deviceCases are devices of both versions, with each answer that a listener gives to the
// device or to its message in this Bundle.
const deviceCases = `format: ruralz.test.v1
name: devices
cases:
  - name: takes the reading of a sensor
    protocol: mqtt
    request:
      topic: sensors/kitchen/temperature
      clientId: sensor-7
      username: sensor-7
      password: {file: ./sensor-7.key}
      headers: {unit: celsius}
      json: {celsius: 21.5}
    expect: {reasonCode: 0}
  - name: takes one over TLS
    protocol: mqtt
    tls: {sni: api.shop.example, caCertificate: {file: ca.pem}}
    request: {topic: sensors/cellar/temperature, password: {file: ./sensor-7.key}, body: "8.5"}
  - name: takes one of MQTT 3.1.1
    protocol: mqtt
    request: {version: "3.1.1", topic: sensors/attic/temperature, username: sensor-7, password: {file: ./sensor-7.key}, body: "30.5"}
  - name: takes one that nobody confirms
    protocol: mqtt
    request: {qos: 0, topic: sensors/garden/temperature, password: {file: ./sensor-7.key}, body: "3.5"}
  - name: refuses a sensor with a wrong key
    protocol: mqtt
    request: {topic: sensors/kitchen/temperature, username: sensor-7, password: wrong, body: "21.5"}
    expect: {connectCode: 134, reasonString: RZ-AUTH-002}
  - name: refuses one of MQTT 3.1.1 with a wrong key
    protocol: mqtt
    request: {version: "3.1.1", topic: sensors/kitchen/temperature, username: sensor-7, password: wrong, body: "21.5"}
    expect: {connectCode: 4}
  - name: refuses a topic without a Route
    protocol: mqtt
    request: {topic: sensors/kitchen/humidity, password: {file: ./sensor-7.key}, body: "40"}
    expect: {reasonCode: 144, reasonString: RZ-RT-001}
  - name: refuses a reading that the shop refuses
    protocol: mqtt
    request: {topic: sensors/kitchen/temperature, password: {file: ./sensor-7.key}, body: refused}
    expect: {reasonCode: 131, reasonString: ""}
  - name: has a reading come again that the shop has no time for
    protocol: mqtt
    request: {topic: sensors/kitchen/temperature, password: {file: ./sensor-7.key}, body: busy}
    expect: {reasonCode: 128}
  - name: closes the connection for that in MQTT 3.1.1
    protocol: mqtt
    request: {version: "3.1.1", topic: sensors/kitchen/temperature, username: sensor-7, password: {file: ./sensor-7.key}, body: busy}
    expect: {closed: true}
`

// TestBundleRunDevices checks the mqtt cases of a Bundle whose MQTT listeners have a sign-in: a
// device goes to the first mqtt listener, or with tls to the first mqtts one, signs in with its
// key, and hears what becomes of its message. The key shows nowhere.
func TestBundleRunDevices(t *testing.T) {
	builtRuralzd.NeedServed(t, eventIngress())
	const key = "key-of-the-sensor-in-the-kitchen"
	s, sum := newShop(t, "x-device", "content-type", "unit"), sha256.Sum256([]byte(key))
	// As in TestBundleRunProtocols, the certificate is valid on the clocks of both programs.
	ca, err := pki.NewCA(pki.CAOptions{NotBefore: epoch().AddDate(0, 0, -5), NotAfter: epoch().AddDate(100, 0, 0)})
	if err != nil {
		t.Fatal(err)
	}
	leaf := issue(t, ca, pki.LeafOptions{DNSNames: []string{"api.shop.example"}, Server: true})
	dir := t.TempDir()
	write(t, dir, "ca.pem", string(ca.CertPEM))
	write(t, dir, "tls.crt", string(leaf.CertPEM))
	write(t, dir, "tls.key", string(leaf.KeyPEM))
	write(t, dir, "sensor-7.key", key)
	overrides := write(t, dir, "overrides.yaml", "file:/etc/ruralz/tls/tls.crt: tls.crt\nfile:/etc/ruralz/tls/tls.key: tls.key\n")
	write(t, dir, "bundle/ruralz.yaml", strings.NewReplacer("SHOP", s.address, "HASH", hex.EncodeToString(sum[:])).Replace(devicesBundle))
	code, stdout, stderr := runCases(t, nil, filepath.Join(dir, "bundle"), "--secret-overrides", overrides, write(t, dir, "devices.yaml", deviceCases))
	if code != command.ExitOK || !strings.Contains(stdout, "10/10 cases passed\n") {
		t.Errorf("exit %d, want 0 with every case passed\n--- stdout ---\n%s\n--- stderr ---\n%s", code, stdout, stderr)
	}
	if strings.Contains(stdout+stderr, key) || strings.Contains(stderr, "event sources") {
		t.Errorf("the output has the key, or event sources that the Bundle has not:\n%s\n%s", stdout, stderr)
	}
	want := []string{
		`POST /sensors/kitchen/temperature x-device=kitchen-sensor content-type=application/json unit=celsius {"celsius":21.5}`,
		"POST /sensors/cellar/temperature x-device=kitchen-sensor 8.5",
		"POST /sensors/attic/temperature x-device=kitchen-sensor 30.5",
		"POST /sensors/garden/temperature x-device=kitchen-sensor 3.5",
		"POST /sensors/kitchen/temperature x-device=kitchen-sensor refused",
		"POST /sensors/kitchen/temperature x-device=kitchen-sensor busy",
		"POST /sensors/kitchen/temperature x-device=kitchen-sensor busy",
	}
	if got := s.requests(); !slices.Equal(got, want) {
		t.Errorf("the shop got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
