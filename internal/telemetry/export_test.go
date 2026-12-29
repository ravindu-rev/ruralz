// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package telemetry

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"testing"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry/accesslog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/aggregate"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/telemetry/tracing"
	"github.com/ravindu-rev/ruralz/internal/testkit/otlpsink"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// applyEndpoint compiles and applies a telemetry block with endpoint.
func applyEndpoint(t *testing.T, r *Runtime, tel *v1alpha1.Telemetry, secrets secret.Store) {
	t.Helper()
	s, err := CompileSettings(tel, secrets)
	if err != nil {
		t.Fatalf("CompileSettings: %v", err)
	}
	if err := r.Apply(t.Context(), s); err != nil {
		t.Fatalf("Apply: %v", err)
	}
}

// cleartext returns the telemetry block of an h2c collector.
func cleartext(s *otlpsink.Sink) *v1alpha1.Telemetry {
	return &v1alpha1.Telemetry{OTLP: &v1alpha1.OTLP{Endpoint: "http://" + s.Addr()}}
}

// sampledSpan ends one sampled server span named after path.
func sampledSpan(t *testing.T, r *Runtime, path string) {
	t.Helper()
	var d emit.Decision
	r.Tracer().Decide(http.Header{}, 1, &d)
	if !d.Sampled {
		t.Fatal("ratio 1 did not sample")
	}
	_, sp := r.Tracer().StartServer(context.Background(), &d, "GET", emit.ServerAttrs{Listener: "http", Scheme: "http", Path: path})
	sp.End(200, "", "")
}

// TestExportOverTLS sends every signal to a collector over TLS with a
// private CA: spans, metrics, process and access logs arrive under the
// resource, and no request carries a header of its own.
func TestExportOverTLS(t *testing.T) {
	for _, k := range []string{"OTEL_EXPORTER_OTLP_HEADERS", "OTEL_EXPORTER_OTLP_TRACES_HEADERS", "OTEL_RESOURCE_ATTRIBUTES"} {
		t.Setenv(k, "x-leak=1")
	}
	ScrubOTELEnvironment()
	ca, err := pki.NewCA(pki.CAOptions{})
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
	sink := startSink(t, otlpsink.Config{TLS: serverTLS})
	r, _ := newRuntime(t, nil)
	caRef := v1alpha1.SecretRef{Provider: "file", Name: "/etc/ruralz/otel/ca.crt"}
	store := fakeStore{secret.RefOf(caRef): secret.NewValue(ca.CertPEM)}
	applyEndpoint(t, r, &v1alpha1.Telemetry{OTLP: &v1alpha1.OTLP{
		Endpoint: "https://" + sink.Addr(),
		TLS:      &v1alpha1.OTLPTLS{CACertificate: &v1alpha1.SecretValue{SecretRef: caRef}},
	}}, store)

	ctx := waitCtx(t)
	sampledSpan(t, r, "/orders")
	if err := r.Tracer().ForceFlush(ctx); err != nil {
		t.Fatalf("span flush: %v", err)
	}
	r.Logger("loader").Info("activated")
	rec := r.AccessLog().Acquire()
	rec.Start, rec.Method, rec.Path, rec.Status, rec.Route = r.clk.Now(), "GET", "/orders", 200, "orders"
	r.AccessLog().Submit(rec)
	flushLogs(t, r)
	if err := r.pipe.lp.ForceFlush(ctx); err != nil {
		t.Fatalf("log flush: %v", err)
	}
	if err := r.pipe.push.pushNow(ctx); err != nil {
		t.Fatalf("metric flush: %v", err)
	}

	spans := sink.Spans()
	if len(spans) != 1 || spans[0].Name() != "GET" {
		t.Fatalf("spans = %v", spans)
	}
	if v, _ := otlpsink.ResourceAttr(spans[0].Resource, "service.instance.id"); otlpsink.ValueString(v) != testNodeID {
		t.Errorf("span resource = %v", spans[0].Resource)
	}
	var access, process bool
	for _, l := range sink.Logs() {
		switch {
		case l.EventName() == "ruralz.access" && l.AttrString("route") == "orders":
			access = true
		case l.Body() == "activated":
			process = true
		}
	}
	if !access || !process {
		t.Errorf("logs: access %v, process %v in %v", access, process, sink.Logs())
	}
	if _, ok := sink.LastMetric(catalog.NodeDegradedInfo); !ok {
		t.Errorf("metric %s not exported; got %v", catalog.NodeDegradedInfo, sink.MetricNames())
	}
	for _, req := range sink.Requests() {
		if req.TLS == nil {
			t.Errorf("%v export not over TLS", req.Signal)
		}
		if extra := req.ExtraMetadata(); len(extra) != 0 {
			t.Errorf("%v export carries headers %v", req.Signal, extra)
		}
		res := req.Traces.GetResourceSpans()
		for _, rs := range res {
			if n := len(rs.GetResource().GetAttributes()); n != 3 {
				t.Errorf("resource has %d attributes, want 3", n)
			}
		}
	}
	if value(t, scrapeAfter(t, r), catalog.SecurityCleartextHops, "hop", "telemetry") != 0 {
		t.Error("TLS export reported as a cleartext hop")
	}
}

