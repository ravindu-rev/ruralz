// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package handlertest is test support for the request handler
// (internal/gateway/handler) and the suites that drive it: snapshot
// fixtures with compiled Routers and Filter Chains, canned Forwarders, a
// deterministic Tracer, a recording access log, recording metric handles
// and a fake connection. It never imports the handler, so the handler's
// own tests use it as well as the tests of the packages around the
// handler. Production code never imports it.
package handlertest

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/rollout"
	"github.com/ravindu-rev/ruralz/internal/gateway/router"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// ListenerName is the name of the listener a Spec without listeners gets.
const ListenerName = "public"

// DefaultTimeout is the Route timeout of a Route without one.
const DefaultTimeout = 15 * time.Second

// Route is one Route of a test snapshot.
type Route struct {
	// Name is metadata.name.
	Name string
	// Match is Route.spec.match; nil matches every request.
	Match *v1alpha1.RouteMatch
	// When is the compiled match.when, set with Match.When.
	When expr.Program
	// Listeners are the bound listeners, or the event sources of a Route with
	// match.topic; empty binds every listener of its kind, those of MQTT for a
	// Route with match.topic and those of HTTP for any other.
	Listeners []string
	// Forward answers the requests that reach the Upstream layer.
	Forward snapshot.Forwarder
	// Mutates says that Forward runs a mutation for every request.
	Mutates bool
	// Redirect answers a redirect Route's requests after onRequestHeaders;
	// nil for a Route that forwards.
	Redirect snapshot.Redirector
	// Mirrors are the Route's mirrors.
	Mirrors []*snapshot.Mirror
	// Policies are the client Policies in request order (class, scope,
	// position), each with its Phases.
	Policies []*snapshot.Policy
	// Legs are the upstream-leg Policies by Upstream name.
	Legs map[string][]*snapshot.Policy
	// Timeout is the Route timeout; 0 means DefaultTimeout. StreamTimeout is
	// that of its streams and sessions; 0 means Timeout.
	Timeout, StreamTimeout time.Duration
	// Body are the compile-time body decisions.
	Body snapshot.BodyNeeds
	// Protocol is the Upstream protocol; "" means http.
	Protocol v1alpha1.UpstreamProtocol
	// Decoder, Transcoder, Upgrade and Calls serve the Route's protocol beside
	// Forward; nil for none.
	Decoder        snapshot.Decoder
	Transcoder     snapshot.Transcoder
	Upgrade, Calls snapshot.Server
	// Internal describes the internal requests its Policies make; nil for a
	// Route that makes none.
	Internal *snapshot.Internal
	// Metrics are the Route's handles; nil records nothing.
	Metrics *emit.RouteMetrics
}

// Spec describes a test snapshot.
type Spec struct {
	// Listeners are the client listeners; empty means one http listener
	// named ListenerName.
	Listeners []*snapshot.Listener
	// EventSources are the event sources, whose messages run as requests.
	EventSources []*snapshot.EventSource
	// Routes are the Routes, indexed in order.
	Routes []Route
	// Limits are the effective limits; zero fields take DefaultLimits'.
	Limits snapshot.Limits
	// TrustedProxies is Gateway.spec.trustedProxies.
	TrustedProxies []netip.Prefix
	// TraceSampling is the root sampling ratio.
	TraceSampling float64
	// AccessLogWhen is the compiled accessLog.when; nil selects every
	// request.
	AccessLogWhen expr.Program
	// Canonical is the Revision's canonical form, whose digest the
	// snapshot carries; empty gives a fixed one.
	Canonical string
	// Metrics is the snapshot's admission plan; nil records nothing.
	Metrics emit.Plan
	// StateStore is the main State Store handle; nil has none.
	StateStore snapshot.StoreHandle
	// Validated is the pipeline output the snapshot was compiled from,
	// whose Bundle names the auth.api-key fields /tap redacts; nil has
	// none.
	Validated *hub.Validated
	// Legs runs replayed legs to named Upstreams; nil has none.
	Legs snapshot.LegRunner
	// MirrorLegs sends the Routes' mirror legs; nil has none.
	MirrorLegs snapshot.MirrorLegs
	// Letters publishes the dead letters of the event sources; nil has none.
	Letters snapshot.LetterLegs
	// Rollout counts what the snapshot answers; nil counts nothing.
	Rollout *rollout.Handle
	// ConsumerDigests are the Digests of the Consumers, by which an open connection
	// of a device knows its own again.
	ConsumerDigests map[string]snapshot.Digest
}

