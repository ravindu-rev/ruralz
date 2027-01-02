// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package emit is the telemetry contract every area records through:
// metric handles resolved at snapshot compile time, the tracer, the access
// log, degraded states and cleartext hops. internal/telemetry implements
// it on Ruralz-owned aggregates and the OpenTelemetry SDK; no other
// package imports OpenTelemetry. Recording methods take no locks, allocate
// nothing and never block; loggers are *slog.Logger values from
// internal/telemetry (tests pass slog.New(slog.DiscardHandler)). It also
// provides GatewayTimer, the excluded-section clock of gateway-added time,
// and OriginOf, the origin classification of listener requests, so the
// recording sites need no other telemetry package.
package emit

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Stripe selects a counter stripe (min(GOMAXPROCS, 8) stripes); it is
// assigned per connection at accept and offset per request.
type Stripe uint8

// Counter is a monotonic counter handle.
type Counter interface{ Add(s Stripe, n uint64) }

// Gauge is a gauge handle.
type Gauge interface {
	Add(s Stripe, d int64)
	Set(v int64)
}

// OptionalGauge is a gauge handle for a number that at times nobody knows: its series is
// there from Set to Clear, and not before the first Set.
type OptionalGauge interface {
	Set(v int64)
	Clear()
}

// Histogram records integers: nanoseconds for duration sets, bytes for the
// bytes set, millionths for the ratio set.
type Histogram interface {
	Record(s Stripe, v uint64)
	// RecordExemplar is called only for sampled requests.
	RecordExemplar(s Stripe, v uint64, ex Exemplar)
}

// StatusCounter counts by status_class derived from an HTTP status.
type StatusCounter interface{ Inc(s Stripe, status int) }

// CodeCounter counts by a registered RZ code label, created on first use.
type CodeCounter interface{ Inc(s Stripe, code string) }

// Exemplar links a histogram observation to a sampled trace.
type Exemplar struct {
	TraceID [16]byte
	SpanID  [8]byte
	Time    time.Time
}

// Label value indexes. Each enumerated label of catalog.Families is an
// index into the handle arrays below; Num* is the array length.

// Protocols of a connection: http1, http2, http3, and mqtt for that of a
// device (catalog.ConnectionProtocols). A message counts under mqtt too, whether
// a device or an MQTT broker has sent it.
const (
	ProtoHTTP1 = iota
	ProtoHTTP2
	ProtoHTTP3
	ProtoMQTT
	NumProtocols
)

// Protocols of a session, in catalog.SessionProtocols() order: sse,
// websocket, grpc, graphql. A request counts under one of them or under its
// connection's protocol, so their indexes follow those.
const (
	ProtoSSE = iota + NumProtocols
	ProtoWebSocket
	ProtoGRPC
	ProtoGraphQL
	// NumSessionProtocols is how many protocols sessions have.
	NumSessionProtocols = iota
)

// Protocols of a message that comes from a broker: kafka, nats. Nobody has a
// connection of these to a listener, so they follow those of the sessions.
const (
	ProtoKafka = iota + NumProtocols + NumSessionProtocols
	ProtoNATS
	// NumRequestProtocols is how many protocols a request can count under.
	NumRequestProtocols
)

// Origins: upstream, node, dependency.
const (
	OriginUpstream = iota
	OriginNode
	OriginDependency
	NumOrigins
)

// OriginOf returns the origin label index of a response for
// ruralz_http_listener_requests_total: OriginUpstream when the status
// was passed through from an Upstream response; OriginDependency for a
// Node-generated response with an RZ-UP-* code or RZ-AI-004, RZ-AI-005
// or RZ-AI-013 (the Upstream or provider could not answer); OriginNode
// for every other Node-generated response, RZ-STS codes and responses
// without a code included.
func OriginOf(code string, fromUpstream bool) int {
	switch {
	case fromUpstream:
		return OriginUpstream
	case strings.HasPrefix(code, "RZ-UP-"):
		return OriginDependency
	}
	switch code {
	case "RZ-AI-004", "RZ-AI-005", "RZ-AI-013":
		return OriginDependency
	default:
		return OriginNode
	}
}