// TestAccessUsageExport: the usage records of an access record are its
// attribute ai, an array with one map per model call, whose members have the
// names and the types of the ones in the line on standard output, in the order
// of their names; the record of a request without a call has no such attribute.
func TestAccessUsageExport(t *testing.T) {
	cost, err := price.ParseCost("0.0071148")
	if err != nil {
		t.Fatal(err)
	}
	sink := startSink(t, otlpsink.Config{})
	r, _ := newRuntime(t, nil)
	applyEndpoint(t, r, cleartext(sink), nil)
	for _, calls := range [][]usage.Record{nil, {
		{Attempts: []usage.Attempt{{Provider: "openai-prod", Model: "omni-moderation-latest", Settlement: usage.SettlementReported}}},
		{
			Step: "answer", AIModel: "support-chat", Cache: usage.CacheMiss,
			Attempts: []usage.Attempt{{
				Candidate: "backup", Provider: "anthropic-prod", Model: "claude-sonnet-4-5", Settlement: usage.SettlementReported,
				Usage: ai.Usage{
					Input: 812, CacheRead: 4096, CacheWrite: 7, ExtendedCacheWrite: 5, Output: 230, Reasoning: 64, WebSearches: 2, WebFetches: 1,
				},
				Currency: "USD", PricingVersion: "2026-09-01", Cost: cost, Approximate: true,
			}},
			Guardrails: []usage.Guardrail{
				{Policy: "redact-pii", Phase: phase.OnRequestBody, Action: usage.GuardrailRedact, Detectors: []string{"card-number", "email"}},
				{Policy: "media", Phase: phase.OnRequestBody, Action: usage.GuardrailFlag},
			},
		},
	}} {
		rec := r.AccessLog().Acquire()
		rec.Start, rec.Route, rec.AI = r.clk.Now(), "chat", calls
		r.AccessLog().Submit(rec)
	}
	if err := r.pipe.lp.ForceFlush(waitCtx(t)); err != nil {
		t.Fatalf("log flush: %v", err)
	}
	logs := sink.FindLogs(func(l otlpsink.LogRecord) bool { return l.EventName() == accesslog.EventName })
	if len(logs) != 2 {
		t.Fatalf("%d access records, want 2", len(logs))
	}
	if v, ok := logs[0].Attr("ai"); ok {
		t.Errorf("a request without a call has ai = %s", otlpsink.ValueString(v))
	}
	v, _ := logs[1].Attr("ai")
	if got, want := otlpsink.ValueString(v), "[{attempts=[{model=omni-moderation-latest,provider=openai-prod,settlement=reported}]},"+
		"{aimodel=support-chat,attempts=[{approximate=true,cache_read=4096,cache_write=7,candidate=backup,cost=0.0071148,currency=USD,"+
		"extended_cache_write=5,input=812,model=claude-sonnet-4-5,output=230,pricing_version=2026-09-01,provider=anthropic-prod,"+
		"reasoning=64,settlement=reported,web_fetch=1,web_search=2}],"+
		"cache=miss,guardrails=[{action=redact,detectors=[card-number,email],phase=onRequestBody,policy=redact-pii},"+
		"{action=flag,phase=onRequestBody,policy=media}],step=answer}]"; got != want {
		t.Fatalf("ai = %s\nwant %s", got, want)
	}
	attempts, _ := otlpsink.Attr(v.GetArrayValue().GetValues()[1].GetKvlistValue().GetValues(), "attempts")
	attempt := attempts.GetArrayValue().GetValues()[0].GetKvlistValue().GetValues()
	for name, want := range map[string]any{
		"model": &commonpb.AnyValue_StringValue{}, "input": &commonpb.AnyValue_IntValue{}, "cost": &commonpb.AnyValue_StringValue{}, "approximate": &commonpb.AnyValue_BoolValue{},
	} {
		if v, _ := otlpsink.Attr(attempt, name); reflect.TypeOf(v.GetValue()) != reflect.TypeOf(want) {
			t.Errorf("%s is a %T, want a %T", name, v.GetValue(), want)
		}
	}
}

