// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package messaging

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
	"github.com/ravindu-rev/ruralz/internal/testkit/otlpsink"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginartifact"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// The trace context of a message whose trace is recorded.
const (
	sentTrace = "4bf92f3577b34da6a3ce929d0e0e4736"
	sentSpan  = "00f067aa0ba902b7"
	sentFrom  = "00-" + sentTrace + "-" + sentSpan + "-01"
)

// phases has a Policy in every Phase of a Route that takes messages
// (docs/architecture/07-multi-protocol.md "Filter Chain applicability per protocol").
type phases struct {
	sink *otlpsink.Sink
	// gateway, route and service are lines for the specs of the Gateway, of the Route and
	// of its Upstream, more has the Policies, and env what the Node needs for them.
	gateway, route, service []string
	more                    string
	env                     []string
}

// filters are the spans of the Policies of phases in their order. What its Policies have
// for the response to a client never runs, since a message has no client.
func (*phases) filters() []string {
	return []string{
		"ph-rule onRequestHeaders", "ph-headers onRequestHeaders", "ph-value onRequestBody", "ph-route onRoute",
		"ph-leg onUpstreamRequest", "ph-leg onUpstreamResponseHeaders", "ph-answer onUpstreamResponseBody",
	}
}

// newPhases returns phases for Nodes of top. rule is what the first Policy asks of a
// message.
func newPhases(t *testing.T, top *topology.Topology, rule string) *phases {
	t.Helper()
	sink, err := top.StartOTLPSink(otlpsink.Config{})
	if err != nil {
		t.Fatal(err)
	}
	guest := pluginhosttest.NewGuest()
	guest.Phase("rz_on_route", nil, pluginhosttest.I32Const(0))
	image, env := pushPlugin(t, top, guest.Encode())
	return &phases{
		sink: sink, env: env,
		gateway: []string{fmt.Sprintf("telemetry: {otlp: {endpoint: %q}, traceSampling: 1}", sink.URL())},
		route:   []string{"policies: [{name: ph-rule}, {name: ph-headers}, {name: ph-value}, {name: ph-route}]"},
		service: []string{"policies: [{name: ph-leg}, {name: ph-answer}]"},
		more: fmt.Sprintf(`---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: ph-rule}
spec:
  type: authz.cel
  config: {rule: %q}
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: ph-headers}
spec:
  type: headers
  config:
    request:
      set: [{name: x-phase-headers, value: route}]
    response:
      set: [{name: x-phase-response, value: route}]
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: ph-value}
spec:
  type: transform.request
  config:
    set:
      - {target: header, name: x-phase-value, valueExpression: request.body.order}
---
apiVersion: ruralz/v1beta1
kind: Plugin
metadata: {name: ph-guest}
spec:
  image: %q
  abi: ruralz.plugin.v1
  phases: [onRoute]
  capabilities: []
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: ph-route}
spec:
  type: plugin
  plugin: ph-guest
  config: {}
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: ph-leg}
spec:
  type: headers
  config:
    request:
      set: [{name: x-phase-leg, value: upstream}]
    response:
      set: [{name: x-phase-answer, value: upstream}]
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: ph-answer}
spec:
  type: transform.response
  config:
    set:
      - {target: header, name: x-phase-body, valueExpression: '"upstream"'}
`, rule, image),
	}
}

// came reports what the Policies have not done to c, the request that a message of
// phases became with an order as its value.
func (*phases) came(t *testing.T, c *call, order string) {
	t.Helper()
	for name, want := range map[string]string{"X-Phase-Headers": "route", "X-Phase-Value": order, "X-Phase-Leg": "upstream"} {
		if got := c.Header.Get(name); got != want {
			t.Errorf("the request has %s %q, want %q", name, got, want)
		}
	}
	if from := c.Header.Get("Traceparent"); !strings.HasPrefix(from, "00-"+sentTrace+"-") || from == sentFrom {
		t.Errorf("the request has the trace context %q, want another span of %s", from, sentTrace)
	}
}

// ran waits for the spans of the message with the trace context sentFrom, reports other
// Filters than those of phases, and returns the span of the message.
func (p *phases) ran(r *rig) otlpsink.Span {
	r.t.Helper()
	want := p.filters()
	r.pass("the spans of the message", func() bool { return len(p.sink.Trace(sentTrace)) >= len(want)+2 })
	var (
		of  otlpsink.Span
		got []string
	)
	for _, s := range p.sink.Trace(sentTrace) {
		if s.ParentSpanID() == sentSpan {
			of = s
		}
		if policy, ok := strings.CutPrefix(s.Name(), catalog.SpanFilterPrefix); ok {
			got = append(got, policy+" "+s.AttrString(catalog.AttrPhase))
		}
	}
	if !slices.Equal(got, want) {
		r.t.Errorf("the Filters ran as\n  %q\nwant\n  %q\ntrace:\n%s", got, want, p.sink.FormatTree(sentTrace))
	}
	return of
}