// Connection results: accepted, tls_failure, refused.
const (
	ConnAccepted = iota
	ConnTLSFailure
	ConnRefused
	NumConnResults
)

// Cache results: hit, miss, bypass, stale, stale_error, coalesced
// (catalog.CacheResults).
const (
	CacheHit = iota
	CacheMiss
	CacheBypass
	CacheStale
	CacheStaleError
	// CacheCoalesced is a miss that reused a concurrent miss's fetch; the
	// cache Filter records it when miss coalescing gives the follower the
	// leader's response.
	CacheCoalesced
	NumCacheResults
)

// Cache revalidation results: refreshed, ended, kept, skipped
// (catalog.CacheRevalidationResults).
const (
	RevalidationRefreshed = iota
	RevalidationEnded
	RevalidationKept
	RevalidationSkipped
	NumRevalidationResults
)

// Mirror results: sent, dropped, failed (catalog.MirrorResults).
const (
	MirrorSent = iota
	MirrorDropped
	MirrorFailed
	NumMirrorResults
)

// Hedge results: won, lost (catalog.HedgeResults).
const (
	HedgeWon = iota
	HedgeLost
	NumHedgeResults
)

// Results of an operation on a GraphQL session: completed, refused, failed,
// canceled (catalog.SessionOperationResults).
const (
	OperationCompleted = iota
	OperationRefused
	OperationFailed
	OperationCanceled
	NumOperationResults
)

// Types of an operation on a GraphQL session: query, mutation, subscription
// (catalog.SessionOperationTypes).
const (
	OperationQuery = iota
	OperationMutation
	OperationSubscription
	NumOperationTypes
)

// Rate limit results: allow, deny_local, deny_global, fail_open,
// fail_closed, allow_local (a local-only entry or a localOnly Policy).
const (
	RateLimitAllow = iota
	RateLimitDenyLocal
	RateLimitDenyGlobal
	RateLimitFailOpen
	RateLimitFailClosed
	RateLimitAllowLocal
	NumRateLimitResults
)

// Rate limit key-table segments of ruralz_ratelimit_bucket_evictions_total:
// main, local_only.
const (
	BucketSegmentMain = iota
	BucketSegmentLocalOnly
	NumBucketSegments
)

// Quota results: allow, deny, no_quota, fail_open, fail_closed.
const (
	QuotaAllow = iota
	QuotaDeny
	QuotaNoQuota
	QuotaFailOpen
	QuotaFailClosed
	NumQuotaResults
)

// Store skip reasons: size_limit, buffer_budget, memory.
const (
	SkipSizeLimit = iota
	SkipBufferBudget
	SkipMemory
	NumSkipReasons
)

// Failure modes: open, closed.
const (
	ModeOpen = iota
	ModeClosed
	NumModes
)

// Attempt errors: none, connect, timeout, reset, tls, refused.
const (
	ErrNone = iota
	ErrConnect
	ErrTimeout
	ErrReset
	ErrTLS
	ErrRefused
	NumAttemptErrors
)

// Breaker states: closed, open, half_open.
const (
	BreakerClosed = iota
	BreakerOpen
	BreakerHalfOpen
	NumBreakerStates
)

// Ejection reasons: passive, active.
const (
	EjectPassive = iota
	EjectActive
	NumEjectReasons
)

// Upstream degraded reasons: panic, discovery_stale, balancer_budget,
// broker_unreachable.
const (
	UpDegradedPanic = iota
	UpDegradedDiscoveryStale
	UpDegradedBalancerBudget
	UpDegradedBrokerUnreachable
	NumUpDegraded
)

// CEL fields that a request to an Upstream evaluates: hashKey, retryOn and
// failureWhen of the Upstream, when of the candidates of its AIModels, and
// topicExpression, key, headers and messageId of the messaging settings of a broker.
const (
	CELHashKey = iota
	CELRetryOn
	CELFailureWhen
	CELWhen
	CELTopicExpression
	CELKey
	CELHeaders
	CELMessageID
	NumCELFields
)

