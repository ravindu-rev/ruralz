// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package snapshot is the compiled, immutable form of one Revision that
// the request path reads lock-free: Routers per listener and event source,
// compiled Routes with per-Phase Filter arrays and forwarders, listener and
// Gateway settings, compiled Consumers, CEL programs and metric handles. It is
// built by internal/gateway/compile, published and retired by
// internal/gateway/retire, and read by the handler, executor, Router and
// Upstream layer. It also fixes the request-path contracts between those
// packages: Forwarder and Outbound (handler to Upstream layer), LegHooks
// and LegRun (Upstream layer to executor), RequestBody (body buffering to
// Upstream layer), RequestState (exchange to executor), Redirector
// (redirect to handler), Decoder, Server and Call (the protocols beside
// HTTP to handler), Transcoder and Transcoding (a leg that speaks another
// protocol than its client, to handler and Upstream layer), LegStream
// (Upstream layer to whoever reads a leg's response as a stream), and
// MirrorSink and MirrorLegs (Upstream layer to handler, mirror legs to
// Upstream layer). It holds data and interfaces only, plus the pin stripes
// and the once-only end of a LegStream.
package snapshot

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/rollout"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Snapshot is one compiled Revision. Every field is immutable after
// publication; resources are closed only at zero pins when no newer
// snapshot shares them. Resolved secrets and Endpoint sets live beside it
// and change copy-on-write.
type Snapshot struct {
	// Revision is the digest and exact canonical bytes (/config/dump, LKG).
	Revision revision.Revision
	// Validated is the pipeline output the snapshot was compiled from.
	Validated *hub.Validated
	// Gateway holds the Node-wide settings of the Revision.
	Gateway Gateway
	// Listeners are the client listeners in name order.
	Listeners []*Listener
	// EventSources are the event sources by name.
	EventSources map[string]*EventSource
	// Routers holds one Router per listener and per event source, by its name, which
	// no two of them share.
	Routers map[string]Router
	// Routes are indexed by Route.Index.
	Routes []*Route
	// Documents finds the GraphQL document that a request names by its hash
	// alone, for a Router that compares the operation of a request whose Route
	// is not known yet: the documents that clients of the Node registered and
	// those that a Policy trusts. nil when no Route has match.graphql.
	Documents graphql.Documents
	// Consumers are the compiled Consumers by name.
	Consumers map[string]*expr.Consumer
	// ConsumerDigests says, by name, what each Consumer is but for its
	// credentials, for the open connections of devices (ListenerMQTT); nil
	// without an mqtt or mqtts listener.
	ConsumerDigests map[string]Digest
	// Programs is the CEL program set, passed as prev to the next Builder.
	Programs expr.ProgramSet
	// Metrics is the admission plan of the Revision.
	Metrics emit.Plan
	// Binding is the snapshot's metric label-set binding (emit.Meter.Bind).
	// Activation sets it just before publication; the retirer calls Retire
	// when the snapshot is retired and Release at zero pins.
	Binding emit.Binding
	// Rollout counts what the snapshot answers for the Rollout that
	// assigned its Revision, set just before publication as Binding is;
	// nil in file mode, which counts nothing.
	Rollout *rollout.Handle
	// LegChains are the upstream-leg chains by Upstream name; Route chains
	// share these values (a leg chain depends only on its Upstream).
	LegChains map[string]*LegChain
	// Legs runs one leg to a named Upstream outside a Route's forwarding
	// plan (Response Cache revalidation through internal/gateway/replay).
	Legs LegRunner
	// MirrorLegs sends the mirror legs of the Routes' mirrors.
	MirrorLegs MirrorLegs
	// Letters publishes the dead letters of the event sources.
	Letters LetterLegs
	// StateStore and CacheStore are the retained State Store handles.
	StateStore, CacheStore StoreHandle
	// Resources are closed at zero pins unless a newer snapshot shares them.
	Resources []io.Closer
	// EngineMemoryBytes and EngineEntities are the Revision-wide use of
	// its distinct authz.opa and authz.cedar engines: their estimated
	// compiled memory and their Cedar entities, which the activation
	// reports (ruralz_config_engine_memory_bytes,
	// ruralz_config_engine_entities).
	EngineMemoryBytes int64
	EngineEntities    int
	// PluginTimeout is the largest limits.timeout of the Plugins its
	// Policies run, 0 when none: a guest call goes on that long after its
	// request was ended, so the pins of an ending snapshot may take as much
	// longer to reach zero (docs/architecture/03-data-plane.md "Why no
	// in-flight request is dropped").
	PluginTimeout time.Duration
	// Pins counts requests running on the snapshot.
	Pins *Pins
	// Streams are its long-lived streams and sessions, which the Node's
	// stream.Registry guards and tells to go away once the snapshot becomes
	// closing.
	Streams stream.Group
}

// StoreHandle is a snapshot's reference to a State Store driver.
//
// internal/gateway/retire releases each StoreHandle instance exactly once,
// when the last live snapshot holding it is freed. Instances are compared
// by identity, so implementations must be comparable pointer types: a
// value that cannot be compared is treated as unshared and released at
// every free. One instance set as both StateStore and CacheStore counts
// once. The snapshot compiler therefore either opens a new handle per
// snapshot and role (one reference each) or carries the previous
// snapshot's instance over without retaining it again. Retaining a
// carried-over instance once per snapshot leaks references, and the old
// driver never closes.
type StoreHandle interface {
	Store() statestore.Store
	Enqueuer() statestore.Enqueuer
	Release()
}

// Gateway holds the compiled Gateway settings.
type Gateway struct {
	// AdminPort is spec.admin.port (default 9901).
	AdminPort int
	// TrustedProxies is spec.trustedProxies.
	TrustedProxies []netip.Prefix
	// Limits are the effective limits.
	Limits Limits
	// TraceSampling is the root ratio (default 0.01).
	TraceSampling float64
	// OTLPEndpoint is spec.telemetry.otlp.endpoint, "" for none.
	OTLPEndpoint string
	// AccessLogWhen is the compiled accessLog.when; nil selects every request.
	AccessLogWhen expr.Program
	// StateStoreTimeout is the default Policy stateStoreTimeout.
	StateStoreTimeout time.Duration
}

// Limits are effective Node limits of the Revision (bytes after decoding).
type Limits struct {
	MaxRequestBodyBytes  int64
	MaxResponseBodyBytes int64
	MaxBufferedBytes     int64
	MaxCompositionSteps  int
	// MaxChunkBytes caps one chunk of a stream; unless limits.maxChunkBytes
	// sets it, it is at most the stream share of MaxBufferedBytes.
	MaxChunkBytes int64
	// MaxLongLivedPercent is the share of the Node's in-flight units that
	// long-lived operations may hold together
	// (docs/architecture/03-data-plane.md "Bounded resources").
	MaxLongLivedPercent int
	// MaxRequestHeaderBytes is min(configured, 256 KiB).
	MaxRequestHeaderBytes int64
	// HeaderLimitCapped raises header_limit_capped while active.
	HeaderLimitCapped bool
}

