// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cel"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/registry"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/builtintest"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/checks"
	"github.com/ravindu-rev/ruralz/internal/gateway/admission"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/compile"
	"github.com/ravindu-rev/ruralz/internal/gateway/composition"
	"github.com/ravindu-rev/ruralz/internal/gateway/exchange"
	"github.com/ravindu-rev/ruralz/internal/gateway/executor"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/listener"
	"github.com/ravindu-rev/ruralz/internal/gateway/replay"
	"github.com/ravindu-rev/ruralz/internal/gateway/retire"
	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/discovery/discoverytest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/mirror"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/secret/resolver"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/manager"
	"github.com/ravindu-rev/ruralz/internal/statestore/memory"
	"github.com/ravindu-rev/ruralz/internal/telemetry"
	"github.com/ravindu-rev/ruralz/internal/telemetry/aggregate"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// These tests run a whole Node in process: the configuration pipeline, the
// snapshot compiler with the built-in Filters, the Upstream layer over real
// connections to servers of the tests, the request handler and the client
// listeners, wired as ruralzd does it. Its clock is a fake one, so no test waits
// for time to pass.

// patience is how long a test waits for something that has to happen.
const patience = 20 * time.Second

// shopProto declares the service of the tests: a method of each type, and one
// that is free of side effects.
const shopProto = `
	syntax = "proto3";
	package shop.v1;
	message Item {
		string name = 1;
		int64 count = 2;
		bytes blob = 3;
		repeated string tags = 4;
		repeated Item parts = 5;
	}
	service Cart {
		rpc Get(Item) returns (Item) { option idempotency_level = NO_SIDE_EFFECTS; }
		rpc Put(Item) returns (Item);
		rpc Upload(stream Item) returns (Item);
		rpc Watch(Item) returns (stream Item);
		rpc Chat(stream Item) returns (stream Item);
	}
`

// Paths of the methods of the service, and of one that its descriptors lack.
const (
	cartGet    = "/shop.v1.Cart/Get"
	cartPut    = "/shop.v1.Cart/Put"
	cartUpload = "/shop.v1.Cart/Upload"
	cartWatch  = "/shop.v1.Cart/Watch"
	cartChat   = "/shop.v1.Cart/Chat"
	cartNew    = "/shop.v1.Cart/New"
)

// toolchain is what every Node of the tests shares, since compiling the embedded
// schemas takes a while.
type toolchain struct {
	cel  expr.Compiler
	pipe *pipeline.Pipeline
}

var sharedToolchain = sync.OnceValues(func() (toolchain, error) {
	c, err := cel.New()
	if err != nil {
		return toolchain{}, err
	}
	preview := milestone.Preview()
	p, err := pipeline.New(pipeline.Options{
		Checks: checks.Table(), ConfigSchemas: checks.ConfigSchemas(), Engines: checks.Engines(), Pinned: checks.Pinned(),
		GRPCMethods: checks.GRPCMethods(), CEL: c, Serving: &preview, Workers: 1,
	})
	return toolchain{cel: c, pipe: p}, err
})

// bundle is what a Node of the tests serves.
type bundle struct {
	// gateway holds more fields of Gateway.spec, each line indented by two.
	gateway string
	// docs are the other resources.
	docs []string
	// files are the files that the resources pin.
	files map[string][]byte
	// hooks are the Filters of the plugin Policies, by the name of the Policy.
	hooks map[string]filter.Filter
	// env are more variables of the environment of a Node that starts with the bundle.
	env map[string]string
}

// doc returns a resource with the spec given, whose lines are indented by two.
func doc(kind, name, spec string) string {
	return "apiVersion: ruralz/v1alpha1\nkind: " + kind + "\nmetadata: {name: " + name + "}\nspec:\n" + strings.TrimRight(spec, "\n") + "\n"
}

// shopFile is the file with the descriptors of the service.
const shopFile = "shop.pb"

// shopSet returns the descriptors of the service.
func shopSet(tb testing.TB) []byte {
	tb.Helper()
	return descriptortest.Compile(tb, descriptortest.Source{Name: "shop.proto", Text: shopProto})
}

// upstreamDoc returns the grpc Upstream name at the addresses given, with more
// fields of its spec.
func upstreamDoc(name, more string, addresses ...string) string {
	var b strings.Builder
	b.WriteString("  protocol: grpc\n  endpoints:\n")
	for _, a := range addresses {
		fmt.Fprintf(&b, "    - address: %q\n", a)
	}
	b.WriteString(more)
	return doc("Upstream", name, b.String())
}