// Pool states: idle, active.
const (
	PoolIdle = iota
	PoolActive
	NumPoolStates
)

// State Store op labels, in catalog.Ops() order: gcra, quota, cache_get,
// script_multi, pipeline, cache_set, cache_invalidate, refund, plugin_get,
// plugin_incr, budget, settle, semantic_get, semantic_set. They index
// StateMetrics;
// statestore.OpKind.Label and RoundTrip.Label map onto them.
const (
	StateOpGCRA = iota
	StateOpQuota
	StateOpCacheGet
	StateOpScriptMulti
	StateOpPipeline
	StateOpCacheSet
	StateOpCacheInvalidate
	StateOpRefund
	StateOpPluginGet
	StateOpPluginIncr
	StateOpBudget
	StateOpSettle
	StateOpSemanticGet
	StateOpSemanticSet
	NumStateOps
)

// State Store call results: ok, error, timeout, skipped (statestore.Result
// values are these indexes).
const (
	StateResultOK = iota
	StateResultError
	StateResultTimeout
	StateResultSkipped
	NumStateResults
)

// State Store call zones, in catalog.Zones() order: same, cross, unknown.
// They index the second dimension of StateMetrics.CallDuration.
const (
	StateZoneSame = iota
	StateZoneCross
	StateZoneUnknown
	NumStateZones
)

// Post-commit write kinds, in catalog.WriteKinds() order: refund,
// cache_set, cache_invalidate, plugin_incr, settle, semantic_set.
const (
	WriteRefund = iota
	WriteCacheSet
	WriteCacheInvalidate
	WritePluginIncr
	WriteSettle
	WriteSemanticSet
	NumWriteKinds
)

// Plugin instance states, in catalog.PluginInstanceStates() order: idle,
// busy.
const (
	PluginIdle = iota
	PluginBusy
	NumPluginStates
)

// Guest log results, in catalog.GuestLogResults() order: written,
// truncated, dropped.
const (
	GuestLogWritten = iota
	GuestLogTruncated
	GuestLogDropped
	NumGuestLogResults
)

// ListenerRequests counts ruralz_http_listener_requests_total; protocol is
// a connection's, a session's or a message's.
type ListenerRequests interface {
	Inc(s Stripe, protocol int, status int, origin int)
}

// ListenerMetrics are the handles of one value of the label listener: a listener
// or an event source.
type ListenerMetrics struct {
	Requests        ListenerRequests
	GatewayDuration Histogram
	RequestBody     Histogram
	ResponseBody    Histogram
	Active          Gauge
	OpenConns       [NumProtocols]Gauge
	Conns           [NumProtocols][NumConnResults]Counter
	TLSHandshake    Histogram
	// Sessions records ruralz_http_session_duration_seconds; Session
	// returns the handle of a protocol.
	Sessions [NumSessionProtocols]Histogram
	// Devices are for an mqtt or mqtts listener (Shape.DeviceListeners), and Source is
	// for an event source (Shape.EventSources).
	Devices DeviceMetrics
	Source  EventSourceMetrics
}

// Session returns the histogram of the sessions of protocol, one of the
// session protocols.
func (m *ListenerMetrics) Session(protocol int) Histogram { return m.Sessions[protocol-NumProtocols] }

// RouteMetrics are one Route's handles (folded Routes share _overflow).
type RouteMetrics struct {
	Requests StatusCounter
	Duration Histogram
	Cache    [NumCacheResults]Counter
	// Revalidations counts ruralz_cache_revalidations_total by the
	// Revalidation* result; the Response Cache's background revalidation
	// workers record into the handles of the Route that queued the job.
	Revalidations [NumRevalidationResults]Counter
	// SSEBuffered counts ruralz_sse_buffered_total: the event streams a
	// response body gate reads whole before the client gets any of them, each
	// as the gate begins, whatever becomes of it.
	SSEBuffered Counter
	// Operations are what the GraphQL sessions of its clients record.
	Operations SessionOperationMetrics
	// AI is what the Policies of the Route record about AI requests.
	AI RouteAIMetrics
}

