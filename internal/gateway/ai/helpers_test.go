// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect/isolation"
	"github.com/ravindu-rev/ruralz/internal/ai/estimate"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/ai/provider"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamcred"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/ai/credential"
	"github.com/ravindu-rev/ruralz/internal/gateway/ai/routing"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/discovery/discoverytest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/problem"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

const (
	// providerKey is the API key of every provider account of these tests, and
	// clientKey one that a client sends, which must reach no provider.
	providerKey = "key-of-the-provider"
	clientKey   = "key-of-the-client"
	// macKey tags the IDs of stored provider state.
	macKey = "0123456789abcdef0123456789abcdef"
)

// epoch is the start of the fake clock.
func epoch() time.Time { return time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC) }

// newEstimator returns the Estimator of all tests, for one serves a process.
var newEstimator = sync.OnceValues(func() (*estimate.Estimator, error) { return estimate.New(clocktest.New(epoch())) })

// ptr returns a pointer to v.
func ptr[T any](v T) *T { return &v }

// dur returns a configuration duration.
func dur(d time.Duration) *v1alpha1.Duration { return ptr(v1alpha1.Duration(d)) }

// lowSource draws 2 every time: the first Endpoint, and no backoff.
type lowSource struct{}

// Uint64 implements rand.Source.
func (lowSource) Uint64() uint64 { return 2 }

// counting is a source of random bytes that are not.
type counting struct {
	mu sync.Mutex
	n  byte
}

// Read implements io.Reader.
func (c *counting) Read(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range b {
		c.n++
		b[i] = c.n
	}
	return len(b), nil
}

// secrets is a secret.Store of fixed values.
type secrets map[secret.Ref]secret.Value

// Get implements secret.Store.
func (s secrets) Get(r secret.Ref) (secret.Value, bool) {
	v, ok := s[r]
	return v, ok
}

// Watch implements secret.Store.
func (secrets) Watch(secret.Ref, func(secret.Value) error) func() { return func() {} }

// secretOf is the reference of the secret called name.
func secretOf(name string) *v1alpha1.SecretValue {
	return &v1alpha1.SecretValue{SecretRef: v1alpha1.SecretRef{Provider: v1alpha1.SecretProviderEnv, Name: name}}
}

// spans is the emit.Tracer of these tests, whose spans fail loudly when they end twice.
type spans struct{ handlertest.Tracer }

// Inject implements emit.Tracer.
func (*spans) Inject(_ context.Context, _ *emit.Decision, h http.Header) {
	h["Traceparent"] = []string{"00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"}
}

// open returns the attempts whose span has not ended, or still waits for its text.
func (t *spans) open() (out []int) {
	for _, s := range t.Spans("") {
		ended, _, _ := s.Done()
		if _, _, _, awaits := s.Texts(); !ended || awaits {
			out = append(out, s.Upstream.Attempt)
		}
	}
	return out
}

// rig is what serves the AI Routes of a Node, on a fake clock and with the mocks of
// its providers on loopback.
type rig struct {
	t       *testing.T
	clk     *clocktest.Fake
	ca      *pki.CA
	secrets secrets
	manager *upstream.Manager
	routing *routing.Set
	spans   *spans
	factory credential.Factory
	budget  *body.Budget
	env     Env

	// prefix is the path of baseUrl of the providers that start from now on.
	prefix    string
	providers map[string]*modelcall.Provider
	mocks     map[string]*mockai.Server

	// metrics are what the Node counts of each model, node of all of them, and calls the
	// model calls that it has made.
	metrics map[*modelcall.Model]*handlertest.AIModelHandles
	node    *handlertest.Node
	calls   []*modelcall.Calls
	// textless says that the budget of the Node has no room for the text of a call.
	textless bool
}

