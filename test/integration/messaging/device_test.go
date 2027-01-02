// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package messaging

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/paho"

	"github.com/ravindu-rev/ruralz/internal/testkit/faultproxy"
)

const (
	// deviceName is the Consumer of the one device that the Nodes know.
	deviceName = "meter-7"
	// keepAlive is longer than any walk. The client of the test keeps it on real time,
	// and the Node on its own.
	keepAlive = 30 * time.Minute
	// deviceListener is the listener for devices, in the list of a Gateway.
	deviceListener = `    - name: devices
      protocol: mqtt
      port: 1883
      mqtt: {authentication: device-key}
`
)

// devices returns the resources by which the device deviceName signs in with the key of r.
func (r *rig) devices() string {
	hash := sha256.Sum256([]byte(r.key))
	return fmt.Sprintf(`---
apiVersion: ruralz/v1beta1
kind: Consumer
metadata: {name: %s}
spec:
  credentials:
    apiKeys: [{name: primary, hash: "sha256:%s"}]
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: device-key}
spec:
  type: auth.api-key
  config: {header: x-api-key}
`, deviceName, hex.EncodeToString(hash[:]))
}

// device signs in to the first Node as the device deviceName, until the test ends.
func (r *rig) device() *paho.Client {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(r.t.Context(), patience)
	defer cancel()
	conn, err := new(net.Dialer).DialContext(ctx, "tcp", r.nodes[0].Addr("devices"))
	if err != nil {
		r.t.Fatal(err)
	}
	c := paho.NewClient(paho.ClientConfig{Conn: conn, PacketTimeout: patience})
	a, err := c.Connect(ctx, &paho.Connect{
		ClientID: deviceName, CleanStart: true, KeepAlive: uint16(keepAlive / time.Second),
		UsernameFlag: true, Username: deviceName, PasswordFlag: true, Password: []byte(r.key),
	})
	if err != nil {
		_ = conn.Close()
		r.t.Fatalf("the device may not sign in: %+v (%v)", a, err)
	}
	r.t.Cleanup(func() { _ = c.Disconnect(&paho.Disconnect{}) })
	return c
}

// told is what a device hears of a message.
type told struct {
	code   byte
	reason string
}

// says has the device c publish value to topic, with user properties by turns their names
// and values, and returns what it hears once the Node has answered.
func (r *rig) says(c *paho.Client, topic, value string, properties ...string) <-chan told {
	p := &paho.Publish{Topic: topic, QoS: 1, Payload: []byte(value), Properties: &paho.PublishProperties{ContentType: "application/json"}}
	for i := 0; i < len(properties); i += 2 {
		p.Properties.User.Add(properties[i], properties[i+1]) //nolint:gosec // G602: they come in pairs.
	}
	heard := make(chan told, 1)
	go func() {
		a, err := c.Publish(r.t.Context(), p)
		if a == nil {
			heard <- told{code: 0xff, reason: fmt.Sprint("no answer: ", err)}
			return
		}
		of := told{code: a.ReasonCode}
		if a.Properties != nil {
			of.reason = a.Properties.ReasonString
		}
		heard <- of
	}()
	return heard
}

// hears reports a device that hears something else than want.
func (r *rig) hears(what string, heard <-chan told, want told) {
	r.t.Helper()
	if got := comes(r, "the answer to "+what, heard); got != want {
		r.t.Errorf("%s: the device heard %#x %q, want %#x %q", what, got.code, got.reason, want.code, want.reason)
	}
}

// fleet starts a Node that takes the messages of devices for devices/<device>/<event> to
// the service that it returns, by a Route with the Policies of p.
func (r *rig) fleet(p *phases) *service {
	r.t.Helper()
	s := startService(r.t, kind{service: "127.0.1.4:0"})
	r.serve(1, fmt.Appendf(nil, `apiVersion: ruralz/v1beta1
kind: Gateway
metadata:
  name: edge
spec:
  admin:
    port: 9901
%s  listeners:
%s%s---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: service
spec:
  protocol: http
  endpoints:
    - address: %q
  connectTimeout: %s
  timeout: %s
%s---
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: devices
spec:
  match: {topic: "devices/{device}/{event}"}
  upstreams:
    - name: service
  timeout: %s
%s%s`, yaml("  ", p.gateway...), deviceListener, r.devices(), s.address, connectTimeout, unhurried, yaml("  ", p.service...),
		routeTimeout, yaml("  ", p.route...), p.more), p.env...)
	return s
}

// TestDevices runs Nodes that take the messages of devices themselves
// (docs/architecture/07-multi-protocol.md "MQTT listeners"). The protocol suite has what
// becomes of the connections.
func TestDevices(t *testing.T) {
	t.Parallel()
	t.Run("every Phase of a Route", testDevicePhases)
	t.Run("what a device is told", testAnswers)
}