// Listener is one compiled client listener.
type Listener struct {
	Name          string
	Protocol      v1alpha1.ListenerProtocol
	Port          int
	ProxyProtocol bool
	// Hostnames limits the listener; empty accepts any host.
	Hostnames []string
	// TLS is set for https and mqtts.
	TLS *ListenerTLS
	// MQTT is set for mqtt and mqtts, whose connections are those of devices.
	MQTT *ListenerMQTT
	// HTTP3 serves HTTP/3 on the UDP port of the same number; https only.
	HTTP3 bool
	// AltSvc is the Alt-Svc field of every HTTP/1.1 and HTTP/2 response,
	// which sends clients to HTTP/3: one value, read-only, or nil without
	// HTTP3.
	AltSvc  []string
	Metrics *emit.ListenerMetrics
}

// ListenerKey is the identity that decides whether a Hot Reload needs a
// new TCP socket: TLS, hostnames and HTTP/3 changes never do.
type ListenerKey struct {
	Name          string
	Port          int
	Protocol      v1alpha1.ListenerProtocol
	ProxyProtocol bool
}

// Key returns the listener identity.
func (l *Listener) Key() ListenerKey {
	return ListenerKey{Name: l.Name, Port: l.Port, Protocol: l.Protocol, ProxyProtocol: l.ProxyProtocol}
}

// ListenerTLS is read by GetConfigForClient for new handshakes.
type ListenerTLS struct {
	// MinVersion is tls.VersionTLS13 (default) or VersionTLS12.
	MinVersion uint16
	// Certificates in name order; values come from the secret Store.
	Certificates []Certificate
	// RequestClientCert is true when a Route bound to the https listener has
	// auth.mtls in its effective chain, or when that is the Policy that signs
	// the devices of the mqtts listener in.
	RequestClientCert bool
}

// ListenerMQTT is what a listener needs to serve devices
// (docs/architecture/07-multi-protocol.md "MQTT listeners").
type ListenerMQTT struct {
	// MaxConnections bounds the open connections of the listener.
	MaxConnections int
	// MaxKeepAlive is the longest keep-alive that the Node accepts.
	MaxKeepAlive time.Duration
	// ReceiveMaximum bounds how many messages of one connection run at once.
	ReceiveMaximum int
	// SignIn is the chain that judges the CONNECT of a device: the one Policy
	// that mqtt.authentication names, in onRequestHeaders.
	SignIn Chain
	// Keeper is the Filter of that Policy, which judges the sign-in of an open
	// connection.
	Keeper filter.Keeper
	// Digest says what the open connections of the listener go by.
	Digest Digest
}

// Digest says what something of a Revision is, by its content: it is another one
// where the content is, whichever snapshot holds it. An open connection of a device
// outlives the snapshot of its sign-in, and tells by the digests of a later one
// whether the sign-in still stands: that of its listener, over the port, the protocol,
// proxyProtocol, the tls block, the name in mqtt.authentication and the spec of that
// Policy, and that of its Consumer, over the labels and the spec but for the
// credentials, which the Policy judges by themselves (filter.Keeper)
// (docs/architecture/07-multi-protocol.md "Life of a connection").
type Digest [sha256.Size]byte

// Certificate references one served certificate and key.
type Certificate struct {
	Name        string
	Certificate secret.Ref
	PrivateKey  secret.Ref
}

// Router is the compiled Router of one listener or one event source
// (internal/gateway/router).
type Router interface {
	// Match selects a Route. params is caller storage for the winner's
	// captures; with room for them, Match allocates nothing outside
	// match.when and the decoding of percent-encoded captures.
	Match(q *MatchRequest, params []expr.Param) MatchResult
}

// MatchRequest is the request data routing uses: what stands before the body,
// and of the body what Operation says.
type MatchRequest struct {
	// Host is the request host (r.Host); the Router normalizes it.
	Host string
	// Path is the normalized path (routematch.NormalizePath). For a message it is that
	// of its topic (routematch.TopicPath).
	Path   string
	Method string
	Header http.Header
	// Vars is the pre-route activation (request, source, now, region) for
	// match.when; Match sets its request.pathParams.
	Vars *expr.Vars
	// Operation is what the request was found to carry for match.graphql. Only
	// a Router that has such a Route next asks for it (MatchResult.Undecided),
	// so it is zero for every other request.
	Operation Operation
}

// Operation is what is known of the GraphQL operation that a request carries
// (docs/architecture/07-multi-protocol.md "Route selection by operation").
type Operation struct {
	// Read is set once the request was read for its operation, and None too
	// when it can carry none, which no match.graphql matches.
	Read, None bool
	// Call is set beside None for a gRPC, gRPC-Web or Connect call in JSON. Behind a
	// Route with match.graphql the next Route that matches it gets it only with
	// match.grpc, since the header section of any request can say that it is one.
	Call bool
	// Known says which members of Selector are known, the others being empty.
	Known graphql.Needs
	graphql.Selector
}

// MatchResult is the Router's answer.
type MatchResult struct {
	// Route is the index into Snapshot.Routes; -1 means RZ-RT-001.
	Route int32
	// Params are template captures.
	Params []expr.Param
	// Err is a match.when runtime error: RZ-RT-006, no fallthrough.
	Err error
	// Undecided is set when the Route that comes next has match.graphql and
	// MatchRequest.Operation does not say whether it matches: the request is to
	// be read for Needs, the members that the Route compares, and matched
	// again. Route is -1 then.
	Undecided bool
	Needs     graphql.Needs
}

