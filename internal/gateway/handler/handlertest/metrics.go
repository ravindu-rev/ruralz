// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handlertest

import (
	"slices"
	"sync"
	"sync/atomic"

	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Counter is a readable emit.Counter.
type Counter struct{ n atomic.Int64 }

// Add implements emit.Counter.
func (c *Counter) Add(_ emit.Stripe, n uint64) { c.n.Add(int64(n)) } //nolint:gosec // G115: test counts stay small.

// Value returns the count.
func (c *Counter) Value() int64 { return c.n.Load() }

// Gauge is a readable emit.Gauge.
type Gauge struct{ v atomic.Int64 }

// Add implements emit.Gauge.
func (g *Gauge) Add(_ emit.Stripe, d int64) { g.v.Add(d) }

// Set implements emit.Gauge.
func (g *Gauge) Set(v int64) { g.v.Store(v) }

// Value returns the value.
func (g *Gauge) Value() int64 { return g.v.Load() }

// Histogram is a readable emit.Histogram keeping every value and exemplar.
type Histogram struct {
	mu        sync.Mutex
	values    []uint64
	exemplars []emit.Exemplar
}

// Record implements emit.Histogram.
func (h *Histogram) Record(_ emit.Stripe, v uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.values = append(h.values, v)
}

// RecordExemplar implements emit.Histogram.
func (h *Histogram) RecordExemplar(s emit.Stripe, v uint64, ex emit.Exemplar) {
	h.Record(s, v)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.exemplars = append(h.exemplars, ex)
}

// Values returns the recorded values.
func (h *Histogram) Values() []uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.values)
}

// Exemplars returns the recorded exemplars.
func (h *Histogram) Exemplars() []emit.Exemplar {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.exemplars)
}

// StatusCounter is a readable emit.StatusCounter keeping each status.
type StatusCounter struct {
	mu       sync.Mutex
	statuses []int
}

// Inc implements emit.StatusCounter.
func (c *StatusCounter) Inc(_ emit.Stripe, status int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.statuses = append(c.statuses, status)
}

// Statuses returns the counted statuses in order.
func (c *StatusCounter) Statuses() []int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.statuses)
}

// CodeCounter is a readable emit.CodeCounter keeping each code.
type CodeCounter struct {
	mu    sync.Mutex
	codes []string
}

// Inc implements emit.CodeCounter.
func (c *CodeCounter) Inc(_ emit.Stripe, code string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.codes = append(c.codes, code)
}

// Codes returns the counted codes in order.
func (c *CodeCounter) Codes() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.codes)
}

// ListenerRequest is one ruralz_http_listener_requests_total increment.
type ListenerRequest struct {
	Protocol, Status, Origin int
}

// ListenerRequests is a readable emit.ListenerRequests.
type ListenerRequests struct {
	mu     sync.Mutex
	events []ListenerRequest
}

// Inc implements emit.ListenerRequests.
func (l *ListenerRequests) Inc(_ emit.Stripe, protocol, status, origin int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, ListenerRequest{Protocol: protocol, Status: status, Origin: origin})
}

// Events returns the increments in order.
func (l *ListenerRequests) Events() []ListenerRequest {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.events)
}

// Listener is a listener's readable handles; M is what a snapshot holds.
type Listener struct {
	M            *emit.ListenerMetrics
	Requests     *ListenerRequests
	Gateway      *Histogram
	RequestBody  *Histogram
	ResponseBody *Histogram
	Active       *Gauge
	// Sessions are indexed by protocol, as emit.ListenerMetrics.Session is.
	Sessions map[int]*Histogram
	Devices  *DeviceHandles
}

// DeviceHandles are a listener's readable handles for its devices, with the indexes of
// emit.DeviceMetrics.
type DeviceHandles struct {
	Connections [emit.NumMQTTVersions]*Gauge
	Connects    [emit.NumMQTTVersions][emit.NumConnectResults]*Counter
	Disconnects [emit.NumDisconnectReasons]*Counter
	Messages    [emit.NumIngressResults]*Counter
}