// SessionOperationMetrics are the handles of one Route for the operations that
// clients send on GraphQL sessions
// (docs/architecture/07-multi-protocol.md "Operations of a session").
type SessionOperationMetrics struct {
	// Results counts ruralz_graphql_session_operations_total by the Operation*
	// result: each operation once.
	Results [NumOperationResults]Counter
	// Durations records ruralz_graphql_session_operation_duration_seconds by the
	// Operation* type.
	Durations [NumOperationTypes]Histogram
}

// NoopSessionOperations returns handles of a Route for the operations of sessions
// that record nothing.
func NoopSessionOperations() SessionOperationMetrics {
	var m SessionOperationMetrics
	for i := range m.Results {
		m.Results[i] = noopAICounter{}
	}
	for i := range m.Durations {
		m.Durations[i] = noopAIHistogram{}
	}
	return m
}

// MirrorMetrics are one Route mirror's handles: ruralz_upstream_mirrors_total
// by the Mirror* result, for the Route and the mirror's Upstream (folded
// mirrors share _overflow).
type MirrorMetrics struct {
	Results [NumMirrorResults]Counter
}

// AuthDecisions counts ruralz_auth_decisions_total: allow with no code,
// deny with the RZ code.
type AuthDecisions interface {
	Allow(s Stripe)
	Deny(s Stripe, code string)
}

// EventCounter counts ruralz_plugin_guest_events_total by the name the
// guest gives.
type EventCounter interface {
	// Add adds n to name, whose series starts with its first Add; false
	// when the Policy already counts its most names and name is none of
	// them.
	Add(s Stripe, name string, n uint64) bool
}

// PluginMetrics are a plugin Policy's handles of the ruralz_plugin_*
// families. Instances and MemoryReserved are read, not recorded: the
// Plugin host sets them from its pools before each collection.
type PluginMetrics struct {
	CallDuration [phase.Count]Histogram
	CallOverhead [phase.Count]Histogram
	PoolWait     Histogram
	Failures     CodeCounter
	Instances    [NumPluginStates]Gauge
	GuestEvents  EventCounter
	GuestLogs    [NumGuestLogResults]Counter
	// MemoryReserved is the gauge of the Policy's Plugin, one for all the
	// Policies that name it.
	MemoryReserved Gauge
}

// PolicyMetrics are one Policy's handles. Families a Policy type never
// records hold no-op handles.
type PolicyMetrics struct {
	Duration          [phase.Count]Histogram
	ShortCircuits     [phase.Count]StatusCounter
	Failures          [phase.Count][NumModes]Counter
	Auth              AuthDecisions
	JWKSAge           Gauge
	UpstreamTokenAge  Gauge
	UpstreamRefreshes Counter
	RateLimit         [NumRateLimitResults]Counter
	BucketEvictions   [NumBucketSegments]Counter
	Quota             [NumQuotaResults]Counter
	StoreSkipped      [NumSkipReasons]Counter
	Plugin            PluginMetrics
	// AI is what a Policy of the AI gateway records.
	AI PolicyAIMetrics
}

// UpstreamAttempts counts ruralz_upstream_attempts_total.
type UpstreamAttempts interface {
	Inc(s Stripe, status int, attemptErr int)
}

// UpstreamMetrics are one Upstream's handles.
type UpstreamMetrics struct {
	Attempts             UpstreamAttempts
	AttemptDuration      Histogram
	Retries              Counter
	RetryBudgetExhausted Counter
	Hedges               [NumHedgeResults]Counter
	BreakerState         [NumBreakerStates]Gauge
	Ejections            [NumEjectReasons]Counter
	HealthyEndpoints     Gauge
	ProbesSkipped        Counter
	Degraded             [NumUpDegraded]Gauge
	CELErrors            [NumCELFields]Counter
	PoolConnections      [NumPoolStates]Gauge
	// Unconfirmed is ruralz_upstream_unconfirmed_messages, of the Upstream of a message
	// broker (Shape.Brokers).
	Unconfirmed Gauge
	// Credential records what the Node fetches to sign in at the brokers of an Upstream
	// (BrokerShape.Fetches).
	Credential *CredentialMetrics
}