// TestInvalidUTF8KeepsTheLogs: an access record of such a client, and a
// process log record that holds such bytes, reach the collector, and so do
// the others of their batch.
func TestInvalidUTF8KeepsTheLogs(t *testing.T) {
	sink := startSink(t, otlpsink.Config{})
	r, _ := newRuntime(t, nil)
	applyEndpoint(t, r, cleartext(sink), nil)
	if err := r.pipe.lp.ForceFlush(waitCtx(t)); err != nil {
		t.Fatalf("log flush: %v", err)
	}
	before := len(sink.Logs())
	submitAccess(r, "orders")
	rec := r.AccessLog().Acquire()
	rec.Start, rec.Method, rec.Path, rec.Status, rec.Host, rec.UserAgent = r.clk.Now(), "GET", "/\xff", http.StatusNotFound, "shop\xff", "\xff\xfe\xfd"
	r.AccessLog().Submit(rec)
	r.Logger("upstream").Info("an Upstream answered \xff", "error", "\xff\xfe")
	if err := r.pipe.lp.ForceFlush(waitCtx(t)); err != nil {
		t.Fatalf("log flush: %v", err)
	}
	if got := len(sink.Logs()) - before; got != 3 {
		t.Errorf("%d records arrived, want 3", got)
	}
}

// TestInvalidUTF8KeepsTheSpans: a client whose headers hold bytes that are
// not UTF-8, which no OTLP string may, keeps neither its own span nor the
// others of its batch from the collector.
func TestInvalidUTF8KeepsTheSpans(t *testing.T) {
	sink := startSink(t, otlpsink.Config{})
	r, _ := newRuntime(t, nil)
	applyEndpoint(t, r, cleartext(sink), nil)
	sampledSpan(t, r, "/orders")
	var d emit.Decision
	r.Tracer().Decide(http.Header{}, 1, &d)
	_, node := r.Tracer().StartServer(t.Context(), &d, http.MethodGet, emit.ServerAttrs{Host: "shop\xff", UserAgent: "\xff\xfe\xfd"})
	node.End(http.StatusOK, "", "")
	_, control := r.Tracer().StartRequest(t.Context(), tracing.Request{Method: "GET\xff", Host: "control\xff", UserAgent: "\xff"})
	control.End(tracing.RequestEnd{Status: http.StatusOK})
	if err := r.Tracer().ForceFlush(waitCtx(t)); err != nil {
		t.Fatalf("span flush: %v", err)
	}
	spans := sink.Spans()
	if len(spans) != 3 {
		t.Fatalf("%d spans arrived, want 3", len(spans))
	}
	for i, want := range []string{"", "\uFFFD", "\uFFFD"} {
		if got := spans[i].AttrString("user_agent.original"); got != want {
			t.Errorf("the User-Agent of span %d is %q, want %q", i, got, want)
		}
	}
}