// Route is one compiled Route.
type Route struct {
	Index int32
	Name  string
	// View is the CEL route variable.
	View *expr.Route
	// Listeners are the names, in order, of the listeners or of the event sources that
	// the Route takes its requests from.
	Listeners []string
	// Protocol is the protocol of the Route's upstreams, all of one
	// protocol: graphql for a supergraph, and http for a composition,
	// whose steps decode the bodies they send themselves, a redirect Route
	// and one an ai.mcp Policy answers. The handler dispatches on it, on
	// the request and on Decoder, Transcoder, Upgrade and Calls
	// (docs/architecture/07-multi-protocol.md "One listener, dispatch after
	// the match"); a protocol the release does not serve never reaches a
	// snapshot, as the serve check refuses it with RZ-CFG-040.
	Protocol v1alpha1.UpstreamProtocol
	// Decoder reads the requests Forward serves before their onRequestBody
	// Policies run; nil on a Route whose protocol decodes none.
	Decoder Decoder
	// Transcoder makes the calls that Forward sends out of the requests of a
	// Route with HTTP criteria to grpc Upstreams; nil on every other Route.
	Transcoder Transcoder
	// Upgrade serves the WebSocket upgrades of the Route; nil on a Route
	// that serves no session, whose upgrades get 400 RZ-RT-023.
	Upgrade Server
	// Calls serves every request but an upgrade in its protocol's framing,
	// the gRPC, gRPC-Web and Connect calls of a match.grpc Route; nil on a
	// Route whose requests are HTTP exchanges.
	Calls Server
	// Timeout is the effective Route timeout: spec.timeout, else the
	// default of its protocol (docs/architecture/09-traffic-management-and-resilience.md
	// "Deadlines").
	Timeout time.Duration
	// StreamTimeout is the timeout of a request that turns out to be a
	// long-lived operation, a streamed gRPC call or a GraphQL
	// subscription: spec.timeout, else the default of such operations. It
	// equals Timeout where every request of the Route is one.
	StreamTimeout time.Duration
	// StateStoreMax is the largest stateStoreTimeout of its State Store
	// Policies (statestore.RouteMax); 0 when none.
	StateStoreMax time.Duration
	// Captures returns the captures of the Route's path template in a normalized
	// path, and false for a path that the template does not match: the Params of a
	// MatchResult, for a request that comes to its Route without a match, as one
	// that the Response Cache saved. It is nil on a Route without a template.
	Captures func(path string) ([]expr.Param, bool)
	// Chain holds the compiled Policies.
	Chain Chain
	// Forward runs plain upstreams, a composition or a supergraph's plans;
	// nil on a redirect Route, on one an ai.mcp Policy answers and on one
	// whose every request Upgrade or Calls serves.
	Forward Forwarder
	// Mutates says that Forward runs a GraphQL mutation of the Bundle for every
	// request, so that a GET changes something as a POST does
	// (docs/architecture/07-multi-protocol.md "Fixed operations"). The Response Cache
	// answers none of them, and the Node repeats none by itself.
	Mutates bool
	// Redirect answers a redirect Route's requests after onRequestHeaders
	// (docs/architecture/09-traffic-management-and-resilience.md
	// "Redirects"); nil on a Route that forwards.
	Redirect Redirector
	// Mirrors are the mirrors of a Route with upstreams, by Upstream name;
	// nil without (docs/architecture/09-traffic-management-and-resilience.md
	// "Mirroring").
	Mirrors []*Mirror
	// Internal describes the internal requests the Filters of the Route make,
	// the tool calls of an ai.mcp Policy; nil on a Route that makes none.
	Internal *Internal
	// Body says which bodies are gated or teed.
	Body    BodyNeeds
	Metrics *emit.RouteMetrics
}

// Internal describes the internal requests of a Route's Filters
// (docs/architecture/03-data-plane.md "Internal requests").
type Internal struct {
	// Targets holds the header fields that authenticate the client to each
	// Route such a request may be for, by the Route's name: Authorization and
	// the config.header of its auth.api-key Policies, in canonical form. An
	// internal request copies no other field of the client's request.
	Targets map[string][]string
	// Keep lists every field of Targets once. The handler keeps their values
	// as the client sent them, since an auth Policy of the calling Route takes
	// the credential it reads out of the request.
	Keep []string
}

// Redirector answers the requests of a redirect Route; internal/gateway/redirect
// implements it.
type Redirector interface {
	// Status returns the redirect status: 301, 302, 307 or 308.
	Status() int
	// Location returns the Location for r; an error only for a Location
	// the Route's locationExpression could not build.
	Location(r *RedirectRequest) (string, error)
}

// RedirectRequest is what a redirect reads of its request.
type RedirectRequest struct {
	// Scheme is the request's scheme, http or https.
	Scheme string
	// Host is the request's host and port as the client sent them (HTTP/1.1
	// Host, HTTP/2 :authority); "" when it named none.
	Host string
	// Path is the normalized request path (routematch.NormalizePath).
	Path string
	// RawQuery is the request's raw query, without the "?".
	RawQuery string
	// Vars is the activation after onRequestHeaders, which a
	// locationExpression evaluates over.
	Vars *expr.Vars
}

// Mirror is one compiled mirror of a Route
// (docs/architecture/09-traffic-management-and-resilience.md "Mirroring").
type Mirror struct {
	// Upstream is the name of the Upstream the copies go to.
	Upstream string
	// Percent is the share of requests copied, from 0 to 100.
	Percent uint32
	// MaxInFlight bounds InFlight on the Node.
	MaxInFlight int64
	// InFlight counts the Node's copies in flight to Upstream for this
	// Route; the snapshot compiler carries it over from the previous
	// snapshot's mirror of the same Route and Upstream, so the bound holds
	// across Hot Reloads.
	InFlight *atomic.Int64
	// Metrics are the mirror's ruralz_upstream_mirrors_total handles.
	Metrics *emit.MirrorMetrics
}

// MirrorSink receives what the first attempt of a plain upstreams leg sends
// on a Route with mirrors: the handler implements it per request, one that an
// operation of a session makes included, and the Upstream layer calls
// MirrorAttempt once per request, on the request's goroutine, after the
// attempt's onUpstreamRequest Policies and before the attempt is sent.
// MirrorAttempt may replace r.Body with a reader that copies what the attempt
// sends; it never blocks on a mirror.
type MirrorSink interface {
	MirrorAttempt(r *http.Request)
}

// MirrorKey is the ring-hash key of a mirror leg, evaluated while the
// request's variables are live (MirrorLegs.MirrorKey).
type MirrorKey struct {
	// Key is the hashed key; Random picks a weighted random Endpoint
	// instead, after a hashKey runtime error.
	Key    uint64
	Random bool
}

// MirrorCopy is one mirror leg's copy of what the first attempt sent.
type MirrorCopy struct {
	// Request holds the attempt's method, path, query, header fields, body
	// and trailer section, the leg's own; the Upstream layer sets its URL
	// host and Host to the Endpoint it picks.
	Request *http.Request
	// Key is the leg's ring-hash key.
	Key MirrorKey
	// Deadline is the request's Route deadline, which bounds the leg as it
	// bounds the request's own legs.
	Deadline time.Time
	// Stripe is the request's metric stripe.
	Stripe emit.Stripe
}

// MirrorLegs sends the mirror legs of a snapshot's Routes; the Upstream
// layer implements it per snapshot.
type MirrorLegs interface {
	// MirrorKey evaluates the ring-hash key of a mirror leg to upstream over
	// vars, the request's Base variables; the zero key for an Upstream that
	// balances otherwise.
	MirrorKey(upstream string, vars *expr.Vars, stripe emit.Stripe) MirrorKey
	// Mirror sends c to the named Upstream as one attempt, with no Policy
	// and no retry, and discards the response. It returns nil when a
	// response arrived, else why none did.
	Mirror(ctx context.Context, upstream string, c *MirrorCopy) error
}

