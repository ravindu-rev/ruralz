// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cel"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamcred"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/builtintest"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/checks"
	"github.com/ravindu-rev/ruralz/internal/gateway/admission"
	"github.com/ravindu-rev/ruralz/internal/gateway/ai/credential"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/compile"
	"github.com/ravindu-rev/ruralz/internal/gateway/composition"
	"github.com/ravindu-rev/ruralz/internal/gateway/exchange"
	"github.com/ravindu-rev/ruralz/internal/gateway/executor"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/retire"
	"github.com/ravindu-rev/ruralz/internal/gateway/rollout"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/tap"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/discovery/discoverytest"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/secret/resolver"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/manager"
	"github.com/ravindu-rev/ruralz/internal/statestore/memory"
	"github.com/ravindu-rev/ruralz/internal/telemetry"
	"github.com/ravindu-rev/ruralz/internal/telemetry/genai"
)

// One whole request makes at most maxRequestAllocs allocations in Ruralz
// code once the pools are warm, net/http excluded, as testing.AllocsPerRun
// counts them: a pre-parsed HTTP/1.1 GET through the exchange, the Router,
// the Filter Chain executor and the Upstream leg on a canned transport, to
// the response write into a discard ResponseWriter and onLog with metrics,
// an unsampled trace and the access log. The Node is assembled from the
// parts the ruralzd wiring builds (internal/gateway buildParts), its
// snapshot compiled from allocBundle by the snapshot compiler; only
// net/http is replaced: no server parses the request, the canned transport
// answers the leg, and the discard writer takes the response.

// maxRequestAllocs is what one whole request allocates. A change that adds an
// allocation to every request raises it, and so has to say what it is for.
const maxRequestAllocs = 14

// allocBundle is one GET Route without Policies to one Upstream at an
// address the canned transport stands in for, with no OTLP export (the
// access log still writes every record) and every trace unsampled.
const allocBundle = `apiVersion: ruralz/v1beta1
kind: Gateway
metadata:
  name: edge
spec:
  listeners:
    - name: http
      protocol: http
      port: 8080
  admin:
    port: 9901
  telemetry:
    traceSampling: 0
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: items
spec:
  protocol: http
  endpoints:
    - address: "10.0.0.1:8080"
  loadBalancing: {algorithm: round-robin}
  circuitBreaker:
    maxConnections: 65536
    maxPendingRequests: 1024
  timeout: 2s
---
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: items-1k
spec:
  match:
    path: {exact: /v1/items/1k}
    methods: [GET]
  upstreams:
    - name: items
  timeout: 5s
`

// allocBody is the canned Upstream response's 1 KiB body.
var allocBody = bytes.Repeat([]byte("r"), 1024)

// allocEvent is one event of the canned event stream.
var allocEvent = []byte("id: 7\ndata: {\"price\":42}\n\n")

// cannedUpstream is the Upstream's canned transport: every attempt gets
// the same 200 response, a 1 KiB body or a stream of events, rebuilt in place,
// so it allocates nothing and the leg's own allocations are counted. Requests
// run one at a time.
type cannedUpstream struct {
	resp http.Response
	body cannedBody
	hdr  http.Header
	ct   []string
	cl   []string
	// events is the number of events of an event stream; 0 answers the 1 KiB
	// body.
	events int
	es     []string
}

// cannedBody reads allocBody once per attempt, or allocEvent once per event,
// a read each.
type cannedBody struct{ off, events int }

func (b *cannedBody) Read(p []byte) (int, error) {
	if b.events > 0 {
		b.events--
		return copy(p, allocEvent), nil
	}
	if b.off >= len(allocBody) {
		return 0, io.EOF
	}
	n := copy(p, allocBody[b.off:])
	b.off += n
	return n, nil
}

func (*cannedBody) Close() error { return nil }

func newCannedUpstream() *cannedUpstream {
	return &cannedUpstream{hdr: http.Header{}, ct: []string{"application/octet-stream"}, cl: []string{"1024"}, es: []string{"text/event-stream"}}
}