// TestCollectorDownRaisesFailing checks a collector that refuses
// connections: each failed span batch counts its spans as export_error,
// a failure run past one interval raises telemetry_export_failing, and the
// first export after the collector returns clears it.
func TestCollectorDownRaisesFailing(t *testing.T) {
	sink := startSink(t, otlpsink.Config{Mode: otlpsink.Down{}})
	// The metric push follows the fake clock, which moves the failure run
	// past one interval; it pushes, and fails, on the way.
	r, _ := newRuntime(t, func(o *Options) { o.MetricInterval = time.Hour })
	r.export = exportBounds{timeout: time.Second}
	applyEndpoint(t, r, cleartext(sink), nil)
	clk := r.clk.(*clocktest.Fake)
	ctx := waitCtx(t)
	failing := func() float64 {
		return value(t, scrapeAfter(t, r), catalog.NodeDegradedInfo, "reason", "telemetry_export_failing")
	}

	sampledSpan(t, r, "/a")
	sampledSpan(t, r, "/b")
	_ = r.Tracer().ForceFlush(ctx)
	if v := value(t, scrapeAfter(t, r), catalog.TelemetrySpansDroppedTotal, "reason", "export_error"); v != 2 {
		t.Errorf("export_error drops = %v, want 2", v)
	}
	if failing() != 0 {
		t.Fatal("raised by the first failure")
	}
	clk.Advance(2 * r.metricInterval)
	sampledSpan(t, r, "/c")
	_ = r.Tracer().ForceFlush(ctx)
	if failing() != 1 {
		t.Fatal("not raised past one interval")
	}
	if err := sink.SetMode(otlpsink.Accept{}); err != nil {
		t.Fatal(err)
	}
	// The connection backs off after the refusals: reset the backoff and
	// export until one gets through. Every signal that failed clears on
	// its own next success, so the logs (whose failure was logged too) and
	// the metrics need an export of their own.
	for failing() != 0 {
		if ctx.Err() != nil {
			t.Fatal("never cleared after the collector returned")
		}
		r.pipe.conn.ResetConnectBackoff()
		sampledSpan(t, r, "/d")
		_ = r.Tracer().ForceFlush(ctx)
		r.Logger("probe").Info("collector back")
		_ = r.pipe.lp.ForceFlush(ctx)
		_ = r.pipe.push.pushNow(ctx)
		time.Sleep(50 * time.Millisecond)
	}
	if v := value(t, scrapeAfter(t, r), catalog.SecurityCleartextHops, "hop", "telemetry"); v != 1 {
		t.Errorf("cleartext telemetry hop = %v, want 1", v)
	}
}

// TestCollectorStallDropsQueueFull checks a stalled collector: spans keep
// ending without blocking, and those past the bounded queue are counted as
// queue_full.
func TestCollectorStallDropsQueueFull(t *testing.T) {
	sink := startSink(t, otlpsink.Config{Mode: otlpsink.Stall{}})
	r, _ := newRuntime(t, nil)
	// The export bound runs on the fake clock, which the loop below moves
	// by 10 s in all: an hour keeps the first export stalled throughout.
	r.export = exportBounds{timeout: time.Hour}
	applyEndpoint(t, r, cleartext(sink), nil)
	clk := r.clk.(*clocktest.Fake)
	start := time.Now()
	// The root cap admits 1,000 sampled decisions per second of the clock.
	for range 10 {
		for range 1000 {
			sampledSpan(t, r, "/x")
		}
		clk.Advance(time.Second)
	}
	if took := time.Since(start); took > 30*time.Second {
		t.Errorf("10,000 spans took %v while the collector stalled", took)
	}
	if v := value(t, scrapeAfter(t, r), catalog.TelemetrySpansDroppedTotal, "reason", "queue_full"); v == 0 {
		t.Error("no queue_full drop while the collector stalled")
	}
	// Let the final flush through.
	if err := sink.SetMode(otlpsink.Accept{}); err != nil {
		t.Fatal(err)
	}
}

