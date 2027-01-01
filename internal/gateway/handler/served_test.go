// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/ravindu-rev/ruralz/internal/cel"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/registry"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/builtintest"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/checks"
	"github.com/ravindu-rev/ruralz/internal/gateway/compile"
	"github.com/ravindu-rev/ruralz/internal/gateway/composition"
	"github.com/ravindu-rev/ruralz/internal/gateway/graphql"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/replay"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/discovery/discoverytest"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/secret/resolver"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/manager"
	"github.com/ravindu-rev/ruralz/internal/statestore/memory"
	"github.com/ravindu-rev/ruralz/internal/telemetry/aggregate"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// previewTools are the configuration pipeline and the CEL compiler of a build
// that serves the milestone in progress. The tests share them, since compiling
// the embedded schemas takes a while.
type previewTools struct {
	pipe *pipeline.Pipeline
	cel  *cel.Compiler
}

var sharedPreview = sync.OnceValues(func() (*previewTools, error) {
	c, err := cel.New()
	if err != nil {
		return nil, err
	}
	serving := milestone.Preview()
	p, err := pipeline.New(pipeline.Options{
		Checks: checks.Table(), ConfigSchemas: checks.ConfigSchemas(), Engines: checks.Engines(), Pinned: checks.Pinned(),
		CEL: c, Serving: &serving, Workers: 1,
	})
	if err != nil {
		return nil, err
	}
	return &previewTools{pipe: p, cel: c}, nil
})

// served is a Node of a build that serves the milestone in progress, on the fake
// clock of its kit: the snapshot compiler makes what the Handler serves out of a
// Bundle, with the Filters of the release and real Upstream legs. The test answers
// what these send.
type served struct {
	*kit
	tools    *previewTools
	compiler *compile.Compiler
	// meter counts for a snapshot once the test has bound its metrics.
	meter  *aggregate.Registry
	active *snapshot.Snapshot
	ups    *upstreams
}