// described is the field of an Upstream that pins the descriptors set.
func described(set []byte) string {
	return "  grpc: {descriptors: {file: " + shopFile + ", digest: \"" + revision.Sum(set).String() + "\"}}\n"
}

// routeDoc returns the Route name for the method of the service, "" for every
// one, to the Upstream upstream, with more fields of its spec.
func routeDoc(name, method, upstream, more string) string {
	match := "service: shop.v1.Cart"
	if method != "" {
		match += ", method: " + method
	}
	return doc("Route", name, "  match: {grpc: {"+match+"}}\n  upstreams: [{name: "+upstream+"}]\n"+more)
}

// attached is the field of a Route that attaches the Policies names.
func attached(names ...string) string {
	var b strings.Builder
	b.WriteString("  policies:\n")
	for _, n := range names {
		b.WriteString("    - name: " + n + "\n")
	}
	return b.String()
}

// policyDoc returns the Policy name of the type typ with the config given in one
// line, and more fields of its spec.
func policyDoc(name, typ, config, more string) string {
	return doc("Policy", name, "  type: "+typ+"\n  config: "+config+"\n"+more)
}

// cart is the bundle of one Route, cart, for every method of the service to one
// Upstream at the addresses given, whose descriptors the Node has, with more
// fields of the Route.
func cart(tb testing.TB, more string, addresses ...string) bundle {
	tb.Helper()
	set := shopSet(tb)
	return bundle{
		docs:  []string{upstreamDoc("shop", described(set), addresses...), routeDoc("cart", "", "shop", more)},
		files: map[string][]byte{shopFile: set},
	}
}

// opaque is cart for an Upstream whose descriptors the Node does not have.
func opaque(more string, addresses ...string) bundle {
	return bundle{docs: []string{upstreamDoc("shop", "", addresses...), routeDoc("cart", "", "shop", more)}}
}

// with returns b with more resources.
func (b bundle) with(docs ...string) bundle {
	b.docs = append(b.docs[:len(b.docs):len(b.docs)], docs...)
	return b
}

// hook is what a plugin Policy of the tests runs, in the place of a Plugin.
type hook = handlertest.FilterFunc

// hooked returns b with the Policy name, which runs f in the Phases given. A Route
// or an Upstream attaches it. more holds more fields of its spec.
func (b bundle) hooked(name, more string, f hook, phases ...phase.Phase) bundle {
	names := make([]string, len(phases))
	for i, ph := range phases {
		names[i] = ph.String()
	}
	b = b.with(
		doc("Plugin", name, "  image: ghcr.io/acme/"+name+":1.0.0@sha256:"+strings.Repeat("a", 64)+"\n  abi: ruralz.plugin.v1\n  phases: ["+strings.Join(names, ", ")+"]\n"),
		policyDoc(name, "plugin", "{}", "  plugin: "+name+"\n"+more),
	)
	b.hooks = maps.Clone(b.hooks)
	if b.hooks == nil {
		b.hooks = map[string]filter.Filter{}
	}
	b.hooks[name] = f
	return b
}

// hooks builds the Filters of plugin Policies from those of the bundle that is
// being compiled.
type hooks struct{ of map[string]filter.Filter }

// Build implements filter.Factory.
func (h *hooks) Build(_ context.Context, env filter.BuildEnv) (filter.Filter, error) {
	f, ok := h.of[env.Policy.Metadata.Name]
	if !ok {
		return nil, fmt.Errorf("no hook for the Policy %s", env.Policy.Metadata.Name)
	}
	return f, nil
}

// filters returns the built-in Filters with those of plugin Policies replaced by
// hooks.
func filters(o builtin.Options, h *hooks) (*filter.Registry, error) {
	r, err := builtintest.New(o)
	if err != nil {
		return nil, err
	}
	of := map[v1alpha1.PolicyType]filter.Factory{}
	for _, typ := range registry.NewFor(milestone.Preview()).Types() {
		if f, ok := r.Factory(typ); ok {
			of[typ] = f
		}
	}
	of[v1alpha1.PolicyTypePlugin] = h
	return filter.NewRegistry(of, r.Components()...), nil
}