// TestApplySwapsPipelines checks Hot Reloads of the telemetry settings:
// A, then B with A's connection closed, then none, which stops span
// creation; unchanged settings keep the running pipeline.
func TestApplySwapsPipelines(t *testing.T) {
	a := startSink(t, otlpsink.Config{})
	b := startSink(t, otlpsink.Config{})
	r, _ := newRuntime(t, nil)
	ctx := waitCtx(t)

	applyEndpoint(t, r, cleartext(a), nil)
	first := r.pipe
	applyEndpoint(t, r, cleartext(a), nil)
	if r.pipe != first {
		t.Fatal("unchanged settings replaced the pipeline")
	}
	sampledSpan(t, r, "/a")
	if err := r.Tracer().ForceFlush(ctx); err != nil {
		t.Fatal(err)
	}

	applyEndpoint(t, r, cleartext(b), nil)
	sampledSpan(t, r, "/b")
	if err := r.Tracer().ForceFlush(ctx); err != nil {
		t.Fatal(err)
	}
	if len(a.Spans()) != 1 || len(b.Spans()) != 1 {
		t.Errorf("spans: A %d, B %d; want 1 and 1", len(a.Spans()), len(b.Spans()))
	}
	if !eventually(ctx, func() bool { return a.Stats().OpenConnections == 0 }) {
		t.Errorf("A's connection stayed open: %+v", a.Stats())
	}

	applyEndpoint(t, r, nil, nil)
	if r.Tracer().SpansEnabled() || r.pipe != nil {
		t.Error("spans still enabled without an endpoint")
	}
	if v := value(t, scrapeAfter(t, r), catalog.SecurityCleartextHops, "hop", "telemetry"); v != 0 {
		t.Errorf("cleartext telemetry hop without export = %v", v)
	}
}

// TestSetIdentityRebuildsTheProviders: once a Node enrolls, every signal
// carries its Cluster, Environment and node.id, over the same collector
// connection, and no counter resets.
func TestSetIdentityRebuildsTheProviders(t *testing.T) {
	sink := startSink(t, otlpsink.Config{})
	r, out := newRuntime(t, nil)
	ctx := waitCtx(t)
	applyEndpoint(t, r, cleartext(sink), nil)
	reconnects, err := r.Meter().Counter(catalog.NodeControlStreamReconnectsTotal, "success")
	if err != nil {
		t.Fatal(err)
	}
	// send exports one item of every signal and returns the resources they
	// arrived under.
	send := func(path string) []*resourcepb.Resource {
		t.Helper()
		sink.Reset()
		reconnects.Add(0, 1)
		sampledSpan(t, r, path)
		r.Logger("node").Info("a process record")
		submitAccess(r, "storefront")
		if err := r.Tracer().ForceFlush(ctx); err != nil {
			t.Fatal(err)
		}
		if !eventually(ctx, func() bool {
			if err := r.pipe.lp.ForceFlush(ctx); err != nil {
				t.Fatal(err)
			}
			return len(sink.Logs()) >= 2
		}) {
			t.Fatalf("%d log records arrived, want 2", len(sink.Logs()))
		}
		advance(t, r)
		if err := r.pipe.push.pushNow(ctx); err != nil {
			t.Fatal(err)
		}
		var got []*resourcepb.Resource
		for _, req := range sink.Requests() {
			for _, x := range req.Traces.GetResourceSpans() {
				got = append(got, x.GetResource())
			}
			for _, x := range req.Logs.GetResourceLogs() {
				got = append(got, x.GetResource())
			}
			for _, x := range req.Metrics.GetResourceMetrics() {
				got = append(got, x.GetResource())
			}
		}
		if len(got) < 3 {
			t.Fatalf("%d resources arrived, want one of each signal", len(got))
		}
		return got
	}
	for _, res := range send("/before") {
		if id := resourceAttr(res, "service.instance.id"); id != testNodeID || resourceAttr(res, "ruralz.cluster") != "" {
			t.Errorf("resource before Enrollment = %v", res)
		}
	}
	const newID = "01JABCDEFGHJKMNPQRSTVWXYZ1"
	id := Identity{NodeID: newID, Cluster: "prod-eu", Environment: "prod"}
	if err := r.SetIdentity(ctx, id); err != nil {
		t.Fatal(err)
	}
	mp := r.pipe.mp
	if err := r.SetIdentity(ctx, id); err != nil || r.pipe.mp != mp {
		t.Errorf("the identity the Runtime has rebuilt the providers: %v", err)
	}
	for _, res := range send("/after") {
		if resourceAttr(res, "service.instance.id") != newID || resourceAttr(res, "service.name") != "ruralzd" ||
			resourceAttr(res, "ruralz.cluster") != "prod-eu" || resourceAttr(res, "ruralz.environment") != "prod" {
			t.Errorf("resource after Enrollment = %v", res)
		}
	}
	m, ok := sink.LastMetric(catalog.NodeControlStreamReconnectsTotal)
	if !ok {
		t.Fatal("the counter did not arrive")
	}
	total := 0.0
	for _, dp := range m.Proto.GetSum().GetDataPoints() {
		total += dp.GetAsDouble() + float64(dp.GetAsInt())
	}
	if total != 2 {
		t.Errorf("the counter is %v after the rebuild, want the 2 of both providers", total)
	}
	if n := sink.Stats().Connections; n != 1 {
		t.Errorf("%d collector connections, want the one of the pipeline", n)
	}
	flushLogs(t, r)
	seen := map[string]map[string]bool{}
	for _, l := range out.lines(t) {
		msg, node := fmt.Sprint(l["msg"]), fmt.Sprint(l["node_id"])
		if seen[msg] == nil {
			seen[msg] = map[string]bool{}
		}
		seen[msg][node] = true
	}
	for _, msg := range []string{"a process record", accesslog.Message} {
		if !seen[msg][newID] {
			t.Errorf("stdout lines %q carry node_id %v, want the new one too", msg, seen[msg])
		}
	}
	if err := r.SetIdentity(ctx, Identity{}); err == nil {
		t.Error("an identity without a node.id was accepted")
	}
}