// StateMetrics are the State Store handles, indexed by the StateOp*,
// StateZone*, StateResult* and Write* constants (never by
// statestore.OpKind values).
type StateMetrics struct {
	// CallDuration is ruralz_state_call_duration_seconds by op and zone.
	CallDuration  [NumStateOps][NumStateZones]Histogram
	Calls         [NumStateOps][NumStateResults]Counter
	Ops           [NumStateOps]Counter // by kind (single-operation ops)
	WritesDropped [NumWriteKinds]Counter
	QueueItems    Gauge
	// InFlight is ruralz_state_inflight_calls: the State Store calls
	// holding a slot of the Node's in-flight ceiling (statestore.InFlight),
	// added to as a call takes its slot and subtracted from as it frees it.
	InFlight Gauge
}

// ConfigMetrics are the configuration and snapshot handles.
type ConfigMetrics struct {
	// Activations counts {result, code}: Activated(code "") or Rejected(code).
	Activated          Counter
	Rejected           CodeCounter
	ActivationDuration func(stage string, sizeClass string) Histogram
	RetiredSnapshots   Gauge
	RetirementEnded    Counter
	// EngineMemory and EngineEntities are the active snapshot's
	// authz.opa and authz.cedar engines: estimated compiled memory and
	// Cedar entities.
	EngineMemory   Gauge
	EngineEntities Gauge
	// RevisionInfo sets the at most two ruralz_config_revision_info series.
	RevisionInfo       func(role string, display string)
	SecretRotationFail func(provider string) Counter
}

// NodeMetrics are the Node-wide handles, available before any Revision.
type NodeMetrics struct {
	NodeResponses          CodeCounter
	GatewayDurationSkipped Counter
	BufferedBytes          Gauge
	TapEventsDropped       Counter
	// AccessLogCELErrors counts
	// ruralz_telemetry_access_log_cel_errors_total: runtime errors of
	// Gateway.spec.telemetry.accessLog.when, which the request handler
	// records; each still writes its entry.
	AccessLogCELErrors Counter
	// AICaptures counts ruralz_ai_incomplete_captures_total by the AICapture*
	// reason: the model calls whose span lacks text that it should show.
	AICaptures [NumAICaptureLossReasons]Counter
	State      StateMetrics
	Config     ConfigMetrics
}

// Shape is what admission needs from a compiled Revision.
type Shape struct {
	// Listeners are the listeners of the Gateway and its event sources, no two
	// with one name.
	Listeners []string
	Routes    []string
	Upstreams []string
	Policies  []PolicyShape
	// DeviceListeners are the names (a subset of Listeners) of the mqtt and
	// mqtts listeners. Of the families with the label protocol they have the
	// label sets of mqtt alone, which no other listener has, and only they have
	// those of ListenerMetrics.Devices.
	DeviceListeners []string
	// EventSources are those of Listeners that are event sources. Of the families
	// with the label protocol each has the label sets of its own protocol alone, and it
	// has none about the connections of clients, since the Node connects to its broker.
	EventSources []EventSourceShape
	// CachedRoutes are the names (a subset of Routes) of the Routes whose
	// effective chain holds a cache Policy at any scope. Only these get
	// ruralz_cache_requests_total and ruralz_cache_revalidations_total
	// label sets; every other Route's RouteMetrics.Cache and Revalidations
	// hold no-op handles.
	CachedRoutes []string
	// GatedRoutes are the names (a subset of Routes) of the Routes a Policy
	// of which reads or replaces a response body, whatever scope attaches
	// it. Only these can buffer an event stream, so only they get a
	// ruralz_sse_buffered_total label set; every other Route's
	// RouteMetrics.SSEBuffered is a no-op handle.
	GatedRoutes []string
	// SessionRoutes are the names (a subset of Routes) of the Routes whose clients
	// send GraphQL operations on sessions. Only these get the label sets of
	// ruralz_graphql_session_operations_total and
	// ruralz_graphql_session_operation_duration_seconds; every other Route's
	// RouteMetrics.Operations holds no-op handles.
	SessionRoutes []string
	// Brokers are the Upstreams of a message broker, each one of Upstreams. Only these
	// get a ruralz_upstream_unconfirmed_messages label set, and they get none of
	// ruralz_upstream_ejections_total, ruralz_upstream_healthy_endpoints and
	// ruralz_upstream_probes_skipped_total, since neither a balancer nor a health check
	// chooses among brokers: those handles are no-ops.
	Brokers []BrokerShape
	// Mirrors are the Route mirrors, each named by its Route (one of
	// Routes) and the Upstream it copies requests to: each gets the label
	// sets of ruralz_upstream_mirrors_total.
	Mirrors []MirrorShape
	// AI are the AI Routes and what they call; empty without any.
	AI AIShape
}