// DefaultLimits returns the limits of a Spec that sets none.
func DefaultLimits() snapshot.Limits {
	return snapshot.Limits{
		MaxRequestBodyBytes: 1 << 20, MaxResponseBodyBytes: 1 << 20, MaxBufferedBytes: 64 << 20,
		MaxCompositionSteps: 16, MaxRequestHeaderBytes: 64 << 10,
		MaxChunkBytes: 1 << 20, MaxLongLivedPercent: 50,
	}
}

// HTTPListener returns an http listener.
func HTTPListener(name string) *snapshot.Listener {
	return &snapshot.Listener{Name: name, Protocol: v1alpha1.ListenerProtocolHTTP, Port: 8080}
}

// MQTTListener returns an mqtt listener.
func MQTTListener(name string) *snapshot.Listener {
	return &snapshot.Listener{Name: name, Protocol: v1alpha1.ListenerProtocolMQTT, Port: 1883}
}

// Snapshot builds the snapshot s describes, with a compiled Router per
// listener and event source and fresh pins; it fails the test when a Router
// does not compile.
func Snapshot(t testing.TB, s Spec) *snapshot.Snapshot {
	t.Helper()
	lim := DefaultLimits()
	if s.Limits.MaxRequestBodyBytes != 0 {
		lim.MaxRequestBodyBytes = s.Limits.MaxRequestBodyBytes
	}
	if s.Limits.MaxResponseBodyBytes != 0 {
		lim.MaxResponseBodyBytes = s.Limits.MaxResponseBodyBytes
	}
	if s.Limits.MaxBufferedBytes != 0 {
		lim.MaxBufferedBytes = s.Limits.MaxBufferedBytes
	}
	if s.Limits.MaxCompositionSteps != 0 {
		lim.MaxCompositionSteps = s.Limits.MaxCompositionSteps
	}
	if s.Limits.MaxRequestHeaderBytes != 0 {
		lim.MaxRequestHeaderBytes = s.Limits.MaxRequestHeaderBytes
	}
	if s.Limits.MaxChunkBytes != 0 {
		lim.MaxChunkBytes = s.Limits.MaxChunkBytes
	}
	if s.Limits.MaxLongLivedPercent != 0 {
		lim.MaxLongLivedPercent = s.Limits.MaxLongLivedPercent
	}
	listeners := s.Listeners
	if len(listeners) == 0 {
		listeners = []*snapshot.Listener{HTTPListener(ListenerName)}
	}
	canonical := s.Canonical
	if canonical == "" {
		canonical = `{"apiVersion":"ruralz/v1beta1"}`
	}
	snap := &snapshot.Snapshot{
		Revision:  revision.Revision{Digest: revision.Sum([]byte(canonical)), Content: []byte(canonical)},
		Gateway:   snapshot.Gateway{AdminPort: 9901, TrustedProxies: s.TrustedProxies, Limits: lim, TraceSampling: s.TraceSampling, AccessLogWhen: s.AccessLogWhen},
		Listeners: listeners,
		Routers:   map[string]snapshot.Router{},

		EventSources: map[string]*snapshot.EventSource{},
		Metrics:      s.Metrics,
		LegChains:    map[string]*snapshot.LegChain{},
		Pins:         snapshot.NewPins(1),

		ConsumerDigests: s.ConsumerDigests,
	}
	if s.StateStore != nil {
		snap.StateStore = s.StateStore
	}
	snap.Validated, snap.Legs, snap.MirrorLegs, snap.Letters, snap.Rollout = s.Validated, s.Legs, s.MirrorLegs, s.Letters, s.Rollout
	bound := map[string][]router.Route{}
	for i := range s.Routes {
		r := &s.Routes[i]
		captures, err := router.Captures(r.Match)
		if err != nil {
			t.Fatalf("handlertest: the path template of Route %s: %v", r.Name, err)
		}
		rt := &snapshot.Route{
			Index: int32(i), Name: r.Name, View: &expr.Route{Name: r.Name}, Listeners: r.Listeners,
			Protocol: r.Protocol, Timeout: r.Timeout, StreamTimeout: r.StreamTimeout,
			Forward: r.Forward, Mutates: r.Mutates, Decoder: r.Decoder, Transcoder: r.Transcoder, Upgrade: r.Upgrade, Calls: r.Calls, Redirect: r.Redirect,
			Mirrors: r.Mirrors, Internal: r.Internal, Body: r.Body, Metrics: r.Metrics, Captures: captures,
		}
		if rt.Protocol == "" {
			rt.Protocol = v1alpha1.UpstreamProtocolHTTP
		}
		if rt.Timeout == 0 {
			rt.Timeout = DefaultTimeout
		}
		if rt.StreamTimeout == 0 {
			rt.StreamTimeout = rt.Timeout
		}
		rt.Chain = *Chain(r.Policies, r.Legs)
		for name, lc := range rt.Chain.Legs {
			snap.LegChains[name] = lc
		}
		snap.Routes = append(snap.Routes, rt)
		names := r.Listeners
		if len(names) == 0 {
			topics := r.Match != nil && r.Match.Topic != ""
			for _, l := range listeners {
				if hub.TakesDevices(l.Protocol) == topics {
					names = append(names, l.Name)
				}
			}
		}
		for _, n := range names {
			bound[n] = append(bound[n], router.Route{Index: int32(i), Name: r.Name, Match: r.Match, When: r.When})
		}
	}
	for _, l := range listeners {
		if hub.TakesDevices(l.Protocol) {
			snap.Routers[l.Name] = topics(t, l.Name, routematch.SlashLevels, bound[l.Name])
			continue
		}
		rr, err := router.Compile(l.Hostnames, bound[l.Name])
		if err != nil {
			t.Fatalf("handlertest: compile the Router of %s: %v", l.Name, err)
		}
		snap.Routers[l.Name] = rr
	}
	for _, e := range s.EventSources {
		snap.EventSources[e.Name] = e
		snap.Routers[e.Name] = topics(t, e.Name, routematch.LevelSeparator(e.Protocol), bound[e.Name])
	}
	return snap
}