// NewDevices returns readable handles for the devices of a listener, and what a snapshot holds of
// them.
func NewDevices() (*DeviceHandles, emit.DeviceMetrics) {
	h, m := &DeviceHandles{}, emit.DeviceMetrics{}
	for v := range h.Connections {
		h.Connections[v] = &Gauge{}
		m.Connections[v] = h.Connections[v]
		for r := range h.Connects[v] {
			h.Connects[v][r] = &Counter{}
			m.Connects[v][r] = h.Connects[v][r]
		}
	}
	for r := range h.Disconnects {
		h.Disconnects[r] = &Counter{}
		m.Disconnects[r] = h.Disconnects[r]
	}
	for r := range h.Messages {
		h.Messages[r] = &Counter{}
		m.Messages[r] = h.Messages[r]
	}
	return h, m
}

// NewListener returns readable listener handles.
func NewListener() *Listener {
	l := &Listener{Requests: &ListenerRequests{}, Gateway: &Histogram{}, RequestBody: &Histogram{}, ResponseBody: &Histogram{}, Active: &Gauge{}}
	l.M = &emit.ListenerMetrics{
		Requests: l.Requests, GatewayDuration: l.Gateway, RequestBody: l.RequestBody, ResponseBody: l.ResponseBody,
		Active: l.Active, TLSHandshake: &Histogram{},
	}
	l.Devices, l.M.Devices = NewDevices()
	for p := range l.M.OpenConns {
		l.M.OpenConns[p] = &Gauge{}
		for r := range l.M.Conns[p] {
			l.M.Conns[p][r] = &Counter{}
		}
	}
	l.Sessions = make(map[int]*Histogram, emit.NumSessionProtocols)
	for i := range l.M.Sessions {
		h := &Histogram{}
		l.M.Sessions[i], l.Sessions[emit.NumProtocols+i] = h, h
	}
	return l
}

// RouteHandles are a Route's readable handles; M is what a snapshot holds.
type RouteHandles struct {
	M        *emit.RouteMetrics
	Requests *StatusCounter
	Duration *Histogram
	Cache    [emit.NumCacheResults]*Counter
	// Buffered is RouteMetrics.SSEBuffered.
	Buffered *Counter
	// Operations are RouteMetrics.Operations.Results, by the emit.Operation* result, and
	// Lasted its Durations, by the emit.Operation* type.
	Operations [emit.NumOperationResults]*Counter
	Lasted     [emit.NumOperationTypes]*Histogram
}

// NewRoute returns readable Route handles.
func NewRoute() *RouteHandles {
	r := &RouteHandles{Requests: &StatusCounter{}, Duration: &Histogram{}, Buffered: &Counter{}}
	r.M = &emit.RouteMetrics{Requests: r.Requests, Duration: r.Duration, SSEBuffered: r.Buffered, AI: emit.NoopRouteAI()}
	for i := range r.Cache {
		r.Cache[i] = &Counter{}
		r.M.Cache[i] = r.Cache[i]
	}
	for i := range r.M.Revalidations {
		r.M.Revalidations[i] = &Counter{}
	}
	for i := range r.Operations {
		r.Operations[i] = &Counter{}
		r.M.Operations.Results[i] = r.Operations[i]
	}
	for i := range r.Lasted {
		r.Lasted[i] = &Histogram{}
		r.M.Operations.Durations[i] = r.Lasted[i]
	}
	return r
}

// Node are the Node-wide readable handles; M is what the handler takes.
type Node struct {
	M         *emit.NodeMetrics
	Responses *CodeCounter
	Skipped   *Counter
	CELErrors *Counter
	// Captures are indexed by the emit.AICapture* reason.
	Captures [emit.NumAICaptureLossReasons]*Counter
}

// NewNode returns readable Node handles.
func NewNode() *Node {
	n := &Node{Responses: &CodeCounter{}, Skipped: &Counter{}, CELErrors: &Counter{}}
	n.M = &emit.NodeMetrics{
		NodeResponses: n.Responses, GatewayDurationSkipped: n.Skipped, BufferedBytes: &Gauge{},
		TapEventsDropped: &Counter{}, AccessLogCELErrors: n.CELErrors,
	}
	for i := range n.Captures {
		n.Captures[i] = &Counter{}
		n.M.AICaptures[i] = n.Captures[i]
	}
	return n
}

// MirrorHandles are a Route mirror's readable handles; M is what a
// snapshot holds.
type MirrorHandles struct {
	M       *emit.MirrorMetrics
	Results [emit.NumMirrorResults]*Counter
}