// newRig returns a rig whose Gateway sets limits of 1 MiB for bodies and 64 KiB for
// chunks, and which checks in the end that nothing is left over: no reserved byte,
// no open span, and no attempt that the metrics have not counted once.
func newRig(t *testing.T) *rig {
	t.Helper()
	// Certificates are read against the real clock, and the fake one starts
	// elsewhere.
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	estimator, err := newEstimator()
	if err != nil {
		t.Fatal(err)
	}
	keeper, err := isolation.NewKeeper([]byte(macKey))
	if err != nil {
		t.Fatal(err)
	}
	g := &rig{
		t: t, clk: clocktest.New(epoch()), ca: ca, spans: &spans{}, budget: body.NewBudget(64<<20, nil),
		secrets: secrets{
			secret.RefOf(secretOf("CA").SecretRef):  secret.NewValue(ca.CertPEM),
			secret.RefOf(secretOf("KEY").SecretRef): secret.NewValue([]byte(providerKey)),
		},
		providers: map[string]*modelcall.Provider{}, mocks: map[string]*mockai.Server{}, metrics: map[*modelcall.Model]*handlertest.AIModelHandles{},
		node: handlertest.NewNode(),
	}
	var d net.Dialer
	g.manager = upstream.NewManager(upstream.Options{Clock: g.clk, Resolver: names{}, Rand: lowSource{}, Dial: d.DialContext, Tracer: g.spans})
	g.routing = routing.New(routing.Options{Clock: g.clk, Rand: lowSource{}}).NewSet()
	g.factory = credential.Factory{Registry: upstreamcred.NewRegistry(upstreamcred.Options{Clock: g.clk}), Clock: g.clk}
	g.env = Env{
		Clock: g.clk, Region: "eu-west-1", Estimator: estimator, Keeper: keeper, Budget: g.budget, Random: &counting{},
		Limits:  modelcall.Limits{RequestBody: 1 << 20, ResponseBody: 1 << 20, Chunk: 64 << 10},
		Created: epoch(), Telemetry: map[*modelcall.Model]*Telemetry{},
	}
	t.Cleanup(func() {
		g.counted()
		if n := g.budget.Used(); n != 0 {
			t.Errorf("%d bytes stay reserved", n)
		}
		if open := g.spans.open(); len(open) > 0 {
			t.Errorf("the spans of the attempts %v have not ended once", open)
		}
	})
	return g
}

// bedrockHost is a name of Amazon Bedrock that the mocks of a rig have beside their address.
const bedrockHost = "bedrock-runtime.eu-west-1.amazonaws.com"

// names is a DNS client that knows bedrockHost alone.
type names struct{ discoverytest.NoNames }

// LookupIPAddr answers with the address of the mocks.
func (n names) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	if host != bedrockHost {
		return n.NoNames.LookupIPAddr(ctx, host)
	}
	return []net.IPAddr{{IP: net.IPv4(127, 0, 0, 1)}}, nil
}

// atBedrock has the Node call the mock of a provider by a name of Amazon Bedrock.
func atBedrock(s *v1alpha1.AIProviderSpec) {
	s.BaseURL = strings.Replace(s.BaseURL, "127.0.0.1", bedrockHost, 1)
}

// provider starts the mock of an account of dialect d and makes the AIProvider name
// of it.
func (g *rig) provider(name string, d v1alpha1.AIDialect, change ...func(*v1alpha1.AIProviderSpec)) *mockai.Server {
	g.t.Helper()
	leaf, err := g.ca.Server("127.0.0.1", bedrockHost)
	if err != nil {
		g.t.Fatal(err)
	}
	config, err := leaf.ServerTLS(nil)
	if err != nil {
		g.t.Fatal(err)
	}
	// The mock outlives the context of the test, whose end comes before the
	// cleanups.
	m, err := mockai.Start(context.WithoutCancel(g.t.Context()), mockai.Config{
		Dialect: d, TLS: config, Prefix: g.prefix, Credentials: mockai.Credentials{APIKey: providerKey}, Account: name,
	})
	if err != nil {
		g.t.Fatal(err)
	}
	g.t.Cleanup(func() { _ = m.Close() })
	spec := v1alpha1.AIProviderSpec{Dialect: d, BaseURL: m.URL(), Credentials: &v1alpha1.AICredentials{APIKey: secretOf("KEY")}}
	for _, c := range change {
		c(&spec)
	}
	g.providers[name], g.mocks[name] = modelcalltest.Provider(g.t, name, spec), m
	return m
}