// EventSourceShape names an event source for admission.
type EventSourceShape struct {
	Name string
	// Protocol is the protocol of its messages: ProtoKafka, ProtoNATS or ProtoMQTT.
	Protocol int
}

// BrokerShape names the Upstream of a message broker for admission.
type BrokerShape struct {
	Upstream string
	// Fetches is set when the Node fetches what it signs in with: an access token or
	// keyless AWS credentials. Only then does the Upstream get the label sets of
	// ruralz_upstream_token_age_seconds and ruralz_upstream_token_refresh_failures_total;
	// the handles of any other one are no-ops.
	Fetches bool
}

// MirrorShape names one Route mirror for admission.
type MirrorShape struct {
	Route, Upstream string
}

// PolicyShape describes one Policy for admission.
type PolicyShape struct {
	Name string
	Type string
	// Plugin is the Plugin a plugin Policy runs, "" for every other type.
	Plugin  string
	Scopes  phase.ScopeSet
	Phases  phase.Set
	Codes   []string
	Gateway bool // attached at Gateway scope: its hot label sets are striped
	// Fetches is set when the Node fetches the credentials that the Policy gives
	// an Upstream: a token or keyless AWS credentials.
	Fetches bool
	// Calls are the provider calls the Policy makes itself, in config order:
	// the embedding of an ai.semantic-cache or the moderations of an
	// ai.guardrail.
	Calls []AICallShape
	// Tools name the tools of an ai.mcp Policy, in config order.
	Tools []string
}

// Plan is the admission result of one Revision: handles for every
// resource, folded ones pointing at _overflow. Never nil handles.
type Plan interface {
	Listener(name string) *ListenerMetrics
	Route(name string) *RouteMetrics
	Upstream(name string) *UpstreamMetrics
	Policy(name string) *PolicyMetrics
	// Mirror returns the handles of the mirror of route to upstream.
	Mirror(route, upstream string) *MirrorMetrics
	// AIModel returns the handles of the AIModel aimodel as route serves it.
	AIModel(route, aimodel string) *AIModelMetrics
	// AICredential returns the handles of the token or the keyless credentials
	// that the Node fetches for the AIProvider provider; those of one with an API
	// key or static keys record nothing.
	AICredential(provider string) *CredentialMetrics
}

// Binding tracks which label sets a snapshot references.
type Binding interface {
	// Retire marks the snapshot retired or closing.
	Retire()
	// Release ends label sets no live snapshot references.
	Release()
}

// Meter admits Revisions and exposes Node-wide handles.
type Meter interface {
	// Admit plans handles off the request path, deterministically.
	Admit(s Shape) (Plan, error)
	// Bind is called at the swap.
	Bind(p Plan) Binding
	// Node returns the Node-wide handles.
	Node() *NodeMetrics
	// NewStripe returns the stripe of a new connection (round robin).
	NewStripe() Stripe
}