// testDevicePhases: a message of a device runs the whole Route of its topic but for the
// response to a client, with the Consumer of its sign-in, and its request has the Client
// Identifier of the connection, whatever a User Property claims.
func testDevicePhases(t *testing.T) {
	r := alone(t)
	p := newPhases(t, r.top, fmt.Sprintf(`request.method == "POST" && request.scheme == "mqtt" && request.pathParams.device == consumer.name && consumer.name == %q`, deviceName))
	s := r.fleet(p)
	const order = `{"order": "o-7"}`
	heard := r.says(r.device(), "devices/"+deviceName+"/created", order, "traceparent", sentFrom, "ruralz-client-id", "forged")
	c := comes(r, "the message", s.calls)
	if got := c.Header.Values("Ruralz-Client-Id"); !slices.Equal(got, []string{deviceName}) {
		t.Errorf("the message has the Client Identifiers %q, want that of the connection, %s", got, deviceName)
	}
	if c.Method != http.MethodPost || c.RequestURI != "/devices/"+deviceName+"/created" || c.body != order {
		t.Errorf("there came %s %s with %q", c.Method, c.RequestURI, c.body)
	}
	p.came(t, c, "o-7")
	select {
	case got := <-heard:
		t.Errorf("the device heard %#x %q before its message was answered", got.code, got.reason)
	case <-time.After(10 * pollEvery):
	}
	c.answers(t, http.StatusOK)
	r.hears("the message", heard, told{})

	of := p.ran(r)
	if of.Name() != "process devices" || of.Kind().String() != "SPAN_KIND_CONSUMER" {
		t.Errorf("the message has the span %s of kind %s, want process devices of kind SPAN_KIND_CONSUMER", of.Name(), of.Kind())
	}
	if topic := of.AttrString("messaging.destination.name"); topic != "devices/"+deviceName+"/created" {
		t.Errorf("the span of the message has the topic %q", topic)
	}
	record := r.record(sentTrace)
	for name, want := range map[string]any{"listener": "devices", "route": "devices", "protocol": "mqtt", "status": 200.0, "consumer": deviceName, "auth_method": "api-key"} {
		if record[name] != want {
			t.Errorf("the access record has %s %v, want %v", name, record[name], want)
		}
	}
	for _, name := range []string{"message_attempt", "message_position"} {
		if got, ok := record[name]; ok {
			t.Errorf("the access record has %s %v, want none for a device", name, got)
		}
	}
}

// testAnswers: a device hears from the reason code of MQTT 5 what became of its message, and
// whether it may come again.
func testAnswers(t *testing.T) {
	r := alone(t)
	s := r.fleet(&phases{})
	c := r.device()
	for _, tc := range []struct {
		status int
		code   byte
	}{
		{http.StatusOK, 0x00},
		{http.StatusNoContent, 0x00},
		{http.StatusMovedPermanently, 0x83},
		{http.StatusBadRequest, 0x83},
		{http.StatusUnauthorized, 0x87},
		{http.StatusForbidden, 0x87},
		{http.StatusRequestTimeout, 0x80},
		{http.StatusTooManyRequests, 0x97},
		{http.StatusInternalServerError, 0x80},
		{http.StatusServiceUnavailable, 0x80},
	} {
		heard := r.says(c, "devices/"+deviceName+"/created", "an event")
		comes(r, "the message", s.calls).answers(t, tc.status)
		r.hears(fmt.Sprintf("a message that the service answers %d", tc.status), heard, told{code: tc.code})
	}
	r.hears("a message that no Route takes", r.says(c, "elsewhere", "an event"), told{code: 0x90, reason: "RZ-RT-001"})
	s.stop(t)
	r.hears("a message without a service", r.says(c, "devices/"+deviceName+"/created", "an event"), told{code: 0x80, reason: "RZ-UP-007"})
}

// testFromDevice: a device has its message confirmed once the broker has it, and not
// before.
func testFromDevice(t *testing.T, b *broker) {
	r := newRig(t, b, options{devices: true})
	got := b.topic(t, "measured")
	r.published("measured", got)
	c := r.device()
	b.deaf.Store(true)
	heard := r.says(c, "events/measured", "21.5", "x-tenant", "acme", "idempotency-key", "event-1")
	if m := receive(t, got); m.value != "21.5" || m.id != "event-1" || m.headers["tenant"] != "acme" {
		t.Errorf("there came %+v, want the message of the device", m)
	}
	select {
	case a := <-heard:
		t.Errorf("the device heard %#x %q before the broker has confirmed its message", a.code, a.reason)
	case <-time.After(10 * pollEvery):
	}
	b.mode(t, faultproxy.Reset{})
	b.deaf.Store(false)
	b.mode(t, faultproxy.Pass{})
	r.hears("the message", heard, told{})
	r.hears("one that the broker does not take", r.says(c, "events/"+b.refused, "21.5"), told{code: 0x80, reason: "RZ-UP-013"})
}