// model returns the AIModel name, whose candidates are called like the providers
// that they are at, each with a model of its own there. The spans take the text of its
// calls unless spec says something else.
func (g *rig) model(name string, spec v1alpha1.AIModelSpec, providers ...string) *modelcall.Model {
	g.t.Helper()
	if spec.CaptureContent == nil {
		spec.CaptureContent = ptr(true)
	}
	for _, p := range providers {
		spec.Candidates = append(spec.Candidates, v1alpha1.AIModelCandidate{Name: p, Provider: p, Model: g.modelAt(p)})
	}
	return modelcalltest.Model(g.t, name, spec, slices.Collect(func(yield func(*modelcall.Provider) bool) {
		for _, p := range g.providers {
			if !yield(p) {
				return
			}
		}
	}))
}

// modelAt returns the model that a candidate asks the provider called name for: at Bedrock
// one of Claude, the only ones that InvokeModel goes with.
func (g *rig) modelAt(name string) string {
	if p := g.providers[name]; p != nil && p.Spec.Dialect == v1alpha1.AIDialectBedrock {
		return "anthropic.claude-" + name
	}
	return name + "-model"
}

// setup is a Route with one ai Upstream.
type setup struct {
	// native makes the surface that of the dialect; "" is the façade.
	native  v1alpha1.AIDialect
	options Options
	// spec holds retries, circuitBreaker and timeout of the Upstream, and retryOn is
	// that of retries.
	spec    v1alpha1.UpstreamSpec
	retryOn string
	models  []*modelcall.Model
}

// route returns the Route of s, with a runtime and a Credential for each candidate.
func (g *rig) route(s setup) *Route {
	g.t.Helper()
	up := &Upstream{
		Upstream: &modelcall.Upstream{Name: "llm", Surface: v1alpha1.AISurfaceOpenAI, Dialect: v1alpha1.AIDialectOpenAI, Models: s.models},
		Targets:  map[*modelcall.Candidate]*Target{},
		Routers:  map[*modelcall.Model]modelcall.Router{},
	}
	if s.native != "" {
		up.Surface, up.Dialect = v1alpha1.AISurfaceNative, s.native
	}
	if s.spec.Timeout != nil {
		up.Timeout = time.Duration(*s.spec.Timeout)
	}
	var retryOn expr.Program
	if s.retryOn != "" {
		retryOn = celtest.Program(g.t, celtest.At(expr.PlaceRetryOn), s.retryOn)
	}
	openDuration := resilience.DefaultOpenDuration
	if cb := s.spec.CircuitBreaker; cb != nil && cb.OpenDuration != nil {
		openDuration = time.Duration(*cb.OpenDuration)
	}
	var configs []upstream.Config
	for _, m := range s.models {
		g.measure(m)
		up.Routers[m] = g.routing.Router(m, openDuration)
		for _, c := range m.Candidates {
			t := &Target{}
			var err error
			if t.Base, err = provider.ParseBaseURL(c.Provider.Spec.BaseURL); err != nil {
				g.t.Fatal(err)
			}
			held, err := g.factory.Build(c.Provider.Name, c.Provider.Spec, upstreamcred.Holder{Secrets: g.secrets})
			if err != nil {
				g.t.Fatal(err)
			}
			g.t.Cleanup(func() { _ = held.Close() })
			t.Credential = held
			up.Targets[c] = t
			configs = append(configs, upstream.Config{Runtime: "llm/" + m.Name + "/" + c.Name, RetryOn: retryOn, Upstream: &v1alpha1.Upstream{
				Metadata: v1alpha1.ObjectMeta{Name: "llm"},
				Spec: v1alpha1.UpstreamSpec{
					Protocol: v1alpha1.UpstreamProtocolHTTP, Endpoints: []v1alpha1.Endpoint{{Address: t.Base.Host}},
					TLS:     &v1alpha1.UpstreamTLS{CACertificate: secretOf("CA")},
					Retries: s.spec.Retries, CircuitBreaker: s.spec.CircuitBreaker,
				},
			}})
		}
	}
	set, err := g.manager.Compile(g.t.Context(), upstream.Input{Upstreams: configs, Secrets: g.secrets})
	if err != nil {
		g.t.Fatal(err)
	}
	g.t.Cleanup(func() { _ = set.Close() })
	set.Activate()
	i := 0
	for _, m := range s.models {
		for _, c := range m.Candidates {
			u, ok := set.Upstream(configs[i].Runtime)
			if !ok {
				g.t.Fatalf("no runtime %s", configs[i].Runtime)
			}
			up.Targets[c].Runtime = u
			i++
		}
	}
	return NewRoute(&g.env, up, s.options)
}