// topics compiles the Router of the messages that come by name, whose topics have levels
// that sep separates.
func topics(t testing.TB, name string, sep byte, routes []router.Route) snapshot.Router {
	t.Helper()
	r, err := router.CompileTopics(sep, routes)
	if err != nil {
		t.Fatalf("handlertest: compile the Router of %s: %v", name, err)
	}
	return r
}

// Chain compiles client Policies, given in request order, and leg Policies
// by Upstream: each Phase lists its subscribers, response Phases in
// reverse; Index and Position follow the order given.
func Chain(ps []*snapshot.Policy, legs map[string][]*snapshot.Policy) *snapshot.Chain {
	c := &snapshot.Chain{Client: lists(ps), Policies: ps, Legs: map[string]*snapshot.LegChain{}}
	idx := 0
	for i, p := range ps {
		p.Index, p.Position = idx, i
		idx++
		if p.Authenticates() {
			c.AuthPolicies++
		}
	}
	names := make([]string, 0, len(legs))
	for up := range legs {
		names = append(names, up)
	}
	slices.Sort(names)
	for _, up := range names {
		for i, p := range legs[up] {
			p.Index, p.Position = idx, i
			idx++
		}
		c.Legs[up] = &snapshot.LegChain{Upstream: up, Phases: lists(legs[up])}
	}
	return c
}

// lists places ps, in request order, into per-Phase lists.
func lists(ps []*snapshot.Policy) [phase.Count][]*snapshot.Policy {
	var out [phase.Count][]*snapshot.Policy
	for ph := range phase.Count {
		for _, p := range ps {
			if p.Phases.Has(ph) {
				out[ph] = append(out[ph], p)
			}
		}
		if ph.IsResponse() {
			slices.Reverse(out[ph])
		}
	}
	return out
}

// Policy returns a compiled Policy of class running f in phases, at Route
// scope, closed, of type headers unless typ is set.
func Policy(name string, class phase.Class, typ v1alpha1.PolicyType, f filter.Filter, phases ...phase.Phase) *snapshot.Policy {
	if typ == "" {
		typ = v1alpha1.PolicyTypeHeaders
	}
	set := phase.Of(phases...)
	first, _ := set.First()
	p := &snapshot.Policy{
		Name: name, Type: typ, Class: class, Scope: phase.ScopeRoute, FailureMode: v1alpha1.FailureModeClosed,
		FirstPhase: first, Phases: set, Filter: f, SpanName: catalog.FilterSpanName(name),
		StateStoreTimeout: 20 * time.Millisecond,
	}
	if c, ok := f.(filter.Consumptive); ok {
		p.Consumptive = c
	}
	return p
}

// FilterFunc adapts a function to filter.Filter.
type FilterFunc func(ctx context.Context, p phase.Phase, x filter.Exchange) filter.Result