// newServed returns a Node whose Upstreams answer with answer, and whose Policies
// of the types in replace are built by the Factories there, on a kit that mods change.
func newServed(t *testing.T, replace map[v1alpha1.PolicyType]filter.Factory, answer func(sent) reply, mods ...func(*kitOptions)) *served {
	t.Helper()
	tools, err := sharedPreview()
	if err != nil {
		t.Fatal(err)
	}
	n := &served{
		kit: newKit(t, append(mods, func(o *kitOptions) { o.decode = true })...), tools: tools,
		ups: &upstreams{t: t, answer: answer, sockets: make(chan *socket, 256), feeds: make(chan *flow, 256)},
	}
	n.meter, err = aggregate.New(aggregate.Options{Clock: n.clk, Stripes: 1})
	if err != nil {
		t.Fatal(err)
	}
	var o kitOptions
	for _, m := range mods {
		m(&o)
	}
	// The Response Cache tells its generations apart by what it draws.
	with := builtin.Options{Clock: n.clk, Rand: rand.NewPCG(1, 2), CEL: tools.cel}
	if o.filters != nil {
		o.filters(&with)
	}
	table, err := builtintest.New(with)
	if err != nil {
		t.Fatal(err)
	}
	factories := map[v1alpha1.PolicyType]filter.Factory{}
	for _, e := range registry.New().Entries() {
		if f, ok := table.Factory(e.Type); ok {
			factories[e.Type] = f
		}
	}
	for typ, f := range replace {
		factories[typ] = f
	}
	n.run(table.Components())
	lookup := func(name string) (string, bool) {
		v, ok := o.env[name]
		return v, ok
	}
	secrets, err := resolver.NewResolver(resolver.Config{Root: t.TempDir(), LookupEnv: lookup, Clock: n.clk})
	if err != nil {
		t.Fatal(err)
	}
	stores := manager.New(t.Context(), manager.Config{Deps: statestore.Deps{Clock: n.clk}, Openers: manager.Openers{Memory: memory.Open}})
	t.Cleanup(func() { _ = stores.Close(context.Background()) })
	graphs := graphql.EngineConfig{Clock: n.clk, Budget: n.budget, Units: n.units, Logger: slog.New(n.logs)}
	if o.sessions != nil {
		graphs.Clock = o.sessions(n.clk)
	}
	replayer, err := replay.New(replay.Deps{
		Snapshots: n.holder, Units: n.units, Exchanges: n.exchanges, Executor: n.executor, Tracer: n.tracer, Clock: n.clk,
	})
	if err != nil {
		t.Fatal(err)
	}
	n.compiler, err = compile.New(compile.Deps{
		Pipeline: tools.pipe, CEL: tools.cel, Filters: filter.NewRegistry(factories), Secrets: secrets,
		LookupEnv: lookup, StateStores: stores,
		Upstreams: upstream.NewManager(upstream.Options{
			Clock: n.clk, Resolver: discoverytest.NoNames{}, Rand: lowDraws{}, Send: n.ups, Tracer: n.tracer,
			Bodies: n.budget, Decoder: tools.cel, Brokers: o.brokers, Log: slog.New(n.logs),
		}),
		Composition: composition.New(composition.Deps{Clock: n.clk, Budget: n.budget, Units: n.units, Decoder: tools.cel}),
		GraphQL:     graphql.NewEngine(t.Context(), graphs),
		Meter:       n.meter, Clock: n.clk, Rand: lowDraws{}, Replayer: replayer,
		HasConsumer: func(p v1alpha1.UpstreamProtocol) bool { return o.brokers[p] != nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// run runs the Components of the Node's Filters, and the retirer of its snapshots,
// until the test ends.
func (n *served) run(cs []filter.Component) {
	ctx, cancel := context.WithCancel(context.Background())
	var all sync.WaitGroup
	all.Go(func() {
		if err := n.holder.Run(ctx); err != nil {
			n.t.Errorf("the retirer: %v", err)
		}
	})
	for _, c := range cs {
		all.Go(func() {
			if err := c.Run(ctx); err != nil {
				n.t.Errorf("component %s: %v", c.Name(), err)
			}
		})
	}
	n.t.Cleanup(func() { cancel(); all.Wait() })
}

// loops is how many timers a Node has armed while nothing happens: that of the sweeper of
// its memory store, of the watcher of its State Stores and of the revalidator of its
// Response Caches. Each sets its first one on a goroutine of its own.
const loops = 3

// apply has the Node serve the Bundle of the resources docs and the files beside
// them.
func (n *served) apply(files map[string]string, docs ...string) *snapshot.Snapshot {
	n.t.Helper()
	fs := fstest.MapFS{"ruralz.yaml": {Data: []byte(strings.Join(docs, "---\n"))}}
	for name, content := range files {
		fs[name] = &fstest.MapFile{Data: []byte(content)}
	}
	res, err := n.tools.pipe.Run(n.t.Context(), pipeline.Request{Source: loader.Source{FS: fs, Path: "."}})
	if err != nil || res.Validated == nil {
		n.t.Fatalf("the Bundle does not validate: %v%s", err, findings(res))
	}
	// Requests may still run on earlier Revisions.
	if err := n.holder.WaitActivate(n.t.Context()); err != nil {
		n.t.Fatalf("WaitActivate: %v", err)
	}
	c, ds, err := n.compiler.Compile(n.t.Context(), compile.Input{Validated: res.Validated, Files: res.Files, Previous: n.active})
	if err != nil || len(ds) > 0 {
		n.t.Fatalf("Compile: %v %v", err, ds)
	}
	if _, err := n.holder.Publish(c.Snapshot); err != nil {
		n.t.Fatalf("Publish: %v", err)
	}
	c.Activate()
	if n.active == nil {
		// Tests count the timers, and move the clock: the loops have to wait by then.
		waitUntil(n.t, "the timers of the Node's loops", func() bool { return n.clk.Pending() == loops })
	}
	n.active = c.Snapshot
	return c.Snapshot
}

// findings returns the diagnostics of a run, one per line.
func findings(res *pipeline.Result) string {
	if res == nil {
		return ""
	}
	var b strings.Builder
	for _, d := range res.Diagnostics {
		b.WriteString("\n" + string(d.AppendText(nil)))
	}
	return b.String()
}

// firstTrace is the traceparent of the legs of a Node's first request, whose client has none.
const firstTrace = "00-00000000000000000000000000000001-0000000000000001-00"

// sent is an attempt as the transport of an Upstream gets it.
type sent struct {
	// host is the authority of the Endpoint, and uri the path with the query
	// string.
	host, method, uri string
	header            http.Header
	// length is the length that the request announces, and body what it holds.
	length int64
	body   string
	// gone is closed once the Node has given the attempt up.
	gone <-chan struct{}
}

// reply is the answer of an Upstream.
type reply struct {
	status int
	header http.Header
	body   string
	// live, unless it is nil, is a body that goes on, in the place of body.
	live io.ReadCloser
	// err is the error of a transport that gets no answer.
	err error
}

// jsonReply is a 200 with a JSON body.
func jsonReply(body string) reply {
	return reply{status: http.StatusOK, header: http.Header{"Content-Type": {"application/json"}}, body: body}
}

// socket is the end of an Upstream of a connection that a leg has opened there, whose
// part the test plays.
type socket struct {
	*wspeer.Peer
	// asked is the opening handshake.
	asked sent
}

// flow is the end of an Upstream of an event stream that answers a request, whose
// part the test plays.
type flow struct {
	*io.PipeWriter
	t *testing.T
	// asked is the request.
	asked sent
}

// sends writes text to the stream.
func (e *flow) sends(text string) {
	e.t.Helper()
	if _, err := e.Write([]byte(text)); err != nil {
		e.t.Fatalf("the Node reads no more of an event stream: %v", err)
	}
}

// upstreams is the transport of every Upstream of a Node. It keeps what they are
// sent, in order.
type upstreams struct {
	t      *testing.T
	answer func(sent) reply
	// sockets has the connections of the handshakes that were answered with a 101, and
	// feeds the event streams.
	sockets chan *socket
	feeds   chan *flow
	mu      sync.Mutex
	got     []sent
}

// opens is the answer of an Upstream that opens the connection which the handshake s asks
// for, with the subprotocol that this offers.
func (u *upstreams) opens(s sent) reply {
	near, far := net.Pipe()
	u.sockets <- &socket{wspeer.NewServer(u.t, far), s}
	return reply{status: http.StatusSwitchingProtocols, live: near, header: http.Header{
		"Connection": {"Upgrade"}, "Upgrade": {"websocket"}, "Sec-Websocket-Accept": {wspeer.Accept(s.header.Get("Sec-Websocket-Key"))},
		"Sec-Websocket-Protocol": s.header["Sec-Websocket-Protocol"],
	}}
}

// streams is the answer of an Upstream to the request s with an event stream, which the
// end of the request cuts off.
func (u *upstreams) streams(s sent) reply {
	near, far := io.Pipe()
	u.feeds <- &flow{far, u.t, s}
	return reply{status: http.StatusOK, live: near, header: http.Header{"Content-Type": {"text/event-stream"}}}
}

// RoundTrip implements http.RoundTripper. The Node learns that an attempt has a
// connection as from net/http, unless the answer is that there is none (a *net.OpError).
func (u *upstreams) RoundTrip(r *http.Request) (*http.Response, error) {
	s := sent{host: r.URL.Host, method: r.Method, uri: r.URL.RequestURI(), header: r.Header.Clone(), length: r.ContentLength, gone: r.Context().Done()}
	if r.Body != nil {
		b, err := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if err != nil {
			return nil, err
		}
		s.body = string(b)
	}
	u.mu.Lock()
	u.got = append(u.got, s)
	u.mu.Unlock()
	a := u.answer(s)
	var unreached *net.OpError
	if tr := httptrace.ContextClientTrace(r.Context()); tr != nil && tr.GotConn != nil && !errors.As(a.err, &unreached) {
		tr.GotConn(httptrace.GotConnInfo{})
	}
	if a.err != nil {
		return nil, a.err
	}
	if a.header == nil {
		a.header = http.Header{}
	}
	content, length := a.live, int64(-1)
	switch {
	case content == nil:
		content, length = io.NopCloser(bytes.NewReader([]byte(a.body))), int64(len(a.body))
	case a.status != http.StatusSwitchingProtocols:
		context.AfterFunc(r.Context(), func() { _ = content.Close() })
	}
	return &http.Response{
		Status: http.StatusText(a.status), StatusCode: a.status, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: a.header, Body: content, ContentLength: length, Request: r,
	}, nil
}

// take returns what the Upstreams were sent since the last take.
func (u *upstreams) take() []sent {
	u.mu.Lock()
	defer u.mu.Unlock()
	got := slices.Clone(u.got)
	u.got = u.got[:0]
	return got
}

// one returns the only attempt since the last take.
func (n *served) one() sent {
	n.t.Helper()
	got := n.ups.take()
	if len(got) != 1 {
		n.t.Fatalf("the Upstreams got %d requests, want 1: %+v", len(got), got)
	}
	return got[0]
}

// last returns the access record of the last request.
func (n *served) last() emit.AccessRecord {
	n.t.Helper()
	recs := n.alog.Records()
	if len(recs) == 0 {
		n.t.Fatal("no access record")
	}
	return recs[len(recs)-1]
}

// resource returns the document of one resource, whose spec is the YAML block
// spec, indented by two spaces.
func resource(kind, name, spec string) string {
	return "apiVersion: ruralz/v1beta1\nkind: " + kind + "\nmetadata:\n  name: " + name + "\nspec:\n" + spec
}

// edge returns the Gateway of a served Node, with the spec lines extra.
func edge(extra string) string {
	return resource("Gateway", "edge", "  listeners:\n    - name: "+handlertest.ListenerName+"\n      protocol: http\n      port: 8080\n"+extra)
}

// policy returns the Policy name of type typ whose config is the JSON text config,
// with the spec lines extra.
func policy(name string, typ v1alpha1.PolicyType, config, extra string) string {
	return resource("Policy", name, "  type: "+string(typ)+"\n  config: "+config+"\n"+extra)
}

// attached returns the spec.policies lines of a resource.
func attached(names ...string) string {
	out := "  policies:\n"
	for _, n := range names {
		out += "    - name: " + n + "\n"
	}
	return out
}