// hooks are the Phases of the Policies of an Upstream. A nil one does nothing.
type hooks struct {
	request func(*filter.Leg) *filter.Response
	headers func(*filter.Leg) (retry bool, replace *filter.Response)
	body    func(*filter.Leg) *filter.Response
	// chunk is an onChunk Policy, which keeps the leg.
	chunk func(filter.Chunk)

	// begun and ended count the legs, and legs are the attempts that the request
	// Phase saw. mu guards them, since the steps of a request run side by side.
	mu           sync.Mutex
	begun, ended int
	legs         []filter.Leg
	// log is what an onLog Policy does.
	log func()
}

// BeginLeg implements snapshot.LegHooks.
func (h *hooks) BeginLeg(context.Context, string, string) snapshot.LegRun {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.begun++
	return h
}

// Whole implements snapshot.LegHooks.
func (*hooks) Whole(context.Context, *snapshot.UpstreamResponse) {}

// Events implements snapshot.LegHooks.
func (*hooks) Events(*snapshot.LegStream, stream.Codec) (*stream.Stream, error) { return nil, nil }

// BeginSubscription implements snapshot.LegHooks. No call of an ai Upstream opens one.
func (*hooks) BeginSubscription(context.Context) *filter.Response { return nil }

// Bodiless implements snapshot.LegRun.
func (*hooks) Bodiless(context.Context, *filter.Leg) *filter.Response { return nil }

// OnUpstreamRequest implements snapshot.LegRun.
func (h *hooks) OnUpstreamRequest(ctx context.Context, leg *filter.Leg) *filter.Response {
	seen := *leg
	seen.Request = leg.Request.Clone(ctx)
	h.mu.Lock()
	h.legs = append(h.legs, seen)
	h.mu.Unlock()
	if h.request == nil {
		return nil
	}
	return h.request(leg)
}

// Sign implements snapshot.LegRun.
func (*hooks) Sign(context.Context, *filter.Leg) *filter.Response { return nil }

// Drop implements snapshot.LegRun. No call of an ai Upstream is hedged.
func (*hooks) Drop() {}

// OnUpstreamResponseHeaders implements snapshot.LegRun.
func (h *hooks) OnUpstreamResponseHeaders(_ context.Context, leg *filter.Leg) (retry bool, replace *filter.Response) {
	if h.headers == nil {
		return false, nil
	}
	return h.headers(leg)
}

// OnUpstreamResponseBody implements snapshot.LegRun.
func (h *hooks) OnUpstreamResponseBody(_ context.Context, leg *filter.Leg) *filter.Response {
	if h.body == nil {
		return nil
	}
	return h.body(leg)
}

// Keep implements snapshot.LegRun.
func (h *hooks) Keep(*filter.Leg, emit.Span) bool { return h.chunk != nil }

// Join implements snapshot.LegRun. No call of an ai Upstream has a stream for its
// request.
func (*hooks) Join(*filter.Leg, emit.Span) {}

// End implements snapshot.LegRun.
func (h *hooks) End(context.Context) {
	h.mu.Lock()
	h.ended++
	h.mu.Unlock()
	if h.log != nil {
		h.log()
	}
}

// request is what a client sends.
type request struct {
	// method and path are POST and the chat completions of the façade by default.
	method, path, query string
	header              http.Header
	body                string
	// principal is who sends it, "" for a request without an identity.
	principal string
	// hooks are the Policies of the Upstream, and chunk is an onChunk Policy of the
	// Route.
	hooks *hooks
	chunk func(filter.Chunk)
	// timeout is that of the Route, a minute by default.
	timeout time.Duration
	// forward changes the exchange between the decoder and the Forwarder, as a
	// Policy of the Route does.
	forward func(*filtertest.Exchange)
	// started takes the session as the Forwarder begins.
	started func(*session)
	// trace is the sampling decision for the request, nil for none.
	trace *emit.Decision
	// read is how a composition reads the answer of its step before it closes that, whole
	// by default.
	read func(io.Reader) ([]byte, error)
}