func (c *cannedUpstream) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		_ = r.Body.Close()
	}
	clear(c.hdr)
	c.hdr["Content-Type"], c.hdr["Content-Length"] = c.ct, c.cl
	c.body = cannedBody{}
	c.resp = http.Response{
		Status: "200 OK", StatusCode: http.StatusOK, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: c.hdr, Body: &c.body, ContentLength: int64(len(allocBody)), Request: r,
	}
	if c.events > 0 {
		delete(c.hdr, "Content-Length")
		c.hdr["Content-Type"] = c.es
		c.body = cannedBody{off: len(allocBody), events: c.events}
		c.resp.ContentLength = -1
	}
	return &c.resp, nil
}

// discardWriter is the discard ResponseWriter: it keeps one header map,
// cleared before each request, takes the deadlines the handler sets
// through http.ResponseController and drops the body.
type discardWriter struct {
	h      http.Header
	status int
	n      int
}

func (w *discardWriter) Header() http.Header { return w.h }
func (w *discardWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
}

func (w *discardWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.n += len(p)
	return len(p), nil
}
func (*discardWriter) Flush()                           {}
func (*discardWriter) SetReadDeadline(time.Time) error  { return nil }
func (*discardWriter) SetWriteDeadline(time.Time) error { return nil }

// accessSignal is the telemetry runtime's stdout: it drops every line and
// signals each access line, so a measured request includes the encoding
// of its access record on the stdout worker.
type accessSignal struct{ ch chan struct{} }

func (s *accessSignal) Write(p []byte) (int, error) {
	for n := bytes.Count(p, []byte(`"msg":"access"`)); n > 0; n-- {
		s.ch <- struct{}{}
	}
	return len(p), nil
}

// allocNode is a Node serving allocBundle, as the ruralzd wiring builds it.
type allocNode struct {
	h      *Handler
	req    *http.Request
	w      *discardWriter
	access *accessSignal
	up     *cannedUpstream
}

// nodeParts are the parts that a test gives a Node of its own.
type nodeParts struct {
	// bundle is the Node's configuration.
	bundle string
	clock  clock.Clock
	// stdout takes the access log.
	stdout io.Writer
	// upstream is the transport of every attempt.
	upstream http.RoundTripper
	// buffers is the Node's buffer budget; nil has the default size.
	buffers *body.Budget
	// serving is what the build serves; nil is what the release does.
	serving *milestone.Serving
}