// least is a source of random numbers that are all 1, the least that every choice
// takes. A retry waits for nothing by it, so that no test has to let time pass while
// an attempt may be connecting, which has a time of its own.
type least struct{}

// Uint64 implements rand.Source.
func (least) Uint64() uint64 { return 1 }

// node is a Node that serves a bundle.
type node struct {
	t testing.TB
	// clk is the time of the Node but for the deadlines of its sockets, and scrapes
	// that of its telemetry, which shares what it collected for a while.
	clk     *clocktest.Fake
	scrapes *clocktest.Fake
	comp    *compile.Compiler
	holder  *retire.Holder
	streams *stream.Registry
	set     *listener.Set
	units   *admission.Units
	budget  *body.Budget
	access  *handlertest.AccessLog
	tracer  *handlertest.Tracer
	rt      *telemetry.Runtime
	hooks   *hooks
	logs    *logs
	ca      *pki.CA
	// said is what the validation of the bundle that the Node serves reports.
	said diag.List
	// ports are those of the listeners plain and secure.
	ports [2]int
}

// logs is where a Node of the tests writes its logs.
type logs struct {
	mu sync.Mutex
	b  bytes.Buffer
}

// Write implements io.Writer.
func (l *logs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// String returns what was written.
func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// nodeID is the ID of the Node of the tests. envCert and envKey name the variables
// that hold its certificate, and envSigning that of a key to sign requests with.
const (
	nodeID     = "01J9Z8Q4W6X3V5T7R2N0M1K8H4"
	envCert    = "RURALZ_SECRET_NODE_CERTIFICATE"
	envKey     = "RURALZ_SECRET_NODE_KEY"
	envSigning = "RURALZ_SECRET_SIGNING"
)

// newNode starts a Node that serves b, with the listener plain in cleartext and
// secure, over TLS and HTTP/3, until the test ends.
func newNode(t testing.TB, b bundle) *node {
	t.Helper()
	tc, err := sharedToolchain()
	if err != nil {
		t.Fatal(err)
	}
	clk := clocktest.New(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	n := &node{
		t: t, clk: clk, scrapes: clocktest.New(clk.Now()), access: &handlertest.AccessLog{}, tracer: &handlertest.Tracer{}, logs: &logs{}, hooks: &hooks{},
	}
	n.ports[0] = proc.FreePort(t)
	n.ports[1] = freePort(t, n.ports[0])
	if n.ca, err = pki.NewCA(pki.CAOptions{}); err != nil {
		t.Fatal(err)
	}
	leaf, err := n.ca.Server("localhost", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{envCert: string(leaf.ChainPEM), envKey: string(leaf.KeyPEM), envSigning: "a key of the tests"}
	maps.Copy(vars, b.env)
	env := func(name string) (string, bool) {
		v, ok := vars[name]
		return v, ok
	}
	guard, err := egress.ParseAllow("127.0.0.0/8")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var running sync.WaitGroup
	t.Cleanup(func() {
		cancel()
		running.Wait()
	})
	if n.rt, err = telemetry.New(telemetry.Options{
		Service: telemetry.ServiceGateway, NodeID: nodeID, Version: "0.0.0-test", Stdout: n.logs, Level: slog.LevelWarn, Clock: n.scrapes,
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = n.rt.Shutdown(context.Background()) })
	meter := n.rt.Meter()
	table, err := filters(builtin.Options{
		Clock: clk, Logger: n.rt.Logger("filter"), Status: n.rt, Counter: meter.Counter, Guard: guard, TLS: tlsconf.Client(n.ca.Pool()),
		GeoIPDatabaseFile: b.env[setting.EnvGeoIPDatabaseFile], CEL: tc.cel,
	}, n.hooks)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range table.Components() {
		running.Go(func() { _ = c.Run(ctx) })
	}
	secrets, err := resolver.NewResolver(resolver.Config{Root: t.TempDir(), LookupEnv: env, Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	stores := manager.New(ctx, manager.Config{
		Deps: statestore.Deps{Clock: clk, NodeID: nodeID}, Openers: manager.Openers{Memory: memory.Open},
	})
	t.Cleanup(func() { _ = stores.Close(context.Background()) })
	n.budget = body.NewBudget(body.DefaultMaxBufferedBytes, nil)
	ups := upstream.NewManager(upstream.Options{Clock: clk, Resolver: discoverytest.NoNames{}, Status: n.rt, Tracer: n.tracer, Rand: least{}, Guard: guard, Bodies: n.budget})
	running.Go(func() { _ = ups.Run(ctx) })
	n.units = admission.NewUnits(admission.DefaultUnits)
	exchanges := exchange.NewPool(exchange.Deps{Budget: n.budget, Decoder: tc.cel})
	exec := executor.New(executor.Deps{Clock: clock.Real(), Tracer: n.tracer, Logger: n.rt.Logger("filter")})
	n.streams = stream.NewRegistry(clk, rand.NewPCG(3, 4))
	n.holder = retire.New(retire.Config{
		Clock: clk, Wall: clock.Real(), Stripes: meter.Stripes(), NewStripe: meter.NewStripe,
		OnClosing: func(s *snapshot.Snapshot) { n.streams.Retire(&s.Streams) },
	})
	running.Go(func() { _ = n.holder.Run(ctx) })
	replayer, err := replay.New(replay.Deps{Snapshots: n.holder, Units: n.units, Exchanges: exchanges, Executor: exec, Tracer: n.tracer, Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	n.comp, err = compile.New(compile.Deps{
		Pipeline: tc.pipe, CEL: tc.cel, Filters: table, Engines: checks.Engines(), Descriptors: checks.Descriptors, Budget: n.budget, Secrets: secrets, LookupEnv: env,
		StateStores: stores, Upstreams: ups, Composition: composition.New(composition.Deps{Clock: clk, Budget: n.budget, Units: n.units, Decoder: tc.cel}),
		Meter: meter, Status: n.rt, Clock: clk, Logger: n.rt.Logger("compile"), Replayer: replayer, Workers: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	mirrors, err := mirror.New(mirror.Deps{Snapshots: n.holder, Budget: n.budget, Clock: clk, Logger: n.rt.Logger("mirror")})
	if err != nil {
		t.Fatal(err)
	}
	running.Go(func() { _ = mirrors.Run(ctx) })
	h, err := handler.New(handler.Deps{
		Snapshots: n.holder, Units: n.units, PreRouting: admission.NewPreRouting(admission.DefaultPreRouting, clock.Real()),
		Exchanges: exchanges, Executor: exec, Tracer: n.tracer, AccessLog: n.access, Node: meter.Node(), Mirrors: mirrors, Streams: n.streams,
		Clock: clk, Wall: clock.Real(), Logger: n.rt.Logger("handler"),
	})
	if err != nil {
		t.Fatal(err)
	}
	n.set, err = listener.New(listener.Options{
		Handler: h, Conns: admission.NewConnLimiter(admission.DefaultConnections), ConnStripe: n.holder.ConnStripe,
		Logger: n.rt.Logger("listener"), Hosts: []string{"127.0.0.1"}, Steer: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// The servers of the test end before the Node does, and the Node waits for
	// the requests that are left.
	t.Cleanup(func() { _ = n.set.Close() })
	n.load(b)
	return n
}

// freePort returns a port that is free over TCP and over UDP and is not taken, a
// port of the test that nothing may listen on yet. Windows keeps whole ranges of
// UDP ports from programs, so there the port is one that it gives out for UDP. It
// gives them out in turn, and the connections of earlier tests may keep a long run
// of them from TCP for a while.
func freePort(t testing.TB, taken int) int {
	t.Helper()
	var lc net.ListenConfig
	port := proc.FreePort(t)
	for range 1 << 12 {
		pc, err := lc.ListenPacket(t.Context(), "udp", "127.0.0.1:"+strconv.Itoa(port))
		if err != nil {
			port = 0
			continue
		}
		got := pc.LocalAddr().(*net.UDPAddr).Port
		_ = pc.Close()
		if got == taken {
			port = 0
			continue
		}
		if got == port {
			return port
		}
		if ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:"+strconv.Itoa(got)); err == nil {
			_ = ln.Close()
			return got
		}
	}
	t.Fatal("no port is free over TCP and UDP")
	return 0
}

// load has the Node serve b from now on.
func (n *node) load(b bundle) {
	n.t.Helper()
	if err := n.tryLoad(b); err != nil {
		n.t.Fatal(err)
	}
}

// tryLoad is load that returns why the Node refuses b.
func (n *node) tryLoad(b bundle) error {
	n.t.Helper()
	ctx := n.t.Context()
	gateway := fmt.Sprintf("  listeners:\n    - {name: plain, protocol: http, port: %d}\n    - name: secure\n      protocol: https\n      port: %d\n      http3: true\n"+
		"      tls:\n        certificates:\n          - name: node\n            certificate: {secretRef: {provider: env, name: "+envCert+"}}\n"+
		"            privateKey: {secretRef: {provider: env, name: "+envKey+"}}\n%s", n.ports[0], n.ports[1], b.gateway)
	fsys := fstest.MapFS{"ruralz.yaml": {Data: []byte(strings.Join(append([]string{doc("Gateway", "edge", gateway)}, b.docs...), "---\n"))}}
	for name, data := range b.files {
		fsys[name] = &fstest.MapFile{Data: data}
	}
	tc, err := sharedToolchain()
	if err != nil {
		return err
	}
	pr, err := tc.pipe.Run(ctx, pipeline.Request{Source: loader.Source{FS: fsys, Path: "."}})
	if err != nil {
		return fmt.Errorf("pipeline: %w", err)
	}
	if pr.Validated == nil {
		return fmt.Errorf("the pipeline refuses the bundle: %v", pr.Diagnostics)
	}
	n.hooks.of = b.hooks
	c, ds, err := n.comp.Compile(ctx, compile.Input{Validated: pr.Validated, Files: pr.Files})
	if err != nil {
		return fmt.Errorf("compiler: %w", err)
	}
	if len(ds) > 0 {
		return fmt.Errorf("the compiler refuses the bundle: %v", ds)
	}
	plan, err := n.set.Prepare(ctx, c.Snapshot, c.Secrets)
	if err != nil {
		return err
	}
	c.Snapshot.Binding = n.rt.Meter().Bind(c.Snapshot.Metrics)
	if _, err := n.holder.Publish(c.Snapshot); err != nil {
		return err
	}
	c.Activate()
	n.said = pr.Diagnostics
	return plan.Commit()
}

// eventually waits until cond holds.
func (n *node) eventually(what string, cond func() bool) {
	n.t.Helper()
	eventually(n.t, what, cond)
}

// eventually waits until cond holds.
func eventually(tb testing.TB, what string, cond func() bool) {
	tb.Helper()
	for end := time.Now().Add(patience); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			tb.Fatalf("waited %v for %s", patience, what)
		}
	}
}

// records waits until the Node has written want access records and returns them.
func (n *node) records(want int) []emit.AccessRecord {
	n.t.Helper()
	n.eventually(fmt.Sprintf("%d access records", want), func() bool { return len(n.access.Records()) >= want })
	return n.access.Records()
}

// lastRecord returns the access record of the last request, once every request is
// over.
func (n *node) lastRecord() emit.AccessRecord {
	n.t.Helper()
	n.eventually("every request to end", func() bool { return n.units.InUse() == 0 })
	r := n.records(1)
	return r[len(r)-1]
}

// metrics returns the metrics of the Node as they are now.
func (n *node) metrics() promtext.Set {
	n.t.Helper()
	n.scrapes.Advance(aggregate.ReuseWindow)
	w := httptest.NewRecorder()
	n.rt.MetricsHandler().ServeHTTP(w, httptest.NewRequestWithContext(n.t.Context(), http.MethodGet, "/metrics", nil))
	set, err := promtext.Parse(w.Body)
	if err != nil {
		n.t.Fatal(err)
	}
	return set
}

// clientTLS returns the TLS configuration of a client that trusts the Node.
func (n *node) clientTLS() *tls.Config {
	n.t.Helper()
	cfg, err := pki.ClientTLS(n.ca, nil)
	if err != nil {
		n.t.Fatal(err)
	}
	cfg.ServerName = "localhost"
	return cfg
}

// serve starts a gRPC server until the test ends. h answers every procedure
// without a handler of its own.
func serve(tb testing.TB, h mockgrpc.Handler) *mockgrpc.Server {
	tb.Helper()
	return serveWith(tb, mockgrpc.Config{Handler: h})
}

// serveWith is serve for any configuration.
func serveWith(tb testing.TB, c mockgrpc.Config) *mockgrpc.Server {
	tb.Helper()
	s, err := mockgrpc.Start(context.Background(), c)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(s.Close)
	return s
}