// NodeStatus sets degraded reasons and cleartext hops.
type NodeStatus interface {
	// SetDegraded raises or clears reason for source; the gauge is 1 while
	// any source holds it.
	SetDegraded(r catalog.Reason, source string, on bool)
	// SetCleartextHops sets the count of cleartext hops of one kind.
	SetCleartextHops(h catalog.Hop, n int)
}

// Decision is the one sampling decision of a request.
type Decision struct {
	TraceID      [16]byte
	ServerSpanID [8]byte
	ParentSpanID [8]byte
	Remote       bool
	Sampled      bool
	// TraceState is the validated raw tracestate, re-injected unchanged.
	TraceState string
}

// Outcome values of ruralz.outcome.
const (
	OutcomeContinue     = "continue"
	OutcomeRespond      = "respond"
	OutcomeCannotDecide = "cannot_decide"
	OutcomeSkipped      = "skipped"
)

// Span is a started span; the no-op span of an unsampled request costs
// nothing. End must be called exactly once.
type Span interface {
	SetAttr(key string, v slog.Value)
	// Event adds an event to the span, such as catalog.EventStreamEnded,
	// with the RZ code it happened with, "" for none.
	Event(name, code string)
	SpanID() [8]byte
	End(status int, code, errorType string)
}

// ServerAttrs are the SERVER span attributes known at start.
type ServerAttrs struct {
	Listener, Scheme, Host, Path, ClientAddress, UserAgent, Protocol string
	Port                                                             int
}

// FilterAttrs are the attributes of ruralz.filter.<name>.
type FilterAttrs struct {
	PolicyType string
	Phase      phase.Phase
}

// UpstreamAttrs are the attributes of ruralz.upstream.<name>.
type UpstreamAttrs struct {
	// Hedge marks the attempt that a leg sent to another Endpoint while its
	// first one still waited for its answer.
	Hedge    bool
	Attempt  int
	Endpoint string
	Step     string
	// Messaging is the messaging system, such as "kafka", when the attempt sends a
	// message to a broker: the span is then of kind PRODUCER and has the attributes of
	// the messaging conventions (catalog.AttrMessagingDestination and those after it)
	// instead of those for HTTP.
	Messaging string
}

// MessageAttrs are the attributes of the CONSUMER span of an attempt of a message that
// is a request, known at its start (docs/architecture/10-observability.md "Span model").
type MessageAttrs struct {
	// Listener is the event source or the MQTT listener that the message came from, and
	// System its messaging system: kafka, nats or mqtt.
	Listener, System string
	// Topic is the topic or the subject, and ID the ID of the message, "" without one.
	Topic, ID string
	// Group is the consumer group of an event source, "" for the message of a device.
	Group string
	// Partition and Offset are where Kafka has the message; Partition is "" for every
	// other system.
	Partition string
	Offset    int64
	// Tentative says that the attempt may turn out to be none, so the spans below this
	// one wait until it has ended (MessageSpan).
	Tentative bool
}

// MessageSpan is the span of a sampled attempt of a message. Where the attempt is
// Tentative, the spans below it, which end before it does, are exported once End says
// that it was an attempt.
type MessageSpan interface {
	Span
	// Discard takes the place of End for a tentative attempt that was none: neither
	// this span nor any below it is exported, and nothing counts them.
	Discard()
}