// newNode assembles a Node and publishes the compiled snapshot of its Bundle, for
// which it has a secret called RURALZ_SECRET_ACME.
func newNode(tb testing.TB, p nodeParts) *Handler {
	tb.Helper()
	ctx, clk := tb.Context(), p.clock
	rt, err := telemetry.New(telemetry.Options{
		Service: telemetry.ServiceGateway, NodeID: "01J9Z8Q4W6X3V5T7R2N0M1K8H4", Version: "0.0.0-test",
		Stdout: p.stdout, Level: slog.LevelError, Clock: clk,
	})
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = rt.Shutdown(context.Background()) })
	meter, nm := rt.Meter(), rt.Meter().Node()
	celc, err := cel.New()
	if err != nil {
		tb.Fatal(err)
	}
	pipe, err := pipeline.New(pipeline.Options{Checks: checks.Table(), ConfigSchemas: checks.ConfigSchemas(), Engines: checks.Engines(), CEL: celc, Serving: p.serving})
	if err != nil {
		tb.Fatal(err)
	}
	filters, err := builtintest.New(builtin.Options{Clock: clk, Logger: rt.Logger("filter"), Status: rt, Counter: meter.Counter})
	if err != nil {
		tb.Fatal(err)
	}
	secrets := func(name string) (string, bool) { return "key", name == "RURALZ_SECRET_ACME" }
	res, err := resolver.NewResolver(resolver.Config{Root: tb.TempDir(), LookupEnv: secrets, Clock: clk, Logger: rt.Logger("secret"), Status: rt})
	if err != nil {
		tb.Fatal(err)
	}
	stores := manager.New(ctx, manager.Config{
		Deps:    statestore.Deps{Clock: clk, Metrics: &nm.State, Status: rt, NodeID: "01J9Z8Q4W6X3V5T7R2N0M1K8H4"},
		Openers: manager.Openers{Memory: memory.Open},
	})
	tb.Cleanup(func() { _ = stores.Close(context.Background()) })
	ups := upstream.NewManager(upstream.Options{Clock: clk, Resolver: discoverytest.NoNames{}, Status: rt, Tracer: rt.Tracer(), Send: p.upstream})
	units := admission.NewUnits(admission.DefaultUnits)
	budget := p.buffers
	if budget == nil {
		budget = body.NewBudget(body.DefaultMaxBufferedBytes, nm.BufferedBytes)
	}
	engine := composition.New(composition.Deps{Clock: clk, Budget: budget, Units: units, Decoder: celc, Logger: rt.Logger("composition")})
	exchanges := exchange.NewPool(exchange.Deps{Budget: budget, Decoder: celc})
	exec := executor.New(executor.Deps{Clock: clk, Tracer: rt.Tracer(), Logger: rt.Logger("filter")})
	holder := retire.New(retire.Config{
		Clock: clk, Wall: clk, Logger: rt.Logger("retire"), Stripes: meter.Stripes(), NewStripe: meter.NewStripe,
		RetiredSnapshots: nm.Config.RetiredSnapshots, RetirementEnded: nm.Config.RetirementEnded, Status: rt,
	})
	compiler, err := compile.New(compile.Deps{
		Pipeline: pipe, CEL: celc, Filters: filters, Secrets: res, StateStores: stores, Upstreams: ups,
		Composition: engine, Meter: meter, Status: rt, Clock: clk, Logger: rt.Logger("compile"),
		Models: compile.ModelDeps{
			Credentials: credential.Factory{Registry: upstreamcred.NewRegistry(upstreamcred.Options{Clock: clk}), Clock: clk},
			Budget:      budget,
		},
	})
	if err != nil {
		tb.Fatal(err)
	}
	fsys := fstest.MapFS{"ruralz.yaml": {Data: []byte(p.bundle)}}
	pr, err := pipe.Run(ctx, pipeline.Request{Source: loader.Source{FS: fsys, Path: "."}})
	if err != nil || pr.Validated == nil {
		tb.Fatalf("the Bundle: %v %v", err, pr.Diagnostics)
	}
	c, ds, err := compiler.Compile(ctx, compile.Input{Validated: pr.Validated, Files: pr.Files})
	if err != nil || len(ds) > 0 {
		tb.Fatalf("compile the Bundle: %v %v", err, ds)
	}
	// A Control-mode Node also counts the request for its Rollout.
	rollouts := rollout.New(meter.Stripes())
	c.Snapshot.Rollout = rollouts.Handle("rollout")
	rollouts.Activate(c.Snapshot.Rollout)
	if _, err := holder.Publish(c.Snapshot); err != nil {
		tb.Fatal(err)
	}
	c.Activate()
	h, err := New(Deps{
		Snapshots: holder, Units: units, PreRouting: admission.NewPreRouting(admission.DefaultPreRouting, clk),
		Exchanges: exchanges, Executor: exec, Tracer: rt.Tracer(), AccessLog: rt.AccessLog(), Node: nm,
		Tap: tap.New(tap.Config{Dropped: nm.TapEventsDropped, Clock: clk}), Clock: clk, Logger: rt.Logger("handler"),
	})
	if err != nil {
		tb.Fatal(err)
	}
	conn := handlertest.NewConn("http", "10.1.0.7:40000")
	conn.StripeV = meter.NewStripe()
	h.connOf = func(context.Context) Conn { return conn }
	return h
}

// newAllocNode assembles the Node that serves allocBundle. With more documents beside
// that, it is one of a build that serves the milestone in progress.
func newAllocNode(tb testing.TB, more ...string) *allocNode {
	tb.Helper()
	return allocNodeOf(tb, strings.Join(append([]string{allocBundle}, more...), "---\n"), len(more) > 0)
}