// BodyNeeds are the compile-time body decisions of a Route.
type BodyNeeds struct {
	// RequestGate buffers the request body before onRequestBody.
	RequestGate bool
	// ResponseGate buffers the client response before onResponse.
	ResponseGate bool
	// DocumentGate buffers a client response that is no stream of messages
	// before onResponse, for a Policy that reads those of one in onChunk and
	// any other response whole, as ai.guardrail does.
	DocumentGate bool
	// ResponseTee copies the response for the store of the Response Cache, or for
	// that of the Semantic Cache where the Policies of the Route rewrite responses.
	ResponseTee bool
	// Chunks is set when a Policy of the Route or of an Upstream it forwards
	// to subscribes to onChunk: it reads the events of an event stream.
	Chunks bool
	// Readable is set when a Policy of the Route or of an Upstream it forwards
	// to reads what an Upstream answers, a body whole or the events of a
	// stream (Chunks), so that the legs ask for a response the Node can read
	// (Outbound.Readable).
	Readable bool
	// StrictJSON is set when a CEL field of the Route, one of messaging of its
	// broker Upstream, or a Policy on its client leg or on an Upstream leg reads
	// the JSON of the request body: a body that claims to be JSON and is not strict
	// JSON is refused before a Policy reads it, 400 RZ-RT-028
	// (docs/architecture/03-data-plane.md "Transform Policies").
	StrictJSON bool
	// DecodedJSON takes the place of StrictJSON on a Route whose Decoder refuses
	// such a body itself, in the words of its protocol.
	DecodedJSON bool
	// ResponseJSON is set when a CEL field of a Policy on the client leg or on an
	// Upstream leg reads response.body. Where none does, a response that is whole for
	// another reason is not decoded for CEL.
	ResponseJSON bool
}

// RequestJSON reports whether a CEL field of the Route or of its broker Upstream, or a
// Policy, reads the JSON of the request body. Where nothing does, a body that is whole
// for another reason is not decoded for CEL.
func (n BodyNeeds) RequestJSON() bool { return n.StrictJSON || n.DecodedJSON }

// Chain is a Route's compiled Filter Chain, built from hub.Chain.
type Chain struct {
	// Client holds client-leg Phases in execution order.
	Client [phase.Count][]*Policy
	// Legs holds upstream-leg chains by Upstream name.
	Legs map[string]*LegChain
	// Policies lists every Policy once, in request order; Policy.Index
	// points here (per-request skip bitsets, onLog order). A Route
	// without a cache Policy that may share a URI with a cache Route ends
	// the list with that Route's cache Policy as its invalidation entry
	// (docs/architecture/09-traffic-management-and-resilience.md
	// "Response caching", Invalidating Routes): a Phase-less copy, empty
	// Phases and no When, whose Filter the executor only calls Invalidate
	// on.
	Policies []*Policy
	// AuthPolicies counts the client authentication Policies
	// (Policy.Authenticates), Security rule 1's.
	AuthPolicies int
}

// LegChain is one Upstream's upstream-leg chain.
type LegChain struct {
	Upstream string
	Phases   [phase.Count][]*Policy
}

// Policy is one compiled Policy attachment.
type Policy struct {
	// Index is the position in Chain.Policies.
	Index       int
	Name        string
	Type        v1alpha1.PolicyType
	Class       phase.Class
	Scope       phase.Scope
	Position    int
	FailureMode v1alpha1.FailureMode
	// When is the compiled spec.when; nil when absent.
	When       expr.Program
	FirstPhase phase.Phase
	Phases     phase.Set
	// StateStoreTimeout is the effective timeout for State Store Policies.
	StateStoreTimeout time.Duration
	Filter            filter.Filter
	// Consumptive is Filter as filter.Consumptive, or nil.
	Consumptive filter.Consumptive
	// ReadsResponse is set for a Policy that reads a response body whole
	// (BodyNeeds.ResponseGate, BodyNeeds.DocumentGate). It has no part in a
	// response that is no one body (UpstreamResponse.Live): on a session it runs
	// for each operation (SessionOperation.Result), and a subscription it cannot
	// decide on (LegHooks.BeginSubscription, LegRun.Bodiless).
	ReadsResponse bool
	// SpanName is "ruralz.filter.<name>".
	SpanName string
	Metrics  *emit.PolicyMetrics
}

// Authenticates reports whether p authenticates the client, the Policies
// Security rule 1 counts (docs/architecture/08-security-and-identity.md
// "Authentication"): an auth-class Policy that runs in a client request
// Phase, onRequestHeaders, onRequestBody or onRoute. An auth-class Policy
// of response Phases only, auth.jwt-sign, authenticates nobody.
func (p *Policy) Authenticates() bool {
	if p == nil || p.Class != phase.ClassAuth {
		return false
	}
	for _, ph := range p.Phases.Phases() {
		if ph.ClientLeg() && ph.CanShortCircuit() {
			return true
		}
	}
	return false
}

// Forwarder sends a request to its Upstream legs: the Upstream layer
// (plain upstreams), the composition engine or the protocol of the Route.
// Exactly one of the results is non-nil; a failure error carries its RZ code
// (errcode.CodeOf), and a response the Forwarder makes in place of a leg goes
// back as UpstreamResponse.Generated. The request is still in its last request
// Phase, so a Forwarder that has to send another body or query string than the
// Policies left sets it on o.X.Message before its first leg.
type Forwarder interface {
	Forward(ctx context.Context, o *Outbound) (*UpstreamResponse, error)
}

// Composer is a Forwarder that may answer with what the Node itself has made of
// the responses of its legs: a composition, and a supergraph
// (docs/architecture/07-multi-protocol.md "Results").
type Composer interface {
	Forwarder
	// Composes reports that it does. No leg of the request then relays a 103 to
	// the client or asks for the room of an event stream, since its response is
	// not the one that the client gets, and the Node repeats the whole request to
	// refresh a stored response.
	Composes() bool
}

// Composes reports whether f is a Composer that says so.
func Composes(f Forwarder) bool {
	c, ok := f.(Composer)
	return ok && c.Composes()
}

// LegRunner runs one leg to a named Upstream of the snapshot, outside any
// Route's forwarding plan; the Upstream layer implements it per snapshot.
type LegRunner interface {
	RunLeg(ctx context.Context, upstream string, o *Outbound) (*UpstreamResponse, error)
}