// session is a request on its way through a Route, as the request handler takes it
// there.
type session struct {
	g *rig
	x *filtertest.Exchange
	// span is the server span, which those of the attempts begin in.
	span emit.Span
	ctx  context.Context
	end  context.CancelCauseFunc
	gone atomic.Bool

	calls *modelcall.Calls
	// apart measures the time since the Forwarder began that is no Upstream I/O.
	apart emit.GatewayTimer
	// refused is the response of the Node in the place of an answer, and err the
	// error of the Forwarder.
	refused *filter.Response
	err     error
	u       *snapshot.UpstreamResponse

	stream *stream.Stream
	half   *stream.Half
	// seen takes each event of a stream before the Policies get it.
	seen func(stream.Piece)
	// got is what the client has got, and over why there is no more of it.
	got  bytes.Buffer
	over error
	// records are those that the onLog Policies read.
	records []usage.Record
	closed  bool
}

// chunks is the stream.Chain of the onChunk Policies of a session.
type chunks []func(filter.Chunk)

// Run implements stream.Chain.
func (c chunks) Run(_ context.Context, chunk *stream.Chunk) error {
	for _, f := range c {
		if f != nil {
			f(chunk)
		}
	}
	return nil
}

// Close implements stream.Chain.
func (chunks) Close() {}

// open takes q as far as the head of its response.
func (g *rig) open(r *Route, q request) *session {
	g.t.Helper()
	if q.method == "" {
		q.method = http.MethodPost
	}
	if q.path == "" {
		q.path = "/v1/chat/completions"
	}
	if q.header == nil {
		q.header = http.Header{}
	}
	if q.body != "" && q.header["Content-Type"] == nil {
		q.header["Content-Type"] = []string{"application/json"}
	}
	if q.timeout == 0 {
		q.timeout = time.Minute
	}
	x := &filtertest.Exchange{
		ID: "request-1", MethodV: q.method, PathV: q.path, Hdr: q.header, SchemeV: "https", HostV: "api.example.com",
		Msg:     &filtertest.Message{Hdr: q.header, Raw: []byte(q.body), Query: q.query, PathV: q.path},
		VarsV:   &expr.Vars{Request: &expr.Request{Method: q.method, Path: q.path}, Region: g.env.Region},
		SourceV: filter.Source{IP: netip.MustParseAddr("203.0.113.7"), Peer: netip.MustParseAddrPort("203.0.113.7:51000")},
	}
	if q.principal != "" {
		x.Ident = &filter.Identity{Principal: q.principal}
	}
	s := &session{g: g, x: x}
	s.ctx, s.end = context.WithCancelCause(context.WithoutCancel(g.t.Context()))
	s.ctx, s.span = g.spans.StartServer(s.ctx, &emit.Decision{}, q.method, emit.ServerAttrs{})
	deadline := g.clk.Now().Add(q.timeout)
	timer := g.clk.AfterFuncAt(deadline, func() { s.end(context.DeadlineExceeded) })
	g.t.Cleanup(func() {
		timer.Stop()
		s.close()
		s.end(nil)
		if n := x.Budget.Reserved; s.refused != nil && s.calls != nil && s.u == nil && n != 0 {
			g.t.Errorf("%d bytes stay reserved for a request that was refused", n)
		}
	})

	v, refused := r.Decode(s.ctx, x)
	if s.calls, _ = v.(*modelcall.Calls); s.calls != nil {
		g.calls = append(g.calls, s.calls)
	}
	x.ProtocolV = v
	if refused != nil {
		s.refuse(r, refused)
		return s
	}
	if q.forward != nil {
		q.forward(x)
	}
	if q.started != nil {
		q.started(s)
	}
	s.apart.Reset(g.clk.Now())
	o := &snapshot.Outbound{X: x, Deadline: deadline, Gone: s.gone.Load, Trace: q.trace, Excluder: &s.apart}
	if q.hooks != nil {
		o.Hooks = q.hooks
	}
	if s.u, s.err = r.Forward(s.ctx, o); s.err != nil {
		return s
	}
	if s.u.Generated != nil {
		s.refuse(r, s.u.Generated)
		return s
	}
	if s.u.Source == nil {
		return s
	}
	var chain stream.Chain
	if f := (chunks{nil, q.chunk}); q.chunk != nil || q.hooks != nil && q.hooks.chunk != nil {
		if q.hooks != nil {
			f[0] = q.hooks.chunk
		}
		chain = f
	}
	var err error
	if s.stream, err = stream.Open(stream.Config{Budget: g.budget, MaxChunk: g.env.Limits.Chunk, Chain: chain, Codec: s.u.Source}); err != nil {
		g.t.Fatal(err)
	}
	s.half = s.stream.Half(stream.ToClient)
	return s
}