// TestSetIdentityBeforeExport: an identity set before any endpoint, as at a
// restart, is the resource of the first pipeline; after Shutdown it is
// refused.
func TestSetIdentityBeforeExport(t *testing.T) {
	sink := startSink(t, otlpsink.Config{})
	r, _ := newRuntime(t, nil)
	if err := r.SetIdentity(t.Context(), Identity{NodeID: testNodeID, Cluster: "prod-eu", Environment: "prod"}); err != nil {
		t.Fatal(err)
	}
	applyEndpoint(t, r, cleartext(sink), nil)
	sampledSpan(t, r, "/")
	if err := r.Tracer().ForceFlush(waitCtx(t)); err != nil {
		t.Fatal(err)
	}
	if got := sink.Spans(); len(got) != 1 || resourceAttr(got[0].Resource, "ruralz.cluster") != "prod-eu" {
		t.Errorf("spans %v, want one under the Cluster", got)
	}
	if err := r.Shutdown(waitCtx(t)); err != nil {
		t.Fatal(err)
	}
	if err := r.SetIdentity(t.Context(), Identity{NodeID: testNodeID}); !errors.Is(err, ErrClosed) {
		t.Errorf("SetIdentity after Shutdown = %v, want ErrClosed", err)
	}
}

// resourceAttr returns the string value of a resource attribute, empty
// when it is absent.
func resourceAttr(r *resourcepb.Resource, key string) string {
	v, _ := otlpsink.ResourceAttr(r, key)
	return v.GetStringValue()
}

// advance moves the runtime's fake clock past the collection reuse window.
func advance(t *testing.T, r *Runtime) {
	t.Helper()
	clk, ok := r.clk.(*clocktest.Fake)
	if !ok {
		t.Fatal("the runtime has no fake clock")
	}
	clk.Advance(aggregate.ReuseWindow + time.Millisecond)
}

// TestShutdownFlushesEverySignal checks that Shutdown hands queued logs
// and spans to the collector and makes a final metric export.
func TestShutdownFlushesEverySignal(t *testing.T) {
	sink := startSink(t, otlpsink.Config{})
	r, _ := newRuntime(t, nil)
	applyEndpoint(t, r, cleartext(sink), nil)
	r.Logger("drain").Info("draining")
	sampledSpan(t, r, "/last")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := r.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if len(sink.Spans()) != 1 || len(sink.Logs()) == 0 || len(sink.MetricNames()) == 0 {
		t.Errorf("after Shutdown: %d spans, %d logs, %d metrics", len(sink.Spans()), len(sink.Logs()), len(sink.MetricNames()))
	}
	if !eventually(waitCtx(t), func() bool { return sink.Stats().OpenConnections == 0 }) {
		t.Errorf("connection open after Shutdown: %+v", sink.Stats())
	}
}