// Handle calls f.
func (f FilterFunc) Handle(ctx context.Context, p phase.Phase, x filter.Exchange) filter.Result {
	return f(ctx, p, x)
}

// ForwardFunc adapts a function to snapshot.Forwarder.
type ForwardFunc func(ctx context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error)

// Forward calls f.
func (f ForwardFunc) Forward(ctx context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
	return f(ctx, o)
}

// ServerFunc adapts a function to snapshot.Server.
type ServerFunc func(ctx context.Context, c snapshot.Call)

// Serve calls f.
func (f ServerFunc) Serve(ctx context.Context, c snapshot.Call) { f(ctx, c) }

// DecoderFunc adapts a function to snapshot.Decoder.
type DecoderFunc func(ctx context.Context, x filter.Exchange) (any, *filter.Response)

// Decode calls f.
func (f DecoderFunc) Decode(ctx context.Context, x filter.Exchange) (any, *filter.Response) {
	return f(ctx, x)
}

// TranscoderFunc adapts a function to snapshot.Transcoder.
type TranscoderFunc func(ctx context.Context, o *snapshot.Outbound) error

// Transcode calls f.
func (f TranscoderFunc) Transcode(ctx context.Context, o *snapshot.Outbound) error { return f(ctx, o) }

// Respond returns a Forwarder that answers every request with status,
// header and body from the named Upstream, running no leg Phase.
func Respond(upstream string, status int, header http.Header, body string) snapshot.Forwarder {
	return ForwardFunc(func(context.Context, *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		return &snapshot.UpstreamResponse{
			Status: status, Header: header.Clone(), Body: io.NopCloser(strings.NewReader(body)),
			Upstream: upstream, Endpoint: "127.0.0.1:9", Attempts: 1,
		}, nil
	})
}

// Conn is a fake connection of the handler.
type Conn struct {
	// Name is the listener name and Stripe the connection's stripe.
	Name    string
	StripeV emit.Stripe
	// PeerV is the connection peer.
	PeerV netip.AddrPort
	// CertRequested reports a handshake that requested a client
	// certificate.
	CertRequested bool
	// MetricsV are the listener handles at accept.
	MetricsV *emit.ListenerMetrics
	// MQTTV is what the listener served devices with then, nil for a listener of HTTP.
	MQTTV *snapshot.ListenerMQTT

	seq   atomic.Uint32
	cache filter.ConnCache
}

// NewConn returns a connection on listener name from peer.
func NewConn(name string, peer string) *Conn {
	return &Conn{Name: name, PeerV: netip.MustParseAddrPort(peer)}
}

// Listener returns the listener name.
func (c *Conn) Listener() string { return c.Name }

// Stripe returns the connection's stripe.
func (c *Conn) Stripe() emit.Stripe { return c.StripeV }

// Peer returns the connection peer.
func (c *Conn) Peer() netip.AddrPort { return c.PeerV }

// Cache returns the connection's memo.
func (c *Conn) Cache() *filter.ConnCache { return &c.cache }

// ClientCertRequested reports CertRequested.
func (c *Conn) ClientCertRequested() bool { return c.CertRequested }

// Metrics returns MetricsV.
func (c *Conn) Metrics() *emit.ListenerMetrics { return c.MetricsV }

// MQTT returns MQTTV.
func (c *Conn) MQTT() *snapshot.ListenerMQTT { return c.MQTTV }

// NextRequest numbers the connection's requests from 0.
func (c *Conn) NextRequest() uint32 { return c.seq.Add(1) - 1 }

// Tracer is a deterministic emit.Tracer: a valid traceparent is honored
// with its sampled flag, any other request gets the next trace ID of a
// counter, sampled when the ratio is 1 or more; it records every span.
type Tracer struct {
	next  atomic.Uint64
	mu    sync.Mutex
	spans []*Span
}

// Decide implements emit.Tracer.
func (t *Tracer) Decide(h http.Header, ratio float64, d *emit.Decision) {
	*d = emit.Decision{}
	n := t.next.Add(1)
	binary.BigEndian.PutUint64(d.ServerSpanID[:], n)
	if vs := h["Traceparent"]; len(vs) == 1 {
		if tid, sampled, ok := parseTraceparent(vs[0]); ok {
			d.TraceID, d.Remote, d.Sampled = tid, true, sampled
			return
		}
	}
	binary.BigEndian.PutUint64(d.TraceID[8:], n)
	d.Sampled = ratio >= 1
}