// NewMirror returns readable Route mirror handles.
func NewMirror() *MirrorHandles {
	m := &MirrorHandles{M: &emit.MirrorMetrics{}}
	for i := range m.Results {
		m.Results[i] = &Counter{}
		m.M.Results[i] = m.Results[i]
	}
	return m
}

// UpstreamHandles are an Upstream's readable handles; M is what the compiler
// takes, whose other handles are nil, which the Upstream layer fills.
type UpstreamHandles struct {
	M *emit.UpstreamMetrics
	// CELErrors are indexed by the emit.CEL* field.
	CELErrors [emit.NumCELFields]*Counter
}

// NewUpstream returns readable Upstream handles.
func NewUpstream() *UpstreamHandles {
	u := &UpstreamHandles{M: &emit.UpstreamMetrics{}}
	for i := range u.CELErrors {
		u.CELErrors[i] = &Counter{}
		u.M.CELErrors[i] = u.CELErrors[i]
	}
	return u
}

// Money is a readable emit.MoneyCounter.
type Money struct {
	mu  sync.Mutex
	sum price.Cost
}

// Add implements emit.MoneyCounter.
func (m *Money) Add(_ emit.Stripe, c price.Cost) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sum = m.sum.Add(c)
}

// Value returns the sum.
func (m *Money) Value() price.Cost {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sum
}

// maxCandidates is how many candidates an AIModel of a test may have, and maxTiers how
// many Tiers its Consumers.
const (
	maxCandidates = 8
	maxTiers      = 4
)

// AICallHandles are the readable handles of a candidate; M is what a call of it records
// into.
type AICallHandles struct {
	M *emit.AICallMetrics
	// Tokens are indexed by the emit.AITokens* type, Cost by the index of the Tier,
	// Failed by the emit.AIError* class and UsageMissing by the emit.AIUsage* reason.
	Tokens                                              [emit.NumAITokenTypes]*Counter
	Cost                                                [maxTiers]*Money
	Failed                                              [emit.NumAIAttemptErrorClasses]*Counter
	UsageMissing                                        [emit.NumAIUsageMissingReasons]*Counter
	Unpriced, MarkersDropped, Unfit, Settled, Abandoned *Counter
	Duration, FirstToken, PerOutputChunk, EstimateError *Histogram
}

// newAICall returns readable handles of a candidate.
func newAICall() *AICallHandles {
	h := &AICallHandles{
		Unpriced: &Counter{}, MarkersDropped: &Counter{}, Unfit: &Counter{}, Settled: &Counter{}, Abandoned: &Counter{},
		Duration: &Histogram{}, FirstToken: &Histogram{}, PerOutputChunk: &Histogram{}, EstimateError: &Histogram{},
	}
	h.M = &emit.AICallMetrics{Cost: make([]emit.MoneyCounter, maxTiers), AIModelCallMetrics: &emit.AIModelCallMetrics{
		Unpriced: h.Unpriced, Duration: h.Duration, FirstToken: h.FirstToken, PerOutputChunk: h.PerOutputChunk, MarkersDropped: h.MarkersDropped, Unfit: h.Unfit,
		AIProviderMetrics: &emit.AIProviderMetrics{Settled: h.Settled, Abandoned: h.Abandoned, EstimateError: h.EstimateError},
	}}
	for i := range h.Tokens {
		h.Tokens[i] = &Counter{}
		h.M.Tokens[i] = h.Tokens[i]
	}
	for i := range h.Cost {
		h.Cost[i] = &Money{}
		h.M.Cost[i] = h.Cost[i]
	}
	for i := range h.Failed {
		h.Failed[i] = &Counter{}
		h.M.Failed[i] = h.Failed[i]
	}
	for i := range h.UsageMissing {
		h.UsageMissing[i] = &Counter{}
		h.M.UsageMissing[i] = h.UsageMissing[i]
	}
	return h
}

// AIModelHandles are the readable handles of an AIModel on a Route; M is what the
// compiler takes, and Candidates are those of its candidates.
type AIModelHandles struct {
	M          *emit.AIModelMetrics
	Candidates [maxCandidates]*AICallHandles
}