// Outbound is what a Forwarder needs from the request besides the context.
// The handler fills it after the request Phases; it is read-only for the
// Forwarder and its legs.
type Outbound struct {
	// X is the client exchange: method, normalized path, query, headers
	// after the request Phases, Source for forwarding headers, Vars (the
	// Base variables hashKey and step expressions read).
	X filter.Exchange
	// Body is the client request body.
	Body RequestBody
	// Own says that Body is none of the client's: a Forwarder has worded the
	// request that its legs send, as a fixed GraphQL operation
	// (docs/architecture/07-multi-protocol.md "Fixed operations"). Its bytes are
	// all in memory, and the Policies of an Upstream read them in the place of the
	// client's (filter.Leg.Body).
	Own bool
	// Idempotency says whether the request may be hedged, and repeated by default. A
	// Forwarder of GraphQL sets it by the type of the operation, which the method does
	// not tell. What a transcoded request was made into has its own (Sent.Idempotency).
	Idempotency Idempotency
	// Written has the parameters of the request's query string that Policies
	// wrote (filter.Message.EditQuery), whatever the client sent, for a
	// Forwarder that leaves the client's own ones behind
	// (docs/architecture/07-multi-protocol.md "Reading a document"); nil for a
	// request that no Policy of a Route has seen.
	Written *httpfield.Query
	// Trace is the request's sampling decision; every leg injects it
	// (emit.Tracer.Inject).
	Trace *emit.Decision
	// Operation has the span of every attempt say which operation of a GraphQL
	// session its leg is for, since the server span of a session, which has many,
	// names none (docs/architecture/10-observability.md "Span model"); nil for any
	// other request.
	Operation Described
	// Stripe is the request's metric stripe.
	Stripe emit.Stripe
	// Deadline is the Route deadline (request start plus Route timeout).
	Deadline time.Time
	// Hooks runs the upstream-leg Phases of every leg.
	Hooks LegHooks
	// Excluder marks Upstream I/O out of gateway-added time: the Upstream
	// layer enters it around each attempt's round trip (pooled-connection
	// wait, dial, TLS, request write, awaiting headers) and each read of a
	// leg's response body; nil marks nothing.
	Excluder emit.Excluder
	// Via is the entry every leg request gains after the Via entries the
	// client sent (docs/architecture/07-multi-protocol.md "HTTP
	// intermediary behavior"): the client hop's protocol version and the
	// pseudonym ruralz: "1.1 ruralz", "2 ruralz" or "3 ruralz"; "" adds none,
	// as for a Response Cache replay, which has no client hop, and for a
	// message, which came over none of HTTP.
	Via string
	// Unforwarded says that the request came from no client, as the message of an
	// event source: every leg removes the forwarding fields that a Policy of the
	// Route wrote and adds none
	// (docs/architecture/08-security-and-identity.md "IP filtering and GeoIP").
	Unforwarded bool
	// Trailer is the client request's trailer section
	// (http.Request.Trailer): the field names the client declared, whose
	// values net/http fills once the body was read to its end. A leg that
	// sends the client body declares the names it forwards, every one but
	// the hop-by-hop and framing fields, and sends their values after the
	// body; nil forwards none.
	Trailer http.Header
	// Replay marks a Response Cache revalidation (internal/gateway/replay):
	// every leg removes the forwarding fields and adds none, and has no hedge.
	Replay bool
	// Readable has every leg ask for a response whose body the Node can read,
	// since a Policy, the composition engine or a Filter's internal request
	// does (BodyNeeds.Readable). The Node decodes no content coding, reads
	// text as UTF-8 and rewrites no part of a body, and a client that chose
	// one of these would take the body past its reader: a leg sends
	// Accept-Encoding: identity in place of the client's, and none of its
	// Accept-Charset, Range, If-Range and A-IM, which asks for a delta (RFC
	// 3229) (docs/architecture/02-configuration-model.md "Body buffering and
	// limits").
	Readable bool
	// Unconditional has every leg leave out the client's preconditions and its
	// Range: If-Match, If-None-Match, If-Modified-Since, If-Unmodified-Since,
	// If-Range and Range. The composition engine sets it for each step that they
	// do not speak of (docs/architecture/03-data-plane.md "Composition engine").
	// A leg leaves them out before a Policy of its Upstream runs, so one that this
	// Policy writes goes out.
	Unconditional bool
	// Validating says that the preconditions of the request are the validators of a
	// stored response, which the Response Cache has put in the place of the client's.
	// StoredUpstream names the Upstream that gave that response on a Route with
	// upstreams, and StoredStep the composition step on one that composes its answer;
	// both are "" for a response that is nobody's own. Every other leg leaves them out
	// as an Unconditional one does, since its 304 would speak of another response
	// (docs/architecture/09-traffic-management-and-resilience.md "Response
	// caching").
	Validating     bool
	StoredUpstream string
	StoredStep     string
	// Withheld holds, by the name of a header field in canonical form, how
	// many of its values, counted from the first, no Upstream may get: the
	// credentials an internal request carries for the Policies of its Route
	// alone (docs/architecture/06-ai-llm-gateway.md "MCP Server"). Every leg
	// leaves them out of its outgoing request, before a Policy of its Upstream
	// runs; a value after them is one a Policy of the Route added. nil
	// withholds nothing.
	Withheld map[string]int
	// Hints relays the 103 Early Hints responses of a plain upstreams leg
	// to the client before the final response; nil relays none, and a
	// composition step never relays.
	Hints EarlyHints
	// Mirror receives the first attempt of a plain upstreams leg on a Route
	// with mirrors; nil mirrors nothing, as for a stream, a subscription and a
	// session, and a composition step never mirrors.
	Mirror MirrorSink
	// Admit is asked about the final response of a plain upstreams leg, by
	// its status and header section, before an onUpstreamResponseBody Policy
	// reads its body: an event stream needs room among the Node's long-lived
	// operations. When it reports false none of them runs, and the response
	// goes back as it arrived for the caller to answer in its place. nil
	// admits every response, and a composition step never asks.
	Admit func(status int, h http.Header) bool
	// Gates is told of the stream that a Forwarder reads whole itself where the
	// Route gates its streams (BodyNeeds.ResponseGate), before it reads on; nil is
	// told nothing, and a composition step tells nobody.
	Gates StreamGates
	// Messages is what a leg to a grpc Upstream must know of the call.
	Messages Messages
	// Transcoded has every leg send what it makes of the request, and makes the
	// response of what a leg returned: on a Route with a Transcoder, which sets
	// it, and for a call whose message came with it (Message.Transcoded). The
	// response is read whole, so a leg asks for one that the Node can read
	// (Readable). nil sends the request itself.
	Transcoded Transcoding
	// Reached, when set, records that an attempt of the request reached an
	// Upstream: the transport gave it a connection, connected and past
	// TLS, so the Upstream may have served it, or a message broker got the
	// message or may have. Composition steps share the
	// pointer, so it holds for the whole request
	// (filter.Final.UpstreamReached).
	Reached *atomic.Bool
	// Taken, when set, records that an Upstream may have taken the request: as
	// Reached does, but not for a message that a broker refused and keeps nothing of
	// (messaging.Taken). Whoever sends a request again without an end goes by it
	// (docs/architecture/07-multi-protocol.md "How a message ends").
	Taken *atomic.Bool
	// Shares has the connections that a leg to an Upstream takes its place on
	// whose sessions share them (websocket.mode multiplex). The Server of a
	// Route with such an Upstream sets it; every other leg leaves it alone.
	Shares Sharer
	// Gone reports that the client went away, so that nobody waits for an
	// answer any more, and false for a request that the Node itself ends. nil
	// says that nobody knows. It may be called until onLog.
	Gone func() bool
}

// Reach records that an attempt of the request reached an Upstream that may serve it.
func (o *Outbound) Reach() {
	if o.Reached != nil {
		o.Reached.Store(true)
	}
	if o.Taken != nil {
		o.Taken.Store(true)
	}
}

// Messages is what a leg to a grpc Upstream must know of the call besides its
// request (docs/architecture/07-multi-protocol.md "The leg to a grpc Upstream").
type Messages struct {
	// MaxBytes is the most bytes a message of the Upstream may have:
	// limits.maxResponseBodyBytes for the reply of a unary call,
	// limits.maxChunkBytes for a message of a stream.
	MaxBytes int64
	// Upload tells that the Upstream answers only once it has every message of
	// the client: the method takes a stream and gives one reply.
	Upload bool
	// Memory takes the room for the messages of a stream that are larger than what the
	// Upstream may send unasked, before it sends them. nil has a stream take it from
	// nowhere. For the reply of a unary call the Upstream layer takes it from the
	// Node's buffer budget.
	Memory MessageMemory
}