// DecideChild implements emit.Tracer: parent's trace and sampling, under the
// next server span ID.
func (t *Tracer) DecideChild(parent, d *emit.Decision) {
	*d = emit.Decision{TraceID: parent.TraceID, ParentSpanID: parent.ServerSpanID, Sampled: parent.Sampled, TraceState: parent.TraceState}
	binary.BigEndian.PutUint64(d.ServerSpanID[:], t.next.Add(1))
}

// parseTraceparent reads a version 00 traceparent.
func parseTraceparent(v string) (tid [16]byte, sampled, ok bool) {
	parts := strings.Split(v, "-")
	if len(parts) != 4 || parts[0] != "00" || len(parts[1]) != 32 || len(parts[2]) != 16 || len(parts[3]) != 2 {
		return tid, false, false
	}
	if _, err := hex.Decode(tid[:], []byte(parts[1])); err != nil || tid == [16]byte{} {
		return tid, false, false
	}
	return tid, parts[3] == "01", true
}

// StartServer implements emit.Tracer.
func (t *Tracer) StartServer(ctx context.Context, d *emit.Decision, method string, a emit.ServerAttrs) (context.Context, emit.Span) {
	return t.start(ctx, &Span{Kind: "server", Name: method, Server: a, Sampled: d.Sampled, ID: d.ServerSpanID, Parent: d.ParentSpanID})
}

// StartMessage implements emit.Tracer.
func (t *Tracer) StartMessage(ctx context.Context, d *emit.Decision, a emit.MessageAttrs) (context.Context, emit.Span) {
	return t.start(ctx, &Span{Kind: "message", Name: catalog.SpanProcess, Message: a, Sampled: d.Sampled, ID: d.ServerSpanID, Parent: d.ParentSpanID})
}

// StartRouteMatch implements emit.Tracer.
func (t *Tracer) StartRouteMatch(ctx context.Context) (context.Context, emit.Span) {
	return t.start(ctx, &Span{Kind: "match", Name: catalog.SpanRouteMatch})
}

// StartFilter implements emit.Tracer.
func (t *Tracer) StartFilter(ctx context.Context, name string, _ emit.FilterAttrs) (context.Context, emit.Span) {
	return t.start(ctx, &Span{Kind: "filter", Name: name})
}

// StartUpstream implements emit.Tracer.
func (t *Tracer) StartUpstream(ctx context.Context, name string, a emit.UpstreamAttrs) (context.Context, emit.Span) {
	return t.start(ctx, &Span{Kind: "upstream", Name: name, Upstream: a})
}

// spanKey is the context key of the span that the next one begins in.
type spanKey struct{}

// start records s, which begins in the span of ctx.
func (t *Tracer) start(ctx context.Context, s *Span) (context.Context, emit.Span) {
	s.Under, _ = ctx.Value(spanKey{}).(*Span)
	t.add(s)
	return context.WithValue(ctx, spanKey{}, s), s
}

// ContextWithSpan implements emit.Tracer.
func (*Tracer) ContextWithSpan(ctx context.Context, s emit.Span) context.Context {
	return context.WithValue(ctx, spanKey{}, s)
}

// Inject implements emit.Tracer: it writes the decision's traceparent.
func (*Tracer) Inject(_ context.Context, d *emit.Decision, h http.Header) {
	flags := "00"
	if d.Sampled {
		flags = "01"
	}
	h["Traceparent"] = []string{"00-" + hex.EncodeToString(d.TraceID[:]) + "-" + hex.EncodeToString(d.ServerSpanID[:]) + "-" + flags}
}

func (t *Tracer) add(s *Span) {
	t.mu.Lock()
	defer t.mu.Unlock()
	s.Attrs = map[string]string{}
	t.spans = append(t.spans, s)
}

// Spans returns the spans started so far, of kind when it is not empty, without those
// of an attempt of a message that was none.
func (t *Tracer) Spans(kind string) []*Span {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []*Span
	for _, s := range t.spans {
		if (kind == "" || s.Kind == kind) && !s.gone() {
			out = append(out, s)
		}
	}
	return out
}

// Forget lets go of the spans started so far.
func (t *Tracer) Forget() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.spans = nil
}