// allocNodeOf is newAllocNode for a Bundle that has the Route of allocBundle; preview
// says that the build serves the milestone in progress.
func allocNodeOf(tb testing.TB, bundle string, preview bool) *allocNode {
	tb.Helper()
	access := &accessSignal{ch: make(chan struct{}, 1024)}
	canned := newCannedUpstream()
	parts := nodeParts{bundle: bundle, clock: clock.Real(), stdout: access, upstream: canned}
	if preview {
		serving := milestone.Preview()
		parts.serving = &serving
	}
	h := newNode(tb, parts)
	req := (&http.Request{
		Method: http.MethodGet, URL: &url.URL{Path: "/v1/items/1k"}, RequestURI: "/v1/items/1k",
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Host: "shop.example:8080", RemoteAddr: "10.1.0.7:40000",
		Header: http.Header{"User-Agent": {"shop/1.0"}, "Accept": {"*/*"}}, Body: http.NoBody,
	}).WithContext(tb.Context())
	return &allocNode{h: h, req: req, w: &discardWriter{h: http.Header{}}, access: access, up: canned}
}

// serve runs one whole request and waits until its access record was
// written.
func (n *allocNode) serve() {
	clear(n.w.h)
	n.w.status, n.w.n = 0, 0
	n.h.ServeHTTP(n.w, n.req)
	<-n.access.ch
}

// allocations returns how many allocations one whole request makes once the pools are
// warm.
func (n *allocNode) allocations(t *testing.T) float64 {
	t.Helper()
	for range 200 {
		n.serve()
	}
	if n.w.status != http.StatusOK || n.w.n != len(allocBody) {
		t.Fatalf("the request answered %d with %d bytes, want 200 with %d", n.w.status, n.w.n, len(allocBody))
	}
	return testing.AllocsPerRun(1000, n.serve)
}

// TestRequestAllocations checks that one whole request makes at most
// maxRequestAllocs allocations once the pools are warm, and answers the
// canned 1 KiB body.
func TestRequestAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("sync.Pool drops items at random under -race")
	}
	n := newAllocNode(t)
	for range 200 {
		n.serve()
	}
	if n.w.status != http.StatusOK || n.w.n != len(allocBody) {
		t.Fatalf("the request answered %d with %d bytes, want 200 with %d", n.w.status, n.w.n, len(allocBody))
	}
	if got := n.req.Header; len(got) != 2 || strings.Join(got["Accept"], ",") != "*/*" {
		t.Fatalf("the handler changed the pre-parsed request's header: %v", got)
	}
	got := testing.AllocsPerRun(1000, n.serve)
	t.Logf("allocations per request: %.1f (at most %d)", got, maxRequestAllocs)
	if got > maxRequestAllocs {
		t.Errorf("allocations per request = %.1f, want at most %d", got, maxRequestAllocs)
	}
}

// TestAllocationsBesideAI checks that a request to a Route without AI makes no
// allocation more on a Node that serves AI Routes, with prices and captureContent, than on
// one without.
func TestAllocationsBesideAI(t *testing.T) {
	if raceEnabled {
		t.Skip("sync.Pool drops items at random under -race")
	}
	alone := newAllocNode(t).allocations(t)
	beside := newAllocNode(t,
		document("AIProvider", "acme", `{dialect: openai, baseUrl: "https://provider.example", credentials: {apiKey: {secretRef: {provider: env, name: RURALZ_SECRET_ACME}}}, `+
			`pricing: {currency: USD, version: "1", models: [{model: acme-model, inputPerMillionTokens: "2", outputPerMillionTokens: "8"}]}}`),
		aiModel("chat", "captureContent: true", "acme"),
		document("Upstream", "llm", "{protocol: ai, ai: {surface: openai, models: [{name: chat}]}}"),
		aiRoute(""),
	).allocations(t)
	t.Logf("allocations per request: %.1f, and %.1f beside an AI Route", alone, beside)
	if beside > alone {
		t.Errorf("allocations per request = %.1f beside an AI Route, want the %.1f without one", beside, alone)
	}
}

