// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/otlpsink"
	pkiTest "github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
)

// collector starts an OTLP collector and returns it with the part of a
// configuration file that exports to it.
func collector(t *testing.T) (sink *otlpsink.Sink, telemetry string) {
	t.Helper()
	ca, err := pkiTest.NewCA(pkiTest.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Server("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	serverTLS, err := leaf.ServerTLS(nil)
	if err != nil {
		t.Fatal(err)
	}
	// A replica exports once more as it stops, which is after the test's
	// context ended.
	sink, err = otlpsink.Start(context.WithoutCancel(t.Context()), otlpsink.Config{TLS: serverTLS})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sink.Close() })
	caFile := filepath.Join(t.TempDir(), "collector-ca.crt")
	if err := os.WriteFile(caFile, ca.CertPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return sink, "telemetry:\n  otlp:\n    endpoint: https://" + sink.Addr() + "\n    caFile: " + caFile + "\n"
}

// flush exports the spans the replica recorded so far. A test does so before
// it moves the clock: a step starts the export of those queued, which the
// same clock bounds, and so may end it.
func (n *node) flush(t *testing.T) {
	t.Helper()
	if err := n.r.rt.Tracer().ForceFlush(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// spansOf exports what the replica n recorded and returns every span sink
// has of it.
func spansOf(t *testing.T, sink *otlpsink.Sink, n *node) []otlpsink.Span {
	t.Helper()
	n.flush(t)
	return sink.FindSpans(func(s otlpsink.Span) bool {
		id, _ := otlpsink.ResourceAttr(s.Resource, "service.instance.id")
		return otlpsink.ValueString(id) == n.r.id
	})
}

// TestRESTSpans: with telemetry.otlp set, a replica exports one SERVER span
// for each request of the REST API. A request that a follower forwards is
// one trace, the client's: the leader's span is under the follower's, and
// that under the client's, and the ID of the trace is the request's. No
// span tells the path, the query, a credential or the user of a request,
// and a file of Ruralz Console has none.
func TestRESTSpans(t *testing.T) {
	const caller, rollout = "00f067aa0ba902b7", "01JZ5N3K9W2X8Y7V6T5S4R3Q2P"
	sink, telemetry := collector(t)
	h := newHarness(t)
	n1 := h.firstServe(telemetry)
	b := h.bootstrap(t, n1)
	n1.flush(t) // the joining replica moves the clock
	n2 := h.follower(t, n1, telemetry)
	for _, n := range []*node{n1, n2} {
		if rep := n.client(t).call(http.MethodGet, "/console/", nil, nil); rep.status != http.StatusOK {
			t.Fatalf("Ruralz Console = %d", rep.status)
		}
	}
	// A request counts once the same replica led before and after it.
	var leader, follower *node
	var trace string
	for i := 1; ; i++ {
		waitFor(t, "a leader", func() bool { return n1.leads() != n2.leads() })
		if leader, follower = n1, n2; n2.leads() {
			leader, follower = n2, n1
		}
		trace = fmt.Sprintf("%032x", i)
		rep := follower.client(t).call(http.MethodGet, "/api/v1/rollouts/"+rollout+"?note=s3cret", nil, with(bearer(b.adminToken), "Traceparent", "00-"+trace+"-"+caller+"-01"))
		if (rep.status != http.StatusNotFound || !leader.leads() || follower.leads()) && i < 20 {
			continue
		}
		var doc struct {
			RequestID string `json:"requestId"`
		}
		if rep.json(t, &doc); rep.code() != "RZ-CP-025" || doc.RequestID != trace {
			t.Fatalf("a Rollout that is not there = %d %s", rep.status, rep.body)
		}
		break
	}
	spans := map[*node]otlpsink.Span{}
	for n, all := range map[*node][]otlpsink.Span{leader: spansOf(t, sink, leader), follower: spansOf(t, sink, follower)} {
		for _, s := range all {
			if s.TraceID() == trace {
				spans[n] = s
			}
		}
		waitFor(t, "a span of every request the replica counts", func() bool {
			h.clk.Advance(time.Second)
			_, text := n.admin(t, "/metrics", true)
			set, err := promtext.Parse(strings.NewReader(text))
			return err == nil && int(set.Sum(catalog.ControlAPIRequestsTotal, nil)) == len(all) && len(all) > 0
		})
	}
	outer, inner := spans[follower], spans[leader]
	if outer.ParentSpanID() != caller || inner.ParentSpanID() != outer.SpanID() || inner.SpanID() == "" {
		t.Errorf("the follower's span %s is under %q, and the leader's under %q", outer.SpanID(), outer.ParentSpanID(), inner.ParentSpanID())
	}
	address, port, _ := strings.Cut(follower.r.lns[0].Addr().String(), ":")
	for replica, s := range map[string]otlpsink.Span{"follower": outer, "leader": inner} {
		if s.Name() != "GET /api/v1/rollouts/{id}" || s.Kind().String() != "SPAN_KIND_SERVER" {
			t.Errorf("the %s's span is the %s %q", replica, s.Kind(), s.Name())
		}
		for key, want := range map[string]string{
			"http.route": "/api/v1/rollouts/{id}", catalog.AttrOperation: "rollouts.get", "http.request.method": "GET", "url.scheme": "https",
			"http.response.status_code": "404", catalog.AttrCode: "RZ-CP-025", "error.type": "",
			"server.address": address, "server.port": port, "client.address": "127.0.0.1", "client.port": outer.AttrString("client.port"),
			"user_agent.original": "Go-http-client/1.1", "network.protocol.version": "1.1",
		} {
			if got := s.AttrString(key); got != want {
				t.Errorf("the %s's span has the %s %q, want %q", replica, key, got, want)
			}
		}
	}
	for _, s := range sink.Spans() {
		for _, kv := range s.Proto.GetAttributes() {
			v := otlpsink.ValueString(kv.GetValue())
			for _, secret := range []string{b.adminToken, password, "s3cret", rollout, "root"} {
				if strings.Contains(v, secret) {
					t.Errorf("%s of the span %q tells %q", kv.GetKey(), s.Name(), secret)
				}
			}
		}
	}
}
