// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package telemetry

import (
	"bufio"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/otlpsink"
)

var update = flag.Bool("update", false, "rewrite the golden files under testdata")

// fixedShape is the registry of the name identity gate: two listeners for
// requests and one for devices, an event source that reads from NATS, three Routes (one
// cached, one with GraphQL sessions, one an AI Route with a Semantic Cache), two
// Upstreams and Policies at each scope, so that every family has a series.
func fixedShape() emit.Shape {
	mini := emit.AICallShape{Provider: "openai-prod", Model: "gpt-4.1-mini", Currency: "USD"}
	claude := emit.AICallShape{Provider: "anthropic-prod", Model: "claude-sonnet-4-5", Currency: "USD"}
	return emit.Shape{
		Listeners: []string{"http", "https", "devices", "events"},
		Routes:    []string{"orders", "stock", "users"},
		Upstreams: []string{"orders-v1", "stock-v1", "order-events"},
		Brokers:   []emit.BrokerShape{{Upstream: "order-events", Fetches: true}},

		DeviceListeners: []string{"devices"},
		EventSources:    []emit.EventSourceShape{{Name: "events", Protocol: emit.ProtoNATS}},
		Policies: []emit.PolicyShape{
			{Name: "cors-default", Type: "cors", Scopes: phase.Scopes(phase.ScopeGateway), Phases: phase.Of(phase.OnRequestHeaders, phase.OnResponse), Gateway: true},
			{Name: "jwt-default", Type: "auth.jwt", Scopes: phase.Scopes(phase.ScopeGateway), Phases: phase.Of(phase.OnRequestHeaders), Codes: []string{"RZ-AUTH-001"}, Gateway: true},
			{Name: "per-tenant", Type: "ratelimit", Scopes: phase.Scopes(phase.ScopeRoute), Phases: phase.Of(phase.OnRequestHeaders)},
			{Name: "orders-cache", Type: "cache", Scopes: phase.Scopes(phase.ScopeRoute), Phases: phase.Of(phase.OnRequestHeaders, phase.OnResponse)},
			{Name: "tenant", Type: "plugin", Plugin: "tenant-header", Scopes: phase.Scopes(phase.ScopeRoute), Phases: phase.Of(phase.OnRequestHeaders)},
			{Name: "budget", Type: "ai.token-budget", Scopes: phase.Scopes(phase.ScopeRoute), Phases: phase.Of(phase.OnRequestBody, phase.OnChunk, phase.OnLog)},
			{Name: "guard", Type: "ai.guardrail", Scopes: phase.Scopes(phase.ScopeRoute), Phases: phase.Of(phase.OnRequestBody, phase.OnChunk, phase.OnResponse)},
			{Name: "tools", Type: "ai.mcp", Scopes: phase.Scopes(phase.ScopeRoute), Phases: phase.Of(phase.OnRequestHeaders, phase.OnRequestBody), Tools: []string{"get_order"}},
		},
		CachedRoutes:  []string{"orders"},
		GatedRoutes:   []string{"stock"},
		SessionRoutes: []string{"stock"},
		AI: emit.AIShape{
			Tiers:  []string{"", "gold"},
			Models: []emit.AIModelShape{{Name: "support-chat", Candidates: []emit.AICallShape{mini, claude}}},
			Routes: []emit.AIRouteShape{{Route: "users", Models: []string{"support-chat"}, SemanticCache: true}},
		},
	}
}

// familyNames returns the family names of a text exposition: the names of
// its # TYPE lines. In OpenMetrics a counter family drops _total, which its
// samples carry, so counters get it back to compare with OTLP names.
func familyNames(t *testing.T, body string, openMetrics bool) []string {
	t.Helper()
	var names []string
	sc := bufio.NewScanner(strings.NewReader(body))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 4 || f[0] != "#" || f[1] != "TYPE" {
			continue
		}
		name := f[2]
		if openMetrics && f[3] == "counter" && !strings.HasSuffix(name, "_total") {
			name += "_total"
		}
		names = append(names, name)
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// TestMetricNamesMatchAcrossExports is the name identity gate of ADR-0018:
// one fixed registry exported through /metrics as text and as OpenMetrics
// and through OTLP into the test collector yields one name set, pinned in
// testdata/metric_names.golden (-update rewrites it).
func TestMetricNamesMatchAcrossExports(t *testing.T) {
	sink := startSink(t, otlpsink.Config{})
	r, _ := newRuntime(t, nil)
	plan, err := r.Meter().Admit(fixedShape())
	if err != nil {
		t.Fatal(err)
	}
	r.Meter().Bind(plan)
	plan.Route("orders").Requests.Inc(0, 200)
	plan.Upstream("orders-v1").AttemptDuration.Record(0, 2_000_000)
	plan.Listener("http").Requests.Inc(0, emit.ProtoHTTP1, 200, emit.OriginUpstream)
	r.Meter().Node().NodeResponses.Inc(0, "RZ-RT-006")
	plan.Policy("tenant").Plugin.Failures.Inc(0, "RZ-PLG-001")
	plan.Policy("tenant").Plugin.GuestEvents.Add(0, "seen", 1)
	plan.Listener("events").Source.Lag.Set(3)
	applyEndpoint(t, r, cleartext(sink), nil)

	scrapeAfter(t, r)
	text, _ := scrapeText(t, r, "")
	om, _ := scrapeText(t, r, openMetrics)
	if err := r.pipe.push.pushNow(waitCtx(t)); err != nil {
		t.Fatalf("metric flush: %v", err)
	}
	otlp := sink.MetricNames()
	slices.Sort(otlp)
	otlp = slices.Compact(otlp)

	textNames, omNames := familyNames(t, text, false), familyNames(t, om, true)
	if !slices.Equal(textNames, otlp) {
		t.Errorf("text and OTLP names differ:\nonly text: %v\nonly OTLP: %v", diff(textNames, otlp), diff(otlp, textNames))
	}
	if !slices.Equal(omNames, otlp) {
		t.Errorf("OpenMetrics and OTLP names differ:\nonly OpenMetrics: %v\nonly OTLP: %v", diff(omNames, otlp), diff(otlp, omNames))
	}
	for _, body := range []string{text, om} {
		if want := "# HELP " + catalog.IngressLagMessages + " " + catalog.Help(catalog.IngressLagMessages) + "\n"; !strings.Contains(body, want) {
			t.Errorf("/metrics does not have the line %q", want)
		}
	}
	got := strings.Join(otlp, "\n") + "\n"
	path := filepath.Join("testdata", "metric_names.golden")
	if *update {
		if err := os.MkdirAll("testdata", 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path) //nolint:gosec // a constant path under testdata
	if err != nil {
		t.Fatalf("read golden (run with -update): %v", err)
	}
	if got != string(want) {
		t.Errorf("metric names differ from %s (run with -update after review):\n%s", path, got)
	}
}

// diff returns the elements of a missing from b.
func diff(a, b []string) []string {
	var out []string
	for _, x := range a {
		if !slices.Contains(b, x) {
			out = append(out, x)
		}
	}
	return out
}