// MessageMemory is what the transport of a call has reserved for the messages of an
// Upstream before they come. One goroutine at a time uses it: the one that reads the
// messages or, while that waits for one, another.
type MessageMemory interface {
	// Reserve takes n bytes for a message of size bytes that is about to come, or fails
	// at once.
	Reserve(size, n int64) error
	// Await is Reserve for a message that waits for its memory, until ctx ends.
	Await(ctx context.Context, size, n int64) error
	// Release gives back n of the bytes, as the message is read.
	Release(n int64)
}

// Idempotency says whether an Upstream may get a request twice. Hedging and the
// default retryOn ask that of every request
// (docs/architecture/09-traffic-management-and-resilience.md "Retries" and "Hedging").
type Idempotency uint8

const (
	// IdempotentByMethod leaves it to the method that the leg sends: GET, HEAD,
	// OPTIONS, PUT and DELETE may come twice, and at a grpc Upstream the call of a
	// unary method whose descriptor declares an idempotency level.
	IdempotentByMethod Idempotency = iota
	// Idempotent is a request that may come twice whatever its method: a GraphQL
	// query, or what such a call became at an http Upstream.
	Idempotent
	// NotIdempotent is one that may not, whatever its method: a GraphQL mutation or
	// subscription, or what any other call became.
	NotIdempotent
)

// IdempotentIf returns Idempotent when ok is true, and NotIdempotent otherwise.
func IdempotentIf(ok bool) Idempotency {
	if ok {
		return Idempotent
	}
	return NotIdempotent
}

// EarlyHints relays an Upstream's 103 Early Hints responses to the client
// of a plain upstreams leg before its final response
// (docs/architecture/03-data-plane.md "Upstream layer"); the request
// handler implements it. The Upstream layer takes a token as an attempt
// starts and passes it with each 103 the attempt receives. RelayHints may
// run on a transport goroutine, even after the attempt ended, so it writes
// nothing once the token is stale or the final response is committed, and
// it never keeps h, which the transport owns.
type EarlyHints interface {
	// HintsToken returns the token of the attempt that starts now.
	HintsToken() uint64
	// RelayHints writes the fields of h as a 103 response to the client
	// while token is current and nothing final was written.
	RelayHints(token uint64, h http.Header)
}

// StreamGates counts the requests whose stream of messages is read whole before
// the client gets any of it (ruralz_sse_buffered_total). The exchange of the
// request implements it.
type StreamGates interface {
	// GatesStream reports whether a response with the header h is a stream of
	// messages, and counts the request with its first one. Whoever is about to read
	// the body whole calls it, on the goroutine of the request.
	GatesStream(h http.Header) bool
}

// ErrNotReplayable is returned by RequestBody.Open when the body cannot be
// sent again.
var ErrNotReplayable = errors.New("snapshot: request body is not replayable")

// RequestBody is the client request body as the Upstream layer sees it;
// internal/gateway/body implements it over the body gate or the client
// stream. Opens happen on one goroutine at a time except for a gated body,
// whose readers are independent.
type RequestBody interface {
	// ContentLength is the length when known (declared or gated), -1 when
	// unknown, 0 for no body.
	ContentLength() int64
	// Replayable reports whether another Open can succeed: the body is
	// empty, gated (buffered within maxRequestBodyBytes), or streamed with
	// no byte read yet.
	Replayable() bool
	// Open returns a reader from the first byte for one attempt or step;
	// ErrNotReplayable once a streamed body was read. Closing the reader
	// never closes the client stream.
	Open() (io.ReadCloser, error)
	// Buffered returns the gated bytes, or nil for a streamed body; the
	// Upstream layer sets http.Request.GetBody only when it is non-nil.
	Buffered() []byte
}

// BodyHolder is a body in memory that may be read for longer than its request lasts, as
// the client of a message broker does that still has the value of a message to send when
// nobody waits for its confirmation any more
// (docs/architecture/07-multi-protocol.md "Connections to brokers"). A gated RequestBody
// is one. Where the Body of an outgoing request is one, what a Policy of the Upstream
// puts in its place (filter.Message.SetBody) is one too.
type BodyHolder interface {
	// Hold returns the whole body without a copy, nil for one of no bytes. The bytes
	// stay as they are, and keep their place in limits.maxBufferedBytes, until release is
	// called, once, from any goroutine and after the request as well. For the Body of
	// an outgoing request it is called at most once, while its leg goes on. The error
	// is filter.ErrBudget when limits.maxBufferedBytes has no room for it.
	Hold() (b []byte, release func(), err error)
}

// LegHooks run upstream-leg Phases; the executor implements them over the
// request's RequestState.
type LegHooks interface {
	// BeginLeg starts one leg: an Upstream leg of plain upstreams or one
	// composition step. Legs of an aggregate composition run concurrently,
	// each with its own LegRun.
	BeginLeg(ctx context.Context, upstream, step string) LegRun
	// Whole readies u, what a leg returned, for a caller that reads its Body
	// to the end instead of handing it to the client: a composition step's
	// gate, or a Response Cache revalidation. When u is a stream of messages
	// (Source, or an event stream whose leg goes on for its onChunk
	// Policies), Body then reads them as those Policies leave them, and fails
	// with the error of a stream one of them ended (stream.NewReader). A
	// stream that cannot be opened is refused before it is read: Body is
	// closed and nil, and Generated the response in its place. It leaves any
	// other response as it is. The legs of a request may call it at once,
	// each with its own u.
	Whole(ctx context.Context, u *UpstreamResponse)
	// Events opens the stream on which the messages of leg pass its onChunk
	// Policies and nobody else's, for a Forwarder that makes of each message what
	// the client gets, as of the events of a GraphQL subscription: the client
	// chain's Policies then see that. codec is what the messages mean to them. It
	// is nil for a leg that no Policy waits for. The caller closes the stream before
	// it ends leg. The error of one that finds no room in the buffer budget has
	// RZ-RT-004.
	Events(leg *LegStream, codec stream.Codec) (*stream.Stream, error)
	// BeginSubscription settles the onResponse Policies that read a response body
	// whole for a request that opens a GraphQL subscription, whose events are no body
	// (docs/architecture/07-multi-protocol.md "Subscriptions"): each that would run
	// cannot decide. It returns the response of a closed one, which refuses the
	// request, and nil to go on without that Phase of theirs. A Forwarder calls it
	// once, before the first leg of the request.
	BeginSubscription(ctx context.Context) *filter.Response
}