// pushPlugin signs guest, pushes it to a registry that the Nodes of top trust, and returns
// its reference and what a Node needs to run it.
func pushPlugin(t *testing.T, top *topology.Topology, guest []byte) (image string, env []string) {
	t.Helper()
	reg := ociregistry.Start(t, ociregistry.Options{})
	if err := top.TrustCA(reg.CA().CertPEM); err != nil {
		t.Fatal(err)
	}
	repo, err := signing.NewRepository(signing.Reference{Registry: reg.Host(), Repository: "acme/plugins"}, signing.RegistryOptions{RootCAs: reg.RootCAs()})
	if err != nil {
		t.Fatal(err)
	}
	key := signingtest.NewKey(t)
	md := pluginartifact.Push(t.Context(), t, repo, guest, pluginartifact.Options{Sign: key})
	dir := t.TempDir()
	trust := filepath.Join(dir, "trust.yaml")
	for path, text := range map[string]string{filepath.Join(dir, "plugins.pem"): string(key.PublicKeyPEM(t)), trust: "plugins:\n  keys: [plugins.pem]\n"} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return reg.Host() + "/acme/plugins@" + md.Digest.String(), []string{setting.EnvTrustPolicyFile + "=" + trust}
}

// testSourcePhases: a message runs the whole Route of its topic but for the response to a
// client, in the trace of its publisher and with one access record.
func testSourcePhases(t *testing.T, b *broker) {
	r := &intake{rig: meet(t, b), s: startService(t, b.kind)}
	p := newPhases(t, r.top, fmt.Sprintf(`request.method == "POST" && request.scheme == %q && request.pathParams.event == "created"`, b.protocol))
	r.opens(source{name: "phases", gateway: p.gateway, route: p.route, service: p.service, more: p.more, env: p.env})
	topic := b.of("phases", "created")
	r.begins(topic)
	earlier, _ := r.s.probed("")
	b.publish(t, message{topic: topic, value: `{"order": "o-7"}`, id: "event-1", headers: map[string]string{"content-type": "application/json", "traceparent": sentFrom}})
	c := r.wants(`{"order": "o-7"}`)
	p.came(t, c, "o-7")
	c.answers(t, http.StatusOK)

	of := p.ran(r.rig)
	attributes := map[string]string{
		"messaging.system": b.protocol, "messaging.operation.name": "process", "messaging.operation.type": "process",
		"messaging.destination.name": topic, "messaging.message.id": "event-1", "messaging.consumer.group.name": "phases",
	}
	at := b.position("phases", topic, earlier)
	if b.protocol == "kafka" {
		attributes["messaging.destination.partition.id"] = "0"
		attributes["messaging.kafka.offset"] = at[strings.LastIndex(at, "/")+1:]
	}
	if of.Name() != "process orders" || of.Kind().String() != "SPAN_KIND_CONSUMER" {
		t.Errorf("the message has the span %s of kind %s, want process orders of kind SPAN_KIND_CONSUMER", of.Name(), of.Kind())
	}
	for name, want := range attributes {
		if got := of.AttrString(name); got != want {
			t.Errorf("the span of the message has %s %q, want %q", name, got, want)
		}
	}
	record := r.record(sentTrace)
	for name, want := range map[string]any{
		"listener": "orders", "route": "orders", "protocol": b.protocol, "status": 200.0, "message_attempt": 1.0, "message_position": at,
	} {
		if got, ok := record[name]; got != want && (ok || want != "") {
			t.Errorf("the access record has %s %v, want %v", name, got, want)
		}
	}
	r.counted("done", 1)
}

// record returns the one access record of trace.
func (r *rig) record(trace string) map[string]any {
	r.t.Helper()
	var of []map[string]any
	r.pass("the access record of the message", func() bool {
		of = slices.DeleteFunc(r.records("access"), func(one map[string]any) bool { return one["trace_id"] != trace })
		return len(of) > 0
	})
	if len(of) > 1 {
		r.t.Errorf("the message has %d access records, want one: %v", len(of), of)
	}
	return of[0]
}