// leave has the client go away.
func (s *session) leave() {
	s.gone.Store(true)
	s.end(context.Canceled)
}

// refuse writes the answer of the Node.
func (s *session) refuse(r *Route, g *filter.Response) {
	s.refused = g
	if g.Code == "" {
		s.got.Write(g.Body)
		return
	}
	_, b := r.Problem(s.x, problem.Problem{Title: problem.Title(g.Code, g.Status), Status: g.Status, Code: g.Code, RequestID: s.x.ID, Detail: g.Detail})
	s.got.Write(b)
}

// next sends the client the next event of a stream and returns it, and "" and false
// behind the last one.
func (s *session) next() (string, bool) {
	s.g.t.Helper()
	if s.over != nil {
		return "", false
	}
	p, err := s.u.Source.Next(s.ctx, s.half)
	if err != nil {
		if errors.Is(err, io.EOF) {
			s.sent(nil, true)
		}
		s.over = err
		s.goodbye(err)
		return "", false
	}
	if s.seen != nil {
		s.seen(p)
	}
	out, err := s.half.Run(s.ctx, p)
	sent := string(out)
	s.got.WriteString(sent)
	s.sent(out, false)
	s.u.Source.Sent(out)
	s.half.Done()
	if err != nil {
		s.over = err
		s.goodbye(err)
	}
	return sent, true
}

// sent says what the client has got, as the request handler does.
func (s *session) sent(b []byte, last bool) {
	if s.u.Sent != nil {
		s.u.Sent(b, last)
	}
}

// Write implements io.Writer: the client gets b of an answer that is no stream.
func (s *session) Write(b []byte) (int, error) {
	n, err := s.got.Write(b)
	s.sent(b, false)
	return n, err
}

// goodbye tells the client why the stream ends with err, as the request handler
// does.
func (s *session) goodbye(err error) {
	code, _ := errcode.CodeOf(err)
	switch {
	case errors.Is(err, io.EOF), errors.Is(err, stream.ErrEnd):
		return
	case code == "" && s.gone.Load():
		return
	case code == "":
		code = "RZ-UP-009"
	}
	p := problem.New(code, s.x.ID)
	s.got.Write(s.u.Source.End(stream.End{Code: code, Problem: problem.Append(nil, p)}))
}

// close ends the request as the request handler does: it ends the leg, has the onLog
// Policies read the records, and closes the body.
func (s *session) close() {
	if s.closed {
		return
	}
	s.closed = true
	if s.stream != nil {
		s.stream.Close()
	}
	if s.u != nil {
		s.u.Leg.End(context.WithoutCancel(s.ctx))
	}
	if s.calls != nil {
		s.records = s.calls.Records()
		for _, r := range s.records {
			for i, a := range r.Attempts {
				if a.Settlement == "" {
					s.g.t.Errorf("the attempt %d is not settled when the onLog Policies run", i+1)
				}
			}
		}
	}
	if s.u != nil && s.u.Body != nil {
		_ = s.u.Body.Close()
	}
	s.span.End(s.status(), s.code(), "")
	if s.calls != nil {
		left := told{calls: s.calls, path: s.x.PathV, got: s.got.String(), generated: s.refused != nil}
		if s.u != nil {
			left.endpoint = s.u.Endpoint
		}
		s.g.told(s.span, left)
	}
}

// beside runs f, which plays the world of a request, beside the test, and returns a
// function that waits for its end.
func (g *rig) beside(f func(ctx context.Context) error) (wait func()) {
	g.t.Helper()
	done := make(chan error, 1)
	go func() { done <- f(g.t.Context()) }()
	return func() {
		g.t.Helper()
		if err := <-done; err != nil {
			g.t.Error(err)
		}
	}
}

// send takes q through r to its end.
func (g *rig) send(r *Route, q request) *session {
	g.t.Helper()
	s := g.open(r, q)
	s.rest()
	return s
}