// TestAllocationsBesideMessages checks that a request of a client makes no allocation more
// on a Node whose devices publish messages, after such messages have run through the same
// pools, than on one that takes none.
func TestAllocationsBesideMessages(t *testing.T) {
	if raceEnabled {
		t.Skip("sync.Pool drops items at random under -race")
	}
	alone := newAllocNode(t).allocations(t)
	n := allocNodeOf(t, strings.Join([]string{
		strings.Replace(allocBundle, "  admin:\n", "    - {name: "+meterPort+", protocol: mqtt, port: 1883, mqtt: {authentication: device}}\n  admin:\n", 1),
		document("Policy", "device", "{type: auth.api-key, config: {}}"),
		document("Consumer", "meters", `{credentials: {apiKeys: [{name: first, hash: "sha256:d1bec0f9342e5607570b2636ed0256023b13be7d7d4bb45e1bed3cfee80dc1b6"}]}}`),
		document("Route", "meters", `{match: {topic: "meters/{meter}"}, upstreams: [{name: items}]}`),
	}, "---\n"), true)
	for range 200 {
		if got := n.h.Run(t.Context(), deviceMessage("meters/7", "21.5", "unit", "celsius")); got.Status != http.StatusOK || got.Code != "" {
			t.Fatalf("the message ended with %+v, want the 200 of the Upstream", got)
		}
		<-n.access.ch
	}
	beside := n.allocations(t)
	t.Logf("allocations per request: %.1f, and %.1f beside messages", alone, beside)
	if beside > alone {
		t.Errorf("allocations per request = %.1f beside messages, want the %.1f without them", beside, alone)
	}
}

// TestNoModelCallAllocations checks that what every request does for the telemetry of
// the AI gateway allocates nothing where it has called no model, sampled or not.
func TestNoModelCallAllocations(t *testing.T) {
	pool := exchange.NewPool(exchange.Deps{Budget: body.NewBudget(body.DefaultMaxBufferedBytes, nil)})
	st, span, part := &state{x: pool.Get()}, &handlertest.Span{Attrs: map[string]string{}}, []byte("part")
	got := testing.AllocsPerRun(1000, func() {
		st.got(part, false)
		st.got(nil, true)
		st.modelUsage()
		genai.Request(span, st.x.ModelCalls())
	})
	if got != 0 || len(span.Attrs) != 0 {
		t.Errorf("%.1f allocations and the attributes %v for a request without a model call, want none", got, span.Attrs)
	}
}

// TestAnsweredLegAllocations checks that a request whose leg was answered allocates
// nothing for the Upstream, the Endpoint and the attempts of its access record, which
// a failed leg has to look for in its error.
func TestAnsweredLegAllocations(t *testing.T) {
	st, u := &state{}, &snapshot.UpstreamResponse{Upstream: "items", Endpoint: "10.0.0.1:8080", Attempts: 2}
	got := testing.AllocsPerRun(1000, func() { st.legOf(u, nil) })
	if got != 0 || st.upstream != u.Upstream || st.endpoint != u.Endpoint || st.attempts != u.Attempts {
		t.Errorf("%.1f allocations for %q, %q and %d attempts, want none for those of the leg", got, st.upstream, st.endpoint, st.attempts)
	}
}

// TestEventStreamAllocations checks what an event stream nobody subscribes to
// allocates: nothing for an event, however many there are, and no more than
// maxRequestAllocs for the whole request, its place in the share and in the
// Registry and the watch over its writes included.
func TestEventStreamAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("sync.Pool drops items at random under -race")
	}
	n := newAllocNode(t)
	measure := func(events int) float64 {
		n.up.events = events
		for range 200 {
			n.serve()
		}
		if n.w.status != http.StatusOK || n.w.n != events*len(allocEvent) {
			t.Fatalf("the request answered %d with %d bytes, want 200 with %d events", n.w.status, n.w.n, events)
		}
		return testing.AllocsPerRun(1000, n.serve)
	}
	one, many := measure(1), measure(500)
	t.Logf("allocations per request: %.1f with 1 event, %.1f with 500 (at most %d)", one, many, maxRequestAllocs)
	if one > maxRequestAllocs || many > one {
		t.Errorf("allocations per request = %.1f with 1 event and %.1f with 500, want no more, and at most %d", one, many, maxRequestAllocs)
	}
}