// NewAIModel returns readable handles for an AIModel of at most maxCandidates
// candidates.
func NewAIModel() *AIModelHandles {
	h := &AIModelHandles{M: &emit.AIModelMetrics{Candidates: make([]*emit.AICallMetrics, maxCandidates)}}
	for i := range h.Candidates {
		h.Candidates[i] = newAICall()
		h.M.Candidates[i] = h.Candidates[i].M
	}
	f := &emit.AIFallbackMetrics{
		Provider: make([]int, maxCandidates), Providers: maxCandidates, Counters: make([][emit.NumAIErrorClasses]emit.Counter, maxCandidates*maxCandidates),
	}
	for i := range f.Provider {
		f.Provider[i] = i
	}
	for i := range f.Counters {
		for class := range f.Counters[i] {
			f.Counters[i][class] = &Counter{}
		}
	}
	h.M.Fallbacks = f
	return h
}

// Fallbacks returns every Provider Fallback counted, how often by the indexes of the
// candidate that failed and of the next one, and by the emit.AIError* class.
func (h *AIModelHandles) Fallbacks() map[[3]int]int64 {
	out := map[[3]int]int64{}
	for i, classes := range h.M.Fallbacks.Counters {
		for class := range classes {
			if c, ok := classes[class].(*Counter); ok && c.Value() != 0 {
				out[[3]int{i / maxCandidates, i % maxCandidates, class}] = c.Value()
			}
		}
	}
	return out
}

// Plan is an emit.Plan over readable handles, created on first use; its
// Route("_unmatched") is the requests no Route matched.
type Plan struct {
	mu        sync.Mutex
	listeners map[string]*Listener
	routes    map[string]*RouteHandles
	upstreams map[string]*UpstreamHandles
	mirrors   map[[2]string]*MirrorHandles
	models    map[[2]string]*AIModelHandles
}

// NewPlan returns an empty Plan.
func NewPlan() *Plan {
	return &Plan{
		listeners: map[string]*Listener{}, routes: map[string]*RouteHandles{}, upstreams: map[string]*UpstreamHandles{},
		mirrors: map[[2]string]*MirrorHandles{}, models: map[[2]string]*AIModelHandles{},
	}
}

// handlesOf returns the handles at k of m, made by of on first use.
func handlesOf[K comparable, H any](mu *sync.Mutex, m map[K]*H, k K, of func() *H) *H {
	mu.Lock()
	defer mu.Unlock()
	h := m[k]
	if h == nil {
		h = of()
		m[k] = h
	}
	return h
}

// Mirror implements emit.Plan.
func (p *Plan) Mirror(route, upstream string) *emit.MirrorMetrics {
	return p.MirrorHandles(route, upstream).M
}

// MirrorHandles returns the readable handles of the mirror of route to
// upstream.
func (p *Plan) MirrorHandles(route, upstream string) *MirrorHandles {
	return handlesOf(&p.mu, p.mirrors, [2]string{route, upstream}, NewMirror)
}

// Listener implements emit.Plan.
func (p *Plan) Listener(name string) *emit.ListenerMetrics { return p.ListenerHandles(name).M }

// Route implements emit.Plan.
func (p *Plan) Route(name string) *emit.RouteMetrics { return p.RouteHandles(name).M }

// Upstream implements emit.Plan.
func (p *Plan) Upstream(name string) *emit.UpstreamMetrics { return p.UpstreamHandles(name).M }

// UpstreamHandles returns the readable handles of Upstream name.
func (p *Plan) UpstreamHandles(name string) *UpstreamHandles {
	return handlesOf(&p.mu, p.upstreams, name, NewUpstream)
}

// Policy implements emit.Plan; no handle is readable.
func (*Plan) Policy(string) *emit.PolicyMetrics { return nil }

// AICredential implements emit.Plan; no handle is readable.
func (*Plan) AICredential(string) *emit.CredentialMetrics { return emit.NoopCredential() }

// AIModel implements emit.Plan.
func (p *Plan) AIModel(route, aimodel string) *emit.AIModelMetrics {
	return p.AIModelHandles(route, aimodel).M
}

// AIModelHandles returns the readable handles of the AIModel on route.
func (p *Plan) AIModelHandles(route, aimodel string) *AIModelHandles {
	return handlesOf(&p.mu, p.models, [2]string{route, aimodel}, NewAIModel)
}

// ListenerHandles returns the readable handles of listener name.
func (p *Plan) ListenerHandles(name string) *Listener {
	return handlesOf(&p.mu, p.listeners, name, NewListener)
}

// RouteHandles returns the readable handles of Route name.
func (p *Plan) RouteHandles(name string) *RouteHandles {
	return handlesOf(&p.mu, p.routes, name, NewRoute)
}