// LegRun is one leg's hooks; its methods are called from one goroutine at a
// time: the leg's or, while a hedge of its first attempt runs, that of the hedge.
// The Phases of the two attempts then follow each other in any order, each with the
// filter.Leg of its own attempt. End must be called exactly once, after the leg's
// last attempt or, when Keep says so, after its response's stream; it runs Finish
// for the leg's Filters and releases the leg view.
type LegRun interface {
	// Bodiless is LegHooks.BeginSubscription for the onUpstreamResponseBody Policies of
	// a leg that opens a subscription: the Upstream layer calls it once, before the
	// first attempt, which leg is. A non-nil response ends the leg, of which nothing was
	// sent. That Phase does not run on such a leg, and the others do.
	Bodiless(ctx context.Context, leg *filter.Leg) *filter.Response
	// OnUpstreamRequest runs per attempt; a non-nil response ends the leg
	// without retry.
	OnUpstreamRequest(ctx context.Context, leg *filter.Leg) *filter.Response
	// Sign is the transport-time signing hook of an attempt (foundation
	// pack section 8.12 rule 6): the Upstream layer calls it after
	// OnUpstreamRequest, as the last step before leg.Request is sent, and
	// every request-signing Policy of the leg (filter.Signer) signs
	// leg.Request in place. A non-nil response, a signing Policy's closed
	// failure (401 RZ-AUTH-020 for upstream-auth), ends the leg without
	// retry.
	Sign(ctx context.Context, leg *filter.Leg) *filter.Response
	// Drop says that nobody gets the response that OnUpstreamRequest or Sign just
	// returned: it was made for a hedge, and the first attempt goes on. The Policy
	// that made it then neither short-circuited nor rejected the request.
	Drop()
	// OnUpstreamResponseHeaders runs in reverse order once per attempt that
	// was sent: with the response headers, or, for an attempt that got none,
	// with leg.Response nil and leg.ErrorKind set (an attempt the caller
	// canceled runs it not). retry is true when a Filter returned
	// filter.Retry; replace is a leg response set by a Filter's Respond or a
	// failure (502 RZ-RT-012), which ends the leg.
	OnUpstreamResponseHeaders(ctx context.Context, leg *filter.Leg) (retry bool, replace *filter.Response)
	// OnUpstreamResponseBody runs once per leg when subscribed; a non-nil
	// response takes the place of the leg's.
	OnUpstreamResponseBody(ctx context.Context, leg *filter.Leg) *filter.Response
	// Keep reports whether a Policy of the leg subscribes to onChunk, the
	// last Phase of a leg. The leg then outlives the call that ran it: it
	// goes back in UpstreamResponse.Leg, and ends with the stream. leg is
	// its final attempt, which Keep copies, and attempt the attempt's span,
	// under which the onChunk spans start until End.
	Keep(leg *filter.Leg, attempt emit.Span) bool
	// Join has the messages of a stream that was opened before the leg
	// (StreamConfig.Early) pass the leg's onChunk Policies as well, from now
	// on: the attempt leg, whose span is attempt, is about to send them. It
	// takes the place of the attempt that joined before. The Upstream layer
	// calls it as the last step before the attempt of a call whose request is a
	// stream goes out.
	Join(leg *filter.Leg, attempt emit.Span)
	// End finishes the leg.
	End(ctx context.Context)
}

// LegStream is an upstream leg whose response went back to the request while
// its onChunk Policies (LegRun.Keep) wait for the messages of the response's
// stream. Whoever reads the response runs them (Call.Stream, and the request
// handler for an event stream) and ends the leg after the last message, so
// that its records reach the access record; closing the response's body ends
// a leg nobody else did.
type LegStream struct {
	run   LegRun
	first func()
	then  func()
	ended atomic.Bool
}

// NewLegStream returns the LegStream of run, which Keep keeps open, or of a leg
// without hooks, whose end somebody waits for all the same, when run is nil.
// then, when not nil, runs once the leg ended.
func NewLegStream(run LegRun, then func()) *LegStream { return &LegStream{run: run, then: then} }

// Before has first run once the leg is to end, before its hooks do: whoever
// made the calls of the leg writes down how the last one ended, for the onLog
// Policies to read. The one who returns the leg sets it, before anybody else has
// the leg.
func (l *LegStream) Before(first func()) { l.first = first }

// Run returns the leg's hooks, for the executor that began the leg.
func (l *LegStream) Run() LegRun { return l.run }

// Ended reports whether End was called; a nil LegStream never ends.
func (l *LegStream) Ended() bool { return l != nil && l.ended.Load() }

// End finishes the leg, once, however often it is called and by whom; a nil
// LegStream has nothing to end. A panic in one of its steps skips none of the
// others.
func (l *LegStream) End(ctx context.Context) {
	if l == nil || !l.ended.CompareAndSwap(false, true) {
		return
	}
	if l.then != nil {
		defer l.then()
	}
	if l.run != nil {
		defer l.run.End(ctx)
	}
	if l.first != nil {
		l.first()
	}
}

// RequestState is the per-request state the executor drives, implemented
// by internal/gateway/exchange over pooled memory. A RequestState belongs
// to one goroutine at a time: the request goroutine for the client state,
// the leg's goroutine for a leg state.
type RequestState interface {
	// Exchange returns the Filter view; its Message, Leg, Vars,
	// PolicyState and Annotate follow the last Enter and SetLeg.
	Exchange() filter.Exchange
	// Enter selects the Policy and Phase of the next Filter call and the
	// span Annotate writes to (nil when the request is not sampled).
	Enter(p *Policy, ph phase.Phase, span emit.Span)
	// SetLeg sets the attempt of a leg state (Leg and Message follow it), which
	// its number tells from the one before. nil ends an attempt: the next one
	// starts from the client's input again even with the same number, as one
	// does that follows a request nobody sent.
	SetLeg(l *filter.Leg)
	// SetChunk sets the chunk of the onChunk call that follows, nil after it
	// (Chunk follows it).
	SetChunk(c filter.Chunk)
	// When returns p's recorded spec.when decision: decided is false until
	// SetWhen, skip is true when the Policy is skipped. A client state
	// records one decision per request, a leg state one per leg.
	When(p *Policy) (decided, skip bool)
	// SetWhen records p's decision; a Policy without when is recorded
	// with skip false before its first Phase, so decided and !skip means
	// the Policy ran.
	SetWhen(p *Policy, skip bool)
	// RecordShortCircuit and RecordFailure feed the access record, the
	// Filter metrics labels and /tap.
	RecordShortCircuit(p *Policy, ph phase.Phase, status int)
	RecordFailure(p *Policy, ph phase.Phase, mode v1alpha1.FailureMode)
	// DropShortCircuit takes back what RecordShortCircuit, or the closed failure of
	// RecordFailure, made of a leg state, whose response nobody gets (LegRun.Drop):
	// no Policy then short-circuited or rejected the request there. That a Policy
	// could not decide stays recorded. A no-op on the client state, whose
	// short-circuit always answers.
	DropShortCircuit()
	// OpenStream opens a stream over chain on the Node's buffer budget, with
	// chunks up to limits.maxChunkBytes (stream.Open), which the caller
	// closes.
	OpenStream(chain stream.Chain, codec stream.Codec) (*stream.Stream, error)
	// Budget is the per-request State Store deadline and stripe.
	Budget() *statestore.RequestBudget
	// Unread returns the code of the failure that kept a leg's Policies from
	// reading the response body of the current attempt to its end, "" while
	// none did. Part of the body is gone then, so the leg has no response any
	// more, whoever read it and whatever that made of the failure. It is ""
	// too where the request ended meanwhile, whose client gets no Upstream
	// response in any case, and on the client state, since the handler gates
	// the client's response before the Phases that act on it.
	Unread() string
	// Leg returns a leg state: the client request read-only, and its own
	// Leg, Message, Vars copy (upstream fields replaced), PolicyState slots
	// and when decisions for leg Policies.
	Leg(upstream, step string) RequestState
	// Release ends a leg state and returns its memory to its pool; only the
	// first release acts, and a released leg state and its Filter view do
	// nothing afterwards. A no-op on the client state,
	// which the handler releases.
	Release()
}