// Tracer makes the per-request trace decision and starts spans. Span names
// are precomputed at compile time (catalog.FilterSpanName).
type Tracer interface {
	// Decide extracts traceparent and tracestate, applies the ratio and the
	// root and parent caps, and fills d. It allocates nothing except the
	// combined value when a request carries several tracestate field lines
	// that are valid together: one allocation, since RFC 9110 requires the
	// lines to be combined and Decision.TraceState is a single string.
	// Invalid client input allocates nothing.
	Decide(h http.Header, ratio float64, d *Decision)
	// DecideChild fills d with the decision of a request the Node itself makes
	// for the one parent decided (docs/architecture/03-data-plane.md "Internal
	// requests"): the same trace and tracestate, sampled as parent is without
	// another turn at a cap, and a new server span, a child of parent's. It
	// allocates nothing.
	DecideChild(parent, d *Decision)
	StartServer(ctx context.Context, d *Decision, method string, a ServerAttrs) (context.Context, Span)
	// StartMessage starts the CONSUMER span of an attempt of a message that is a
	// request, which takes the place of the server span. It is a MessageSpan while the
	// spans of sampled requests are exported.
	StartMessage(ctx context.Context, d *Decision, a MessageAttrs) (context.Context, Span)
	StartRouteMatch(ctx context.Context) (context.Context, Span)
	StartFilter(ctx context.Context, spanName string, a FilterAttrs) (context.Context, Span)
	StartUpstream(ctx context.Context, spanName string, a UpstreamAttrs) (context.Context, Span)
	// ContextWithSpan returns ctx, its deadline and cancellation kept, with
	// s, a span this Tracer started, as the parent of the spans started
	// from it; a no-op span returns ctx. An upstream leg runs the leg
	// Phases that outlive their attempt's context on the leg context under
	// the attempt's span.
	ContextWithSpan(ctx context.Context, s Span) context.Context
	// Inject replaces client traceparent and tracestate on an outgoing leg.
	Inject(ctx context.Context, d *Decision, h http.Header)
}

// Excluder marks sections excluded from gateway-added time (client I/O,
// upstream I/O, State Store round trips, declared remote calls). Calls
// nest; it is safe from parallel legs.
type Excluder interface {
	Enter(now time.Time)
	Leave(now time.Time)
}

// NoopExcluder returns an Excluder that marks nothing, for what no request
// waits for.
func NoopExcluder() Excluder { return noopExcluder{} }

type noopExcluder struct{}

func (noopExcluder) Enter(time.Time) {}
func (noopExcluder) Leave(time.Time) {}

// AccessRecord is one access log record, filled on the request goroutine
// in onLog. Strings must be immutable values (net/http request strings are),
// never views of pooled buffers; the writer truncates and encodes. Messages
// is true for a stream or session whose messages were counted, MessagesIn
// those the client sent and MessagesOut those it got; the record of any
// other request holds no counts. MessagePosition is where the broker of an event
// source has the message that the request stands for, "" where it says no place, and
// MessageAttempt which attempt of the message this is, from 1 and zero for every other
// request.
type AccessRecord struct {
	Start                                time.Time
	TraceID                              [16]byte
	SpanID                               [8]byte
	Sampled                              bool
	Revision                             string
	Listener, Protocol, Route            string
	Method, Host, Path                   string
	Status                               int
	Code                                 string
	Duration                             time.Duration
	RequestBytes, ResponseBytes          int64
	Messages                             bool
	MessagesIn, MessagesOut              int64
	MessagePosition                      string
	MessageAttempt                       int
	GatewayDuration                      time.Duration
	GatewayDurationSkipped               bool
	UpstreamDuration, StateStoreDuration time.Duration
	ClientAddress, UserAgent, TLSVersion string
	Consumer, Tier, AuthMethod           string
	Upstream, Endpoint                   string
	Attempts                             int
	ShortCircuitPolicy                   string
	ShortCircuitPhase                    phase.Phase
	FailureModes                         []FailureModeEntry
	Cache                                string
	// AI are the usage records of the request, one per model call: the
	// member ai.
	AI []usage.Record
}

// FailureModeEntry is one undecided Policy (at most 8 per record).
type FailureModeEntry struct {
	Policy string
	Phase  phase.Phase
	Mode   string
}

// AccessLog is the bounded, non-blocking access log writer.
type AccessLog interface {
	// Acquire returns a pooled, reset record.
	Acquire() *AccessRecord
	// Submit enqueues r (dropping with a counter when full) and returns it
	// to the pool after encoding; the caller must not touch r afterwards.
	Submit(r *AccessRecord)
}