// rest gives the client the rest of the response and ends the request.
func (s *session) rest() {
	s.g.t.Helper()
	switch {
	case s.u == nil, s.u.Generated != nil:
	case s.u.Source != nil:
		for ok := true; ok; {
			_, ok = s.next()
		}
	default:
		if _, err := io.Copy(s, s.u.Body); err != nil {
			s.over = err
		} else {
			s.sent(nil, true)
		}
	}
	s.close()
}

// status returns the status of the response.
func (s *session) status() int {
	switch {
	case s.refused != nil:
		return s.refused.Status
	case s.u != nil:
		return s.u.Status
	default:
		return 0
	}
}

// code returns the RZ code with which the request ends, "" for an answer.
func (s *session) code() string {
	if s.refused != nil {
		return s.refused.Code
	}
	err := s.err
	if err == nil {
		err = s.over
	}
	code, _ := errcode.CodeOf(err)
	return code
}

// attempts returns the attempts of the one call as "<candidate> <settlement>".
func (s *session) attempts() []string {
	var out []string
	for _, r := range s.records {
		for _, a := range r.Attempts {
			out = append(out, a.Candidate+" "+string(a.Settlement))
		}
	}
	return out
}

// call returns the request number n, from 0, that the provider has got.
func (g *rig) call(name string, n int) mockai.Call {
	g.t.Helper()
	calls := g.mocks[name].Calls()
	if len(calls) <= n {
		g.t.Fatalf("the provider %s has got %d calls, want more than %d", name, len(calls), n)
	}
	return calls[n]
}

// ask sends the provider a request of its own, as the Node would, and returns the
// bytes of the answer. The call counts among those of the provider.
func (g *rig) ask(name, method, target string, header http.Header, body string) []byte {
	g.t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(g.ca.Cert)
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}
	defer transport.CloseIdleConnections()
	q, err := http.NewRequestWithContext(g.t.Context(), method, strings.TrimSuffix(g.mocks[name].URL(), "/")+target, strings.NewReader(body))
	if err != nil {
		g.t.Fatal(err)
	}
	for field, values := range header {
		q.Header[field] = values
	}
	if body != "" {
		q.Header.Set("Content-Type", "application/json")
	}
	field, value := provider.KeyHeader(g.providers[name].Spec.Dialect, providerKey)
	q.Header.Set(field, value)
	resp, err := (&http.Client{Transport: transport}).Do(q)
	if err != nil {
		g.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		g.t.Fatalf("the provider %s answers %d %s, %v", name, resp.StatusCode, b, err)
	}
	return b
}

// enqueue has the provider answer its next calls with answers.
func (g *rig) enqueue(name string, answers ...mockai.Answer) {
	g.t.Helper()
	if err := g.mocks[name].Enqueue(mockai.Generate, answers...); err != nil {
		g.t.Fatal(err)
	}
}

// chat is a body of the chat completions for the model chat, with more members.
func chat(more string) string {
	if more != "" {
		more = "," + more
	}
	return `{"model":"chat","messages":[{"role":"user","content":"Say hello."}]` + more + `}`
}

// inChunks returns b, a stream of InvokeModel, with what f makes of the event in each chunk
// in the place of its base64, and everything else as it is.
func inChunks(b []byte, f func(event []byte) []byte) []byte {
	const text = `"bytes":"`
	var out []byte
	for {
		i := bytes.Index(b, []byte(text))
		if i < 0 {
			return append(out, b...)
		}
		i += len(text)
		n := bytes.IndexByte(b[i:], '"')
		if n < 0 {
			return append(out, b...)
		}
		event, err := base64.StdEncoding.AppendDecode(nil, b[i:i+n])
		if err != nil {
			event = b[i : i+n]
		}
		out, b = append(append(out, b[:i]...), f(event)...), b[i+n:]
	}
}

// readable returns got as a client reads it: a stream of InvokeModel has the words of the
// model in base64.
func readable(got string) string {
	return string(inChunks([]byte(got), func(event []byte) []byte { return event }))
}

// data returns the JSON documents of the events in an event stream.
func data(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if d, ok := strings.CutPrefix(line, "data: "); ok {
			out = append(out, d)
		}
	}
	return out
}