// UpstreamResponse is what the handler commits.
type UpstreamResponse struct {
	Status  int
	Header  http.Header
	Trailer http.Header
	// Body streams the response; Close releases the bulkhead slot. One that
	// implements stream.Interrupter can be ended while another goroutine
	// reads it, as an event stream is that has to go away: with any other,
	// that waits for the Upstream's next bytes. A Read that ends in
	// stream.ErrEnd ends a stream that a Filter ended on purpose: what came is
	// all the client gets, and nothing stores it as a whole response. That of
	// a 101 is a Switched.
	Body io.ReadCloser
	// Source reads Body as the messages of a protocol of its own, whose
	// events it writes for the client: a model provider's stream, or a
	// GraphQL subscription. nil leaves a text/event-stream Body to the
	// request handler, which passes its events through.
	Source stream.Source
	// Held says that Body has the whole stream already, on a Route that gates
	// its streams (BodyNeeds.ResponseGate), and that the Decoder of the Route
	// finds its messages again (Replayer): the onChunk Policies of the client
	// chain then see them behind onResponse, as it left them.
	Held bool
	// Sent takes what the client has got of the response, as the Filters have left
	// it: piece by piece as it was written, whole messages of a stream that a Source
	// reads, and last once the client has all of it, which may come without a byte.
	// b is valid during the call alone. A response that a Filter or the Response
	// Cache puts in the place of this one goes by without it, as does one whose
	// client gets no body. nil is for nobody who asks.
	Sent func(b []byte, last bool)
	// Leg is the leg the response came from while a Policy of it still waits
	// for the messages of Body, or something else for the end of the response
	// (LegStream.Before); nil when the leg ended.
	Leg *LegStream
	// Generated is set when a leg Filter responded.
	Generated *filter.Response
	// Partial sets ruralz-partial: true (optional steps failed).
	Partial bool
	// Upstream, Endpoint and Attempts describe the last leg for logs.
	Upstream  string
	Endpoint  string
	Attempts  int
	ErrorKind string
	// Composed is set by a Composer for whatever it answers with, the response of the
	// last step of a composition too: what the Response Cache keeps of it comes from a
	// run of the whole and from none of its Upstreams alone.
	Composed bool
	// Step names the composition step whose own response this is; "" for one that the
	// Node has merged, and on a Route without steps.
	Step string
	// Live says that the header section is all there is of the response as a
	// response, and that it is the Node's own: what follows it are the events of a
	// GraphQL subscription, or the messages of a session whose handshake the Node
	// answers itself. The Response Cache and the Policies that read a response body
	// whole have no part in it (docs/architecture/07-multi-protocol.md
	// "Subscriptions").
	Live bool
}

// Switched is the Body of the 101 of a leg to a websocket Upstream, the one
// protocol a leg switches to: the connection behind a handshake the Upstream
// layer checked, whose frames its owner reads and writes
// (docs/architecture/07-multi-protocol.md "WebSocket"). One goroutine at a
// time reads and one writes, with no deadline and none of the leg's context,
// and neither is excluded from any measured time. The attempt lasts until
// Close, which any goroutine may call and which leaves UpstreamResponse.Leg
// to its owner, since a Policy of it may be at a message then.
type Switched interface {
	io.ReadWriteCloser
	// Interrupter cuts the connection, without a TLS goodbye: what is being
	// read or written fails now, and everything after it.
	stream.Interrupter
	// Window returns the bits of the LZ77 window, 8 to 15, in which a message
	// to the Upstream may be compressed once the handshake agreed on
	// permessage-deflate, without context takeover on either side, and 0 when
	// it did not.
	Window() int
}

// EndReason says why the data plane ended a pinned request.
type EndReason uint8

// End reasons.
const (
	EndNone  EndReason = iota
	EndGrace           // RZ-RT-014
	EndDrain           // RZ-RT-016
)

// PinnedRequest is the pooled per-request record the ending protocol acts
// on. Mu guards Committed, Words and Ended; the handler commits under Mu.
type PinnedRequest struct {
	Mu        sync.Mutex
	Committed bool
	// Words is set for a stream that tells its client in its protocol's words,
	// behind what it was sent, that it was ended (LongLived.Words).
	Words bool
	Ended EndReason
	// Cancel cancels the request's root context.
	Cancel context.CancelFunc
	// RC sets deadlines on the client connection.
	RC *http.ResponseController

	prev, next *PinnedRequest
}

// Pins counts and lists the requests pinned to one snapshot, in
// cache-line-padded stripes (S = min(GOMAXPROCS at start, 8)). Zero pins
// proves no request runs on the snapshot.
type Pins struct {
	stripes []pinStripe
	ending  atomic.Bool
}

type pinStripe struct {
	n    atomic.Int64
	mu   sync.Mutex
	head *PinnedRequest
	_    [40]byte
}

// NewPins returns n stripes.
func NewPins(n int) *Pins { return &Pins{stripes: make([]pinStripe, max(n, 1))} }

// Add pins r on stripe s.
func (p *Pins) Add(s int, r *PinnedRequest) {
	st := &p.stripes[s%len(p.stripes)]
	st.n.Add(1)
	st.mu.Lock()
	r.prev, r.next = nil, st.head
	if st.head != nil {
		st.head.prev = r
	}
	st.head = r
	st.mu.Unlock()
}

// Remove unpins r from stripe s.
func (p *Pins) Remove(s int, r *PinnedRequest) {
	st := &p.stripes[s%len(p.stripes)]
	st.mu.Lock()
	if r.prev != nil {
		r.prev.next = r.next
	} else if st.head == r {
		st.head = r.next
	}
	if r.next != nil {
		r.next.prev = r.prev
	}
	r.prev, r.next = nil, nil
	st.mu.Unlock()
	st.n.Add(-1)
}

// End notes that the ending protocol is about to end what is pinned, so whatever pins
// from then on may be missed.
func (p *Pins) End() { p.ending.Store(true) }

// Ending reports whether End was called.
func (p *Pins) Ending() bool { return p.ending.Load() }

// Count returns the number of pinned requests.
func (p *Pins) Count() int64 {
	var n int64
	for i := range p.stripes {
		n += p.stripes[i].n.Load()
	}
	return n
}

// Each calls fn for every pinned request, one stripe at a time; fn must
// not call Add or Remove.
func (p *Pins) Each(fn func(*PinnedRequest)) {
	for i := range p.stripes {
		st := &p.stripes[i]
		st.mu.Lock()
		for r := st.head; r != nil; r = r.next {
			fn(r)
		}
		st.mu.Unlock()
	}
}