// Span is one recorded span.
type Span struct {
	Kind, Name string
	Server     emit.ServerAttrs
	Upstream   emit.UpstreamAttrs
	Message    emit.MessageAttrs
	Sampled    bool
	// ID and Parent are the span IDs of the decision of a server span or of one of a
	// message.
	ID, Parent [8]byte
	// Under is the span that this one began in, and nil for a server span and one of a
	// message.
	Under *Span

	mu     sync.Mutex
	Attrs  map[string]string
	Events []string
	Status int
	Code   string
	// Error is the error.type with which it ended.
	Error string
	Ended bool
	// Discarded says that the attempt of a message was none.
	Discarded bool
	// System, Input and Output are its text, as far as it has one, whose memory it
	// has given back.
	System, Input, Output string
	// content is the text that it has while it is open, or waits.
	content emit.Content
	awaits  bool
}

var (
	_ emit.ContentSpan = (*Span)(nil)
	_ emit.MessageSpan = (*Span)(nil)
)

// SetAttr implements emit.Span. An attribute that comes behind the end fails loudly,
// for it is lost.
func (s *Span) SetAttr(key string, v slog.Value) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Ended {
		panic("handlertest: " + key + " of a span that has ended")
	}
	s.Attrs[key] = v.String()
}

// Await implements emit.ContentSpan.
func (s *Span) Await() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.awaits = !s.Ended
}

// SetContent implements emit.ContentSpan. A text for a span that has ended and waits
// for none fails loudly, for it is lost.
func (s *Span) SetContent(c emit.Content) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Ended && !s.awaits {
		panic("handlertest: a text for a span that has ended")
	}
	s.drop()
	s.content, s.awaits = c, false
	s.finish()
}

// finish exports the span once it has ended and waits for nothing.
func (s *Span) finish() {
	if !s.Ended || s.awaits {
		return
	}
	s.System, s.Input, s.Output = string(s.content.SystemInstructions), string(s.content.InputMessages), string(s.content.OutputMessages)
	s.drop()
}

// drop gives back the memory of the text.
func (s *Span) drop() {
	if s.content.Release != nil {
		s.content.Release()
	}
	s.content = emit.Content{}
}

// Texts returns the text of the span, which is there once it is exported, and whether
// that still waits for it.
func (s *Span) Texts() (system, input, output string, awaits bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.System, s.Input, s.Output, s.awaits
}

// Attributes returns a copy of the attributes.
func (s *Span) Attributes() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.Attrs)
}

// Event implements emit.Span: Events gets "<name> <code>".
func (s *Span) Event(name, code string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Events = append(s.Events, name+" "+code)
}

// SpanID implements emit.Span.
func (*Span) SpanID() [8]byte { return [8]byte{1} }

// End implements emit.Span; a second End fails loudly.
func (s *Span) End(status int, code, errorType string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Ended {
		panic("handlertest: span ended twice")
	}
	s.Status, s.Code, s.Error, s.Ended = status, code, errorType, true
	s.finish()
}

// Discard implements emit.MessageSpan; one of an attempt that is never none, and one
// that has ended, fails loudly.
func (s *Span) Discard() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Ended || !s.Message.Tentative {
		panic("handlertest: a span is discarded that has ended, or whose attempt is one")
	}
	s.Ended, s.Discarded = true, true
}

// gone reports whether s is below the span of an attempt that was none, or is that.
func (s *Span) gone() bool {
	for ; s != nil; s = s.Under {
		s.mu.Lock()
		gone := s.Discarded
		s.mu.Unlock()
		if gone {
			return true
		}
	}
	return false
}

// Attr returns the attribute key.
func (s *Span) Attr(key string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Attrs[key]
}

// Done reports whether the span ended, with its status and code.
func (s *Span) Done() (ended bool, status int, code string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Ended, s.Status, s.Code
}

// AccessLog is a recording emit.AccessLog: Submit keeps a copy of each
// record, failure modes included.
type AccessLog struct {
	mu   sync.Mutex
	recs []emit.AccessRecord
}

// Acquire implements emit.AccessLog.
func (*AccessLog) Acquire() *emit.AccessRecord { return &emit.AccessRecord{} }

// Submit implements emit.AccessLog.
func (l *AccessLog) Submit(r *emit.AccessRecord) {
	c := *r
	c.FailureModes, c.AI = slices.Clone(r.FailureModes), slices.Clone(r.AI)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.recs = append(l.recs, c)
}

// Records returns the submitted records.
func (l *AccessLog) Records() []emit.AccessRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.recs)
}

// Forget lets go of the records submitted so far.
func (l *AccessLog) Forget() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.recs = nil
}
