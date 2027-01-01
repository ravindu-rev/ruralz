// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package catalog is the Ruralz telemetry name catalog of
// docs/architecture/10-observability.md: metric families with type,
// histogram bounds, unit and labels; degraded reasons; cleartext hops; span
// names and attribute keys; process-log keys. It imports only the standard
// library so repocheck can import it: a metric or span name literal outside
// this package is a finding.
package catalog

import "slices"

// Kind is an instrument type.
type Kind uint8

// Instrument types.
const (
	Counter Kind = iota + 1
	Gauge
	Histogram
)

// Bounds names one of the five histogram bound sets.
type Bounds uint8

// Histogram bound sets (13 bounds each).
const (
	BoundsNone Bounds = iota
	BoundsFast
	BoundsRequest
	BoundsControl
	BoundsBytes
	BoundsRatio
)

// Seconds returns the bounds in base units.
func (b Bounds) Seconds() []float64 {
	switch b {
	case BoundsFast:
		return []float64{0.00001, 0.000025, 0.00005, 0.0001, 0.00015, 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.1}
	case BoundsRequest:
		return []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 60}
	case BoundsControl:
		return []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 30, 60, 120, 3600}
	case BoundsBytes:
		return []float64{64, 256, 1024, 4096, 16384, 65536, 262144, 1048576, 4194304, 16777216, 67108864, 268435456, 1073741824}
	case BoundsRatio:
		return []float64{0.5, 0.75, 0.9, 0.95, 0.98, 0.99, 1, 1.01, 1.02, 1.05, 1.1, 1.25, 1.5}
	default:
		return nil
	}
}

// Class is how a family's label sets are admitted.
type Class uint8

// Admission classes.
const (
	// ClassListener families (listener or enumeration-only) never fold.
	ClassListener Class = iota + 1
	// ClassRoute families fold per Route.
	ClassRoute
	// ClassUpstream families fold per Upstream.
	ClassUpstream
	// ClassPolicy families fold per Policy.
	ClassPolicy
	// ClassPlugin families fold per Plugin.
	ClassPlugin
	// ClassNamed families of Ruralz Control start with a label that names
	// one of its resources, a Cluster or an Environment: their label sets
	// come and go with it and never fold.
	ClassNamed
	// ClassAIModel families fold per AIModel: per model it calls at a
	// provider, and its fallbacks together.
	ClassAIModel
	// ClassAIProvider families fold per model of an AIProvider, or per
	// AIProvider.
	ClassAIProvider
)

// Label is one label of a family.
type Label struct {
	// Name is the label name.
	Name string
	// Values are the enumeration values; nil for resource names and codes.
	Values []string
	// Code is true when values are registered RZ codes.
	Code bool
}

// Family is one metric family.
type Family struct {
	// Name is the exact name, identical in OTLP and /metrics.
	Name string
	// Kind is the instrument type.
	Kind Kind
	// Bounds is the histogram set.
	Bounds Bounds
	// Unit is UCUM.
	Unit string
	// Labels in order.
	Labels []Label
	// Class is the admission class.
	Class Class
	// Striped marks hot label sets.
	Striped bool
}

// Metric family names. Code uses these constants, never literals.
const (
	HTTPRequestsTotal                   = "ruralz_http_requests_total"
	HTTPListenerRequestsTotal           = "ruralz_http_listener_requests_total"
	HTTPNodeResponsesTotal              = "ruralz_http_node_responses_total"
	HTTPRequestDurationSeconds          = "ruralz_http_request_duration_seconds"
	HTTPSessionDurationSeconds          = "ruralz_http_session_duration_seconds"
	HTTPGatewayDurationSeconds          = "ruralz_http_gateway_duration_seconds"
	HTTPGatewayDurationSkippedTotal     = "ruralz_http_gateway_duration_skipped_total"
	HTTPRequestBodyBytes                = "ruralz_http_request_body_bytes"
	HTTPResponseBodyBytes               = "ruralz_http_response_body_bytes"
	HTTPActiveRequests                  = "ruralz_http_active_requests"
	ListenerOpenConnections             = "ruralz_listener_open_connections"
	ListenerConnectionsTotal            = "ruralz_listener_connections_total"
	ListenerTLSHandshakeDurationSeconds = "ruralz_listener_tls_handshake_duration_seconds"
	MQTTConnections                     = "ruralz_mqtt_connections"
	MQTTConnectsTotal                   = "ruralz_mqtt_connects_total"
	MQTTDisconnectsTotal                = "ruralz_mqtt_disconnects_total"
	FilterDurationSeconds               = "ruralz_filter_duration_seconds"
	FilterShortCircuitsTotal            = "ruralz_filter_short_circuits_total"
	FilterFailuresTotal                 = "ruralz_filter_failures_total"
	AuthDecisionsTotal                  = "ruralz_auth_decisions_total"
	AuthJWKSAgeSeconds                  = "ruralz_auth_jwks_age_seconds"
	AuthUpstreamTokenAgeSeconds         = "ruralz_auth_upstream_token_age_seconds" //nolint:gosec // G101: a metric name, not a credential.
	AuthUpstreamRefreshFailuresTotal    = "ruralz_auth_upstream_refresh_failures_total"
	AuthBasicRefusalsTotal              = "ruralz_auth_basic_refusals_total"
	SecurityCleartextHops               = "ruralz_security_cleartext_hops"
	RateLimitDecisionsTotal             = "ruralz_ratelimit_decisions_total"
	RateLimitBucketEvictionsTotal       = "ruralz_ratelimit_bucket_evictions_total"
	QuotaDecisionsTotal                 = "ruralz_quota_decisions_total"
	CacheRequestsTotal                  = "ruralz_cache_requests_total"
	CacheStoreSkippedTotal              = "ruralz_cache_store_skipped_total"
	CacheRevalidationsTotal             = "ruralz_cache_revalidations_total"
	CacheRevalidationDropsTotal         = "ruralz_cache_revalidation_drops_total"
	UpstreamAttemptsTotal               = "ruralz_upstream_attempts_total"
	UpstreamAttemptDurationSeconds      = "ruralz_upstream_attempt_duration_seconds"
	UpstreamRetriesTotal                = "ruralz_upstream_retries_total"
	UpstreamRetryBudgetExhaustedTotal   = "ruralz_upstream_retry_budget_exhausted_total"
	UpstreamHedgesTotal                 = "ruralz_upstream_hedges_total"
	UpstreamBreakerStateInfo            = "ruralz_upstream_breaker_state_info"
	UpstreamEjectionsTotal              = "ruralz_upstream_ejections_total"
	UpstreamHealthyEndpoints            = "ruralz_upstream_healthy_endpoints"
	UpstreamProbesSkippedTotal          = "ruralz_upstream_probes_skipped_total"
	UpstreamDegradedInfo                = "ruralz_upstream_degraded_info"
	UpstreamCELErrorsTotal              = "ruralz_upstream_cel_errors_total"
	UpstreamPoolConnections             = "ruralz_upstream_pool_connections"
	UpstreamUnconfirmedMessages         = "ruralz_upstream_unconfirmed_messages"
	UpstreamSignInAgeSeconds            = "ruralz_upstream_token_age_seconds"
	UpstreamRefreshFailuresTotal        = "ruralz_upstream_token_refresh_failures_total"
	UpstreamMirrorsTotal                = "ruralz_upstream_mirrors_total"
	StateCallDurationSeconds            = "ruralz_state_call_duration_seconds"
	StateCallsTotal                     = "ruralz_state_calls_total"
	StateOpsTotal                       = "ruralz_state_ops_total"
	StateWritesDroppedTotal             = "ruralz_state_writes_dropped_total"
	StateWriteQueueItems                = "ruralz_state_write_queue_items"
	StateInflightCalls                  = "ruralz_state_inflight_calls"
	PluginCallDurationSeconds           = "ruralz_plugin_call_duration_seconds"
	PluginCallOverheadSeconds           = "ruralz_plugin_call_overhead_seconds"
	PluginPoolWaitSeconds               = "ruralz_plugin_pool_wait_seconds"
	PluginFailuresTotal                 = "ruralz_plugin_failures_total"
	PluginPoolInstances                 = "ruralz_plugin_pool_instances"
	PluginMemoryReservedBytes           = "ruralz_plugin_memory_reserved_bytes"
	PluginGuestEventsTotal              = "ruralz_plugin_guest_events_total"
	PluginGuestLogsTotal                = "ruralz_plugin_guest_logs_total"
	SSEBufferedTotal                    = "ruralz_sse_buffered_total"
	GraphQLSessionOperationsTotal       = "ruralz_graphql_session_operations_total"
	GraphQLSessionOperationSeconds      = "ruralz_graphql_session_operation_duration_seconds"
	IngressMessagesTotal                = "ruralz_ingress_messages_total"
	IngressLagMessages                  = "ruralz_ingress_lag_messages"
	IngressHoldsTotal                   = "ruralz_ingress_holds_total"
	IngressHeldMessages                 = "ruralz_ingress_held_messages"
	IngressPausedPartitions             = "ruralz_ingress_paused_partitions"
	IngressHoldExpiriesTotal            = "ruralz_ingress_hold_expiries_total"
	ConfigRevisionInfo                  = "ruralz_config_revision_info"
	ConfigActivationsTotal              = "ruralz_config_activations_total"
	ConfigActivationDurationSeconds     = "ruralz_config_activation_duration_seconds"
	ConfigRetiredSnapshots              = "ruralz_config_retired_snapshots"
	ConfigEngineMemoryBytes             = "ruralz_config_engine_memory_bytes"
	ConfigEngineEntities                = "ruralz_config_engine_entities"
	SnapshotRetirementEndedTotal        = "ruralz_snapshot_retirement_ended_total"
	ConfigSecretRotationFailuresTotal   = "ruralz_config_secret_rotation_failures_total" //nolint:gosec // G101: a metric name, not a credential.
	NodeDegradedInfo                    = "ruralz_node_degraded_info"
	NodeBufferedBytes                   = "ruralz_node_buffered_bytes"
	NodeRevocationMarkAgeSeconds        = "ruralz_node_revocation_mark_age_seconds"
	NodeDetachedSeconds                 = "ruralz_node_detached_seconds"
	NodeControlStreamReconnectsTotal    = "ruralz_node_control_stream_reconnects_total"
	RuntimeGoroutines                   = "ruralz_runtime_goroutines"
	RuntimeHeapBytes                    = "ruralz_runtime_heap_bytes"
	RuntimeGCCyclesTotal                = "ruralz_runtime_gc_cycles_total"
	RuntimeGCCPUSecondsTotal            = "ruralz_runtime_gc_cpu_seconds_total"
	RuntimeAllocationsTotal             = "ruralz_runtime_allocations_total"
	TelemetrySpansTotal                 = "ruralz_telemetry_spans_total"
	TelemetrySpansDroppedTotal          = "ruralz_telemetry_spans_dropped_total"
	TelemetryTracesUnsampledTotal       = "ruralz_telemetry_traces_unsampled_total"
	TelemetryLogsTotal                  = "ruralz_telemetry_logs_total"
	TelemetryLogsDroppedTotal           = "ruralz_telemetry_logs_dropped_total"
	TelemetryAccessLogCELErrorsTotal    = "ruralz_telemetry_access_log_cel_errors_total"
	TelemetryFoldedLabelSets            = "ruralz_telemetry_folded_label_sets"
	TelemetrySeries                     = "ruralz_telemetry_series"
	TapEventsDroppedTotal               = "ruralz_tap_events_dropped_total"
)

// Enumerations used as label values.
func statusClasses() []string { return []string{"1xx", "2xx", "3xx", "4xx", "5xx"} }

// ConnectionProtocols returns, in label order, the protocol values of the
// connections of the clients: the HTTP versions, and MQTT for a device, whose
// messages are requests of that protocol.
func ConnectionProtocols() []string { return []string{"http1", "http2", "http3", ProtocolMQTT} }

// Protocol values of messages. What comes in at an mqtt or mqtts listener is of
// mqtt alone, and an event source has the protocol of its broker.
const (
	ProtocolMQTT  = "mqtt"
	ProtocolKafka = "kafka"
	ProtocolNATS  = "nats"
)

// RequestProtocols returns, in label order, the protocol values of a request:
// those of the connection that it came over, then those of a session, then those of
// the messages that only a broker sends.
func RequestProtocols() []string {
	return slices.Concat(ConnectionProtocols(), SessionProtocols(), []string{ProtocolKafka, ProtocolNATS})
}

// MQTTVersions returns the version values of ruralz_mqtt_connections and
// ruralz_mqtt_connects_total in label order: the versions of MQTT that a
// listener speaks.
func MQTTVersions() []string { return []string{"3.1.1", "5.0"} }

// MQTTConnectResults returns the result values of ruralz_mqtt_connects_total
// in label order: the device was told that it is connected; the Policy of
// mqtt.authentication refused it; nobody could decide, or the Node had no room;
// its CONNECT is not as MQTT has it, or asks for what there is not; or it left,
// or was silent, before it had its answer
// (docs/architecture/07-multi-protocol.md "Sign-in").
func MQTTConnectResults() []string {
	return []string{"accepted", "denied", "unavailable", "invalid", "lost"}
}

// MQTTDisconnectReasons returns the reason values of
// ruralz_mqtt_disconnects_total in label order. The device ended the connection
// itself; is gone without a word; sent what it may not send; or connected again.
// Its credential was revoked; is no credential any more, as after the rotation
// of a secret; or expired; or a new Revision changed what signed it in. A message
// has to come again, which MQTT 3.1.1 has no other answer for; the Node drains; or
// the Node had a fault as it served the connection
// (docs/architecture/07-multi-protocol.md "Life of a connection").
func MQTTDisconnectReasons() []string {
	return []string{
		"disconnected", "lost", "invalid", "taken_over",
		"revoked", "withdrawn", "expired", "superseded",
		"resend", "shutdown", "fault",
	}
}

// MessageProtocols returns the protocol values of the ruralz_ingress families in
// label order: those of the brokers that an event source reads from, of which
// devices speak mqtt.
func MessageProtocols() []string { return []string{ProtocolKafka, ProtocolNATS, ProtocolMQTT} }

// LagProtocols returns, in the same order, those of MessageProtocols whose brokers say how
// many messages wait at them, the protocol values of ruralz_ingress_lag_messages. No broker
// of MQTT does.
func LagProtocols() []string { return []string{ProtocolKafka, ProtocolNATS} }

// IngressResults returns the result values of ruralz_ingress_messages_total in
// label order: those of DeviceResults and of EventSourceResults.
func IngressResults() []string {
	return []string{"accepted", "refused", "dropped", "done", "dead_letter", "skip"}
}

// DeviceResults returns those of IngressResults that say of a message of a device
// that an Upstream or a Policy accepted it; that it was refused, and the device knows
// that; or that it was dropped, which the device does not learn
// (docs/architecture/07-multi-protocol.md "Answers").
func DeviceResults() []string { return []string{"accepted", "refused", "dropped"} }

// EventSourceResults returns those of IngressResults that say of a message of an event
// source that it was too large to be read, so that nobody gets it; that it is done; or
// that it was poison, and became a dead letter or was skipped
// (docs/architecture/07-multi-protocol.md "How a message ends").
func EventSourceResults() []string { return []string{"dropped", "done", "dead_letter", "skip"} }

// SessionProtocols returns, in label order, the protocol values of the
// requests that last as long as their client and Upstream talk, which
// ruralz_http_session_duration_seconds measures: a response that is an
// event stream, a WebSocket session, a gRPC, gRPC-Web or Connect call whose
// messages stream, and the subscriptions of a client on a GraphQL Route. In the
// request families they follow the protocols of a connection, since a request
// counts under one or the other: a call always under grpc, a unary one too, and a
// request of a GraphQL Route under graphql, whatever its operation
// (docs/architecture/10-observability.md "Naming and label rules").
func SessionProtocols() []string { return []string{"sse", "websocket", "grpc", "graphql"} }

// Ops returns the State Store op values: those of the core gateway, of the
// Plugin host, of Token Budgets, then of the Semantic Cache.
func Ops() []string {
	return []string{"gcra", "quota", "cache_get", "script_multi", "pipeline", "cache_set", "cache_invalidate", "refund", "plugin_get", "plugin_incr", "budget", "settle", "semantic_get", "semantic_set"}
}

// WriteKinds returns the dropped-write kinds: those of the core gateway,
// the Plugin onLog increments, the Token Budget settlements, then the
// Semantic Cache stores.
func WriteKinds() []string {
	return []string{"refund", "cache_set", "cache_invalidate", "plugin_incr", "settle", "semantic_set"}
}

// Zones returns the zone values of ruralz_state_call_duration_seconds in
// label order, a closed enumeration that operator settings decide, never
// requests: the server a call went to is in the Node's RURALZ_ZONE, in
// another zone, or either zone is unknown
// (docs/architecture/11-scalability-and-distributed-state.md "State client
// and RZ-STS error codes").
func Zones() []string { return []string{"same", "cross", "unknown"} }

// BasicRefusalCauses returns the cause values of
// ruralz_auth_basic_refusals_total in label order: the auth.basic throttle
// refused an attempt before any hash because the hash queue was full or
// past its deadline, the bucket-creation cap was reached, the username's
// bucket could hold no further waiter, or the source's failure bucket was
// empty.
func BasicRefusalCauses() []string { return []string{"queue", "create", "delay", "source"} }

// CacheResults returns the result values of ruralz_cache_requests_total in
// label order, which the access log's cache field repeats: hit, miss,
// bypass, stale, stale_error, and coalesced for a miss that reused a
// concurrent miss's fetch.
func CacheResults() []string {
	return []string{"hit", "miss", "bypass", "stale", "stale_error", "coalesced"}
}

// CacheRevalidationResults returns the result values of
// ruralz_cache_revalidations_total in label order: a 304 refreshed the
// entry or a full response replaced it, the stale window ended, a 5xx or
// no response kept the entry, or
// the job changed nothing (another Node held the lease, a lease call
// failed, or the lease no longer held the job's token).
func CacheRevalidationResults() []string { return []string{"refreshed", "ended", "kept", "skipped"} }

// MirrorResults returns the result values of ruralz_upstream_mirrors_total
// in label order: a mirror leg got a response, which it discarded; was
// dropped before it was sent, past its maxInFlight, for a copy of the body
// the buffer budget or the attempt could not complete, or for a snapshot
// no longer active; or was sent and ended without a response
// (docs/architecture/09-traffic-management-and-resilience.md "Mirroring").
func MirrorResults() []string { return []string{"sent", "dropped", "failed"} }

// HedgeResults returns the result values of ruralz_upstream_hedges_total in
// label order: the leg took the answer of the hedge, or it did not, because the
// first attempt answered or neither of the two got an answer worth taking
// (docs/architecture/09-traffic-management-and-resilience.md "Hedging").
func HedgeResults() []string { return []string{"won", "lost"} }

// SessionOperationResults returns the result values of
// ruralz_graphql_session_operations_total in label order: the operation came to
// its end, the errors of its services included; it was refused before a leg of it
// began, by a bound, a check or a Policy; it failed from then on; or its client let
// go of it, or its session ended
// (docs/architecture/07-multi-protocol.md "End of an operation").
func SessionOperationResults() []string {
	return []string{"completed", "refused", "failed", "canceled"}
}

// SessionOperationTypes returns the type values of
// ruralz_graphql_session_operation_duration_seconds in label order, which are the
// types of a GraphQL operation.
func SessionOperationTypes() []string { return []string{"query", "mutation", "subscription"} }

// PluginInstanceStates returns the state values of
// ruralz_plugin_pool_instances in label order: an instance waits for a
// call, or serves one.
func PluginInstanceStates() []string { return []string{"idle", "busy"} }

// GuestLogResults returns the result values of
// ruralz_plugin_guest_logs_total in label order: a guest log line was
// written whole, written cut at the message limit, or dropped past the
// call's or the Policy's limit
// (docs/architecture/05-wasm-plugin-system.md "Default limits").
func GuestLogResults() []string { return []string{"written", "truncated", "dropped"} }

// LogSinks returns the sink values of ruralz_telemetry_logs_dropped_total
// in label order: a log record reaches stdout and the OTLP log queue
// independently, and each sink counts a record it loses once, so a record
// can count once for each (docs/architecture/10-observability.md "Process
// logs").
func LogSinks() []string { return []string{"stdout", "otlp"} }

// CacheRevalidationDropReasons returns the reason values of
// ruralz_cache_revalidation_drops_total in label order: the queue was full,
// a job waited too long in the queue, or the Node already tracked its most
// partitions queued, running or held.
func CacheRevalidationDropReasons() []string {
	return []string{"queue_full", "queue_wait", "partitions_full"}
}

// phaseLabel returns the label of a family that tells the Phases of a
// Policy apart, in the order of the Phases.
func phaseLabel() Label {
	return Label{Name: "phase", Values: []string{
		"onRequestHeaders", "onRequestBody", "onRoute", "onUpstreamRequest",
		"onUpstreamResponseHeaders", "onUpstreamResponseBody", "onResponse", "onLog", "onChunk",
	}}
}

// Help returns what the reader of the metric called name has to know that its name and its
// unit do not say: its HELP line in /metrics, and its description in OTLP. It is empty for a
// metric that needs none.
func Help(name string) string {
	if name == IngressLagMessages {
		return "Messages at the broker that no Node of the event source is done with. For Kafka each Node counts the partitions that it has, so add the Nodes up. For NATS every Node says the same number, so take the greatest."
	}
	return ""
}

// Families returns the metric families (docs/architecture/10-observability.md
// "Ruralz Gateway metrics", then "AI metrics").
func Families() []Family { return slices.Concat(gatewayFamilies(), aiFamilies()) }

// gatewayFamilies returns the families of every Route, whatever it serves.
func gatewayFamilies() []Family {
	route := Label{Name: "route"}
	up := Label{Name: "upstream"}
	pol := Label{Name: "policy"}
	lis := Label{Name: "listener"}
	proto := Label{Name: "protocol", Values: ConnectionProtocols()}
	session := Label{Name: proto.Name, Values: SessionProtocols()}
	reqProto := Label{Name: proto.Name, Values: RequestProtocols()}
	msgProto := Label{Name: proto.Name, Values: MessageProtocols()}
	version := Label{Name: "version", Values: MQTTVersions()}
	sc := Label{Name: "status_class", Values: statusClasses()}
	ph := phaseLabel()
	code := Label{Name: "code", Code: true}
	return []Family{
		{HTTPRequestsTotal, Counter, BoundsNone, "{requests}", []Label{route, sc}, ClassRoute, true},
		{HTTPListenerRequestsTotal, Counter, BoundsNone, "{requests}", []Label{lis, reqProto, sc, {Name: "origin", Values: []string{"upstream", "node", "dependency"}}}, ClassListener, true},
		{HTTPNodeResponsesTotal, Counter, BoundsNone, "{responses}", []Label{code}, ClassListener, false},
		{HTTPRequestDurationSeconds, Histogram, BoundsRequest, "s", []Label{route}, ClassRoute, true},
		{HTTPSessionDurationSeconds, Histogram, BoundsControl, "s", []Label{lis, session}, ClassListener, false},
		{HTTPGatewayDurationSeconds, Histogram, BoundsFast, "s", []Label{lis}, ClassListener, true},
		{HTTPGatewayDurationSkippedTotal, Counter, BoundsNone, "{requests}", []Label{{Name: "reason", Values: []string{"clock_anomaly"}}}, ClassListener, false},
		{HTTPRequestBodyBytes, Histogram, BoundsBytes, "By", []Label{lis}, ClassListener, true},
		{HTTPResponseBodyBytes, Histogram, BoundsBytes, "By", []Label{lis}, ClassListener, true},
		{HTTPActiveRequests, Gauge, BoundsNone, "{requests}", []Label{lis}, ClassListener, true},
		{ListenerOpenConnections, Gauge, BoundsNone, "{connections}", []Label{lis, proto}, ClassListener, false},
		{ListenerConnectionsTotal, Counter, BoundsNone, "{connections}", []Label{lis, proto, {Name: "result", Values: []string{"accepted", "tls_failure", "refused"}}}, ClassListener, false},
		{ListenerTLSHandshakeDurationSeconds, Histogram, BoundsRequest, "s", []Label{lis}, ClassListener, false},
		{MQTTConnections, Gauge, BoundsNone, "{connections}", []Label{lis, version}, ClassListener, false},
		{MQTTConnectsTotal, Counter, BoundsNone, "{connects}", []Label{lis, version, {Name: "result", Values: MQTTConnectResults()}}, ClassListener, false},
		{MQTTDisconnectsTotal, Counter, BoundsNone, "{disconnects}", []Label{lis, {Name: "reason", Values: MQTTDisconnectReasons()}}, ClassListener, false},
		{FilterDurationSeconds, Histogram, BoundsFast, "s", []Label{pol, ph}, ClassPolicy, true},
		{FilterShortCircuitsTotal, Counter, BoundsNone, "{responses}", []Label{pol, ph, sc}, ClassPolicy, true},
		{FilterFailuresTotal, Counter, BoundsNone, "{failures}", []Label{pol, ph, {Name: "mode", Values: []string{"open", "closed"}}}, ClassPolicy, false},
		{AuthDecisionsTotal, Counter, BoundsNone, "{decisions}", []Label{pol, {Name: "result", Values: []string{"allow", "deny"}}, code}, ClassPolicy, true},
		{AuthJWKSAgeSeconds, Gauge, BoundsNone, "s", []Label{pol}, ClassPolicy, false},
		{AuthUpstreamTokenAgeSeconds, Gauge, BoundsNone, "s", []Label{pol}, ClassPolicy, false},
		{AuthUpstreamRefreshFailuresTotal, Counter, BoundsNone, "{failures}", []Label{pol}, ClassPolicy, false},
		{AuthBasicRefusalsTotal, Counter, BoundsNone, "{refusals}", []Label{{Name: "cause", Values: BasicRefusalCauses()}}, ClassListener, false},
		{SecurityCleartextHops, Gauge, BoundsNone, "{hops}", []Label{{Name: "hop", Values: HopNames()}}, ClassListener, false},
		{RateLimitDecisionsTotal, Counter, BoundsNone, "{decisions}", []Label{pol, {Name: "result", Values: []string{"allow", "deny_local", "deny_global", "fail_open", "fail_closed", "allow_local"}}}, ClassPolicy, true},
		{RateLimitBucketEvictionsTotal, Counter, BoundsNone, "{entries}", []Label{pol, {Name: "segment", Values: []string{"main", "local_only"}}}, ClassPolicy, false},
		{QuotaDecisionsTotal, Counter, BoundsNone, "{decisions}", []Label{pol, {Name: "result", Values: []string{"allow", "deny", "no_quota", "fail_open", "fail_closed"}}}, ClassPolicy, true},
		{CacheRequestsTotal, Counter, BoundsNone, "{requests}", []Label{route, {Name: "result", Values: CacheResults()}}, ClassRoute, false},
		{CacheStoreSkippedTotal, Counter, BoundsNone, "{stores}", []Label{pol, {Name: "reason", Values: []string{"size_limit", "buffer_budget", "memory"}}}, ClassPolicy, false},
		{CacheRevalidationsTotal, Counter, BoundsNone, "{revalidations}", []Label{route, {Name: "result", Values: CacheRevalidationResults()}}, ClassRoute, false},
		{CacheRevalidationDropsTotal, Counter, BoundsNone, "{revalidations}", []Label{{Name: "reason", Values: CacheRevalidationDropReasons()}}, ClassListener, false},
		{UpstreamAttemptsTotal, Counter, BoundsNone, "{attempts}", []Label{up, sc, {Name: "error", Values: []string{"none", "connect", "timeout", "reset", "tls", "refused"}}}, ClassUpstream, true},
		{UpstreamAttemptDurationSeconds, Histogram, BoundsRequest, "s", []Label{up}, ClassUpstream, true},
		{UpstreamRetriesTotal, Counter, BoundsNone, "{retries}", []Label{up}, ClassUpstream, false},
		{UpstreamRetryBudgetExhaustedTotal, Counter, BoundsNone, "{retries}", []Label{up}, ClassUpstream, false},
		{UpstreamHedgesTotal, Counter, BoundsNone, "{hedges}", []Label{up, {Name: "result", Values: HedgeResults()}}, ClassUpstream, false},
		{UpstreamBreakerStateInfo, Gauge, BoundsNone, "1", []Label{up, {Name: "state", Values: []string{"closed", "open", "half_open"}}}, ClassUpstream, false},
		{UpstreamEjectionsTotal, Counter, BoundsNone, "{ejections}", []Label{up, {Name: "reason", Values: []string{"passive", "active"}}}, ClassUpstream, false},
		{UpstreamHealthyEndpoints, Gauge, BoundsNone, "{endpoints}", []Label{up}, ClassUpstream, false},
		{UpstreamProbesSkippedTotal, Counter, BoundsNone, "{probes}", []Label{up}, ClassUpstream, false},
		{UpstreamDegradedInfo, Gauge, BoundsNone, "1", []Label{up, {Name: "reason", Values: []string{"panic", "discovery_stale", "balancer_budget", "broker_unreachable"}}}, ClassUpstream, false},
		{UpstreamCELErrorsTotal, Counter, BoundsNone, "{errors}", []Label{up, {Name: "field", Values: []string{"hashKey", "retryOn", "failureWhen", "when", "topicExpression", "key", "headers", "messageId"}}}, ClassUpstream, false},
		{UpstreamPoolConnections, Gauge, BoundsNone, "{connections}", []Label{up, {Name: "state", Values: []string{"idle", "active"}}}, ClassUpstream, false},
		{UpstreamUnconfirmedMessages, Gauge, BoundsNone, "{messages}", []Label{up}, ClassUpstream, false},
		{UpstreamSignInAgeSeconds, Gauge, BoundsNone, "s", []Label{up}, ClassUpstream, false},
		{UpstreamRefreshFailuresTotal, Counter, BoundsNone, "{failures}", []Label{up, {Name: "reason", Values: RefreshFailureReasons()}}, ClassUpstream, false},
		{UpstreamMirrorsTotal, Counter, BoundsNone, "{mirrors}", []Label{route, up, {Name: "result", Values: MirrorResults()}}, ClassRoute, false},
		{StateCallDurationSeconds, Histogram, BoundsFast, "s", []Label{{Name: "op", Values: Ops()}, {Name: "zone", Values: Zones()}}, ClassListener, true},
		{StateCallsTotal, Counter, BoundsNone, "{calls}", []Label{{Name: "op", Values: Ops()}, {Name: "result", Values: []string{"ok", "error", "timeout", "skipped"}}}, ClassListener, true},
		{StateOpsTotal, Counter, BoundsNone, "{operations}", []Label{{Name: "kind", Values: Ops()}}, ClassListener, true},
		{StateWritesDroppedTotal, Counter, BoundsNone, "{writes}", []Label{{Name: "kind", Values: WriteKinds()}}, ClassListener, false},
		{StateWriteQueueItems, Gauge, BoundsNone, "{items}", nil, ClassListener, false},
		{StateInflightCalls, Gauge, BoundsNone, "{calls}", nil, ClassListener, false},
		{PluginCallDurationSeconds, Histogram, BoundsFast, "s", []Label{pol, ph}, ClassPolicy, false},
		{PluginCallOverheadSeconds, Histogram, BoundsFast, "s", []Label{pol, ph}, ClassPolicy, false},
		{PluginPoolWaitSeconds, Histogram, BoundsFast, "s", []Label{pol}, ClassPolicy, false},
		{PluginFailuresTotal, Counter, BoundsNone, "{failures}", []Label{pol, code}, ClassPolicy, false},
		{PluginPoolInstances, Gauge, BoundsNone, "{instances}", []Label{pol, {Name: "state", Values: PluginInstanceStates()}}, ClassPolicy, false},
		{PluginMemoryReservedBytes, Gauge, BoundsNone, "By", []Label{{Name: "plugin"}}, ClassPlugin, false},
		{PluginGuestEventsTotal, Counter, BoundsNone, "{events}", []Label{pol, {Name: "name"}}, ClassPolicy, false},
		{PluginGuestLogsTotal, Counter, BoundsNone, "{lines}", []Label{pol, {Name: "result", Values: GuestLogResults()}}, ClassPolicy, false},
		{SSEBufferedTotal, Counter, BoundsNone, "{responses}", []Label{route}, ClassRoute, false},
		{GraphQLSessionOperationsTotal, Counter, BoundsNone, "{operations}", []Label{route, {Name: "result", Values: SessionOperationResults()}}, ClassRoute, false},
		{GraphQLSessionOperationSeconds, Histogram, BoundsControl, "s", []Label{route, {Name: "type", Values: SessionOperationTypes()}}, ClassRoute, false},
		{IngressMessagesTotal, Counter, BoundsNone, "{messages}", []Label{lis, msgProto, {Name: "result", Values: IngressResults()}}, ClassListener, false},
		{IngressLagMessages, Gauge, BoundsNone, "{messages}", []Label{lis, {Name: proto.Name, Values: LagProtocols()}}, ClassListener, false},
		{IngressHoldsTotal, Counter, BoundsNone, "{holds}", []Label{lis, msgProto}, ClassListener, false},
		{IngressHeldMessages, Gauge, BoundsNone, "{messages}", []Label{lis, msgProto}, ClassListener, false},
		{IngressPausedPartitions, Gauge, BoundsNone, "{partitions}", []Label{lis, msgProto}, ClassListener, false},
		{IngressHoldExpiriesTotal, Counter, BoundsNone, "{holds}", []Label{lis, {Name: proto.Name, Values: []string{ProtocolNATS}}}, ClassListener, false},
		{ConfigRevisionInfo, Gauge, BoundsNone, "1", []Label{{Name: "revision"}, {Name: "role", Values: []string{"active", "lkg"}}}, ClassListener, false},
		{ConfigActivationsTotal, Counter, BoundsNone, "{activations}", []Label{{Name: "result", Values: []string{"activated", "rejected"}}, code}, ClassListener, false},
		{ConfigActivationDurationSeconds, Histogram, BoundsControl, "s", []Label{{Name: "stage", Values: []string{"verify", "plugin_compile", "compile", "swap", "total"}}, {Name: "size_class", Values: []string{"le1000", "le10000", "gt10000"}}}, ClassListener, false},
		{ConfigRetiredSnapshots, Gauge, BoundsNone, "{snapshots}", nil, ClassListener, false},
		{ConfigEngineMemoryBytes, Gauge, BoundsNone, "By", nil, ClassListener, false},
		{ConfigEngineEntities, Gauge, BoundsNone, "{entities}", nil, ClassListener, false},
		{SnapshotRetirementEndedTotal, Counter, BoundsNone, "{requests}", nil, ClassListener, false},
		{ConfigSecretRotationFailuresTotal, Counter, BoundsNone, "{failures}", []Label{{Name: "provider", Values: []string{"env", "file", "kubernetes", "vault"}}}, ClassListener, false},
		{NodeDegradedInfo, Gauge, BoundsNone, "1", []Label{{Name: "reason", Values: ReasonNames()}}, ClassListener, false},
		{NodeBufferedBytes, Gauge, BoundsNone, "By", nil, ClassListener, false},
		{NodeRevocationMarkAgeSeconds, Gauge, BoundsNone, "s", nil, ClassListener, false},
		{NodeDetachedSeconds, Gauge, BoundsNone, "s", nil, ClassListener, false},
		{NodeControlStreamReconnectsTotal, Counter, BoundsNone, "{reconnects}", []Label{{Name: "result", Values: []string{"success", "failure"}}}, ClassListener, false},
		{RuntimeGoroutines, Gauge, BoundsNone, "{goroutines}", nil, ClassListener, false},
		{RuntimeHeapBytes, Gauge, BoundsNone, "By", nil, ClassListener, false},
		{RuntimeGCCyclesTotal, Counter, BoundsNone, "{cycles}", nil, ClassListener, false},
		{RuntimeGCCPUSecondsTotal, Counter, BoundsNone, "s", nil, ClassListener, false},
		{RuntimeAllocationsTotal, Counter, BoundsNone, "{objects}", nil, ClassListener, false},
		{TelemetrySpansTotal, Counter, BoundsNone, "{spans}", nil, ClassListener, false},
		{TelemetrySpansDroppedTotal, Counter, BoundsNone, "{spans}", []Label{{Name: "reason", Values: []string{"queue_full", "export_error"}}}, ClassListener, false},
		{TelemetryTracesUnsampledTotal, Counter, BoundsNone, "{traces}", []Label{{Name: "reason", Values: []string{"rate_cap_root", "rate_cap_parent"}}}, ClassListener, false},
		{TelemetryLogsTotal, Counter, BoundsNone, "{records}", []Label{{Name: "stream", Values: []string{"access", "process"}}}, ClassListener, false},
		{TelemetryLogsDroppedTotal, Counter, BoundsNone, "{records}", []Label{{Name: "stream", Values: []string{"access", "process"}}, {Name: "sink", Values: LogSinks()}, {Name: "reason", Values: []string{"queue_full", "export_error"}}}, ClassListener, false},
		{TelemetryAccessLogCELErrorsTotal, Counter, BoundsNone, "{errors}", nil, ClassListener, false},
		{TelemetryFoldedLabelSets, Gauge, BoundsNone, "{label_sets}", []Label{{Name: "instrument"}}, ClassListener, false},
		{TelemetrySeries, Gauge, BoundsNone, "{series}", []Label{{Name: "state", Values: []string{"live", "retiring"}}}, ClassListener, false},
		{TapEventsDroppedTotal, Counter, BoundsNone, "{events}", nil, ClassListener, false},
	}
}

// Ruralz Control metric families (docs/architecture/10-observability.md
// "Control plane observability"): the replica series ruralz-control
// exports. Code uses these constants, never literals.
const (
	ControlLeaderInfo                = "ruralz_control_leader_info"
	ControlLeaderContactAgeSeconds   = "ruralz_control_leader_contact_age_seconds"
	ControlRaftCommitDurationSeconds = "ruralz_control_raft_commit_duration_seconds"
	ControlConfigReloadsTotal        = "ruralz_control_config_reloads_total"
	ControlConfigInfo                = "ruralz_control_config_info"
	ControlAPIRequestsTotal          = "ruralz_control_api_requests_total"
	ControlAuthFailuresTotal         = "ruralz_control_auth_failures_total"
	ControlAuditEventsTotal          = "ruralz_control_audit_events_total"
	ControlAuditExportLagEntries     = "ruralz_control_audit_export_lag_entries"
	ControlRetiredInfo               = "ruralz_control_retired_info"
	ControlRelayRequestsTotal        = "ruralz_control_relay_requests_total"
	ControlRelayFetchesTotal         = "ruralz_control_relay_fetches_total"
	ControlRelayCacheBytes           = "ruralz_control_relay_cache_bytes"
	ControlRevocationEntries         = "ruralz_control_revocation_entries"
	ControlRevokedKeysServed         = "ruralz_control_revoked_keys_served"
	// The connections to the ports of a replica.
	ControlConnections             = "ruralz_control_connections"
	ControlConnectionsRefusedTotal = "ruralz_control_connections_refused_total"
	// The conversion webhook.
	ControlCRDConversionsTotal          = "ruralz_control_crd_conversions_total"
	ControlCRDConversionDurationSeconds = "ruralz_control_crd_conversion_duration_seconds"
	// GitOps and Rollouts.
	ControlBuildFailuresTotal     = "ruralz_control_build_failures_total"
	ControlGitFetchesTotal        = "ruralz_control_git_fetches_total"
	ControlGitDivergenceSeconds   = "ruralz_control_git_divergence_seconds"
	ControlRolloutsTotal          = "ruralz_control_rollouts_total"
	ControlRolloutStateInfo       = "ruralz_control_rollout_state_info"
	ControlRolloutDurationSeconds = "ruralz_control_rollout_duration_seconds"
	ControlDriftNodes             = "ruralz_control_drift_nodes"
	ControlQuarantinedNodes       = "ruralz_control_quarantined_nodes"
	ControlClusterNodes           = "ruralz_control_cluster_nodes"
	ControlSchemaSkewNodes        = "ruralz_control_schema_skew_nodes"
	// The Control Stream.
	ControlNacksTotal                      = "ruralz_control_nacks_total"
	ControlEnrollmentsTotal                = "ruralz_control_enrollments_total"
	ControlConnectedNodes                  = "ruralz_control_connected_nodes"
	ControlStreamReconnectsTotal           = "ruralz_control_stream_reconnects_total"
	ControlHeartbeatAggregatesDroppedTotal = "ruralz_control_heartbeat_aggregates_dropped_total"
	// The feed of the regional relays.
	ControlFeedRelays       = "ruralz_control_feed_relays"
	ControlFeedStatesTotal  = "ruralz_control_feed_states_total"
	ControlFeedSilentRelays = "ruralz_control_feed_silent_relays"
	ControlFeedDroppedTotal = "ruralz_control_feed_dropped_total"
)

// The kind values of ruralz_control_feed_dropped_total
// (docs/architecture/04-control-plane-and-gitops.md "What the leader takes from a
// relay").
const (
	// FeedDropEnroll is an Enroll request, and FeedDropRenew a renewal, that the
	// leader refused for the relay that passed it on.
	FeedDropEnroll = "enroll"
	FeedDropRenew  = "renew"
	// FeedDropReport is the status, the heartbeat or an event of a Node.
	FeedDropReport = "report"
	// FeedDropAck is what was to show that a Node acknowledged its revocations and
	// does not.
	FeedDropAck = "ack"
)

// FeedDropKinds returns the kind values of ruralz_control_feed_dropped_total in
// label order.
func FeedDropKinds() []string {
	return []string{FeedDropAck, FeedDropEnroll, FeedDropRenew, FeedDropReport}
}

// FeedStateReasons returns the reason values of ruralz_control_feed_states_total in
// label order: why a regional relay took the whole state of its Clusters and not
// the changes alone. It had none yet; the storeEpoch is another one; it may see
// something else than before; the replica does not know the changes any more; or the
// deployment lost a part of the history that the relay had
// (docs/architecture/04-control-plane-and-gitops.md "Relay feed").
func FeedStateReasons() []string {
	return []string{"start", "epoch", "sight", "forgotten", "lost"}
}

// ControlPorts returns the port values of ruralz_control_connections in
// label order, the ports of a replica of Ruralz Control
// (docs/_meta/foundation-pack.md section 2).
func ControlPorts() []string { return []string{"8090", "8091", "8092", "8093", "9902"} }

// ControlCeilingPorts returns the port values of
// ruralz_control_connections_refused_total in label order, the ports that
// close a connection over their ceiling: 8093 leaves it waiting
// (docs/architecture/04-control-plane-and-gitops.md "Port limits").
func ControlCeilingPorts() []string { return []string{"8090", "8091", "8092", "9902"} }

// RelayKinds returns the kind values of the ruralz_control_relay_*
// counters in label order: the objects the Plugin pull relay serves and
// fetches (docs/architecture/04-control-plane-and-gitops.md "Plugin pull
// relay").
func RelayKinds() []string { return []string{"manifest", "blob", "referrers"} }

// RelayRequestResults returns the result values of
// ruralz_control_relay_requests_total in label order: the object was sent;
// the Node, the name or the digest was refused; or the relay could not get
// the object.
func RelayRequestResults() []string { return []string{"served", "refused", "failed"} }

// RelayFetchResults returns the result values of
// ruralz_control_relay_fetches_total in label order: the registry sent the
// object; holds none; refused the relay's credentials or is not in the
// allowlist; could not answer; or sent content that is not what its digest
// names or is past its limit.
func RelayFetchResults() []string {
	return []string{"fetched", "not_found", "denied", "unavailable", "invalid"}
}

// CRDConversionResults returns the result values of
// ruralz_control_crd_conversions_total in label order: the Kubernetes API
// server got every object of its request converted; it asked for what the
// release does not convert, or in a way that cannot be read; it was told to
// come back, since the bounds of all requests left no room for this one; or
// Ruralz Control failed.
func CRDConversionResults() []string { return []string{"converted", "refused", "busy", "failed"} }

// RolloutStates returns the state values of
// ruralz_control_rollout_state_info in label order, the Rollout states of
// foundation pack section 8.3. The last three are the states a Rollout
// ends in, which ruralz_control_rollouts_total counts.
func RolloutStates() []string {
	return []string{"pending", "canary", "progressing", "paused", "complete", "rolled-back", "failed"}
}

// rolloutEndStates returns the states of RolloutStates a Rollout ends in.
func rolloutEndStates() []string { return RolloutStates()[4:] }

// RolloutStrategies returns the strategy values of
// ruralz_control_rollout_duration_seconds in label order, those of
// Cluster.spec.rollout.strategy.
func RolloutStrategies() []string { return []string{"all-at-once", "canary"} }

// RolloutSizeClasses returns the size_class values of
// ruralz_control_rollout_duration_seconds in label order: a Rollout to at
// most 100 Nodes, to at most 1,000 and to more.
func RolloutSizeClasses() []string { return []string{"le100", "le1000", "gt1000"} }

// NackKinds returns the kind values of ruralz_control_nacks_total in label
// order: a NACK that reproduces from its Revision, and one that is retried.
func NackKinds() []string { return []string{"deterministic", "transient"} }

// DriftKinds returns the kind values of ruralz_control_drift_nodes in label
// order (docs/architecture/04-control-plane-and-gitops.md "Drift
// detection").
func DriftKinds() []string { return []string{"laggard", "lkg", "tampering"} }

// EnrollmentResults returns the result values of
// ruralz_control_enrollments_total in label order: a certificate was
// issued, an Enrollment was rejected, and a Node's identity was revoked.
func EnrollmentResults() []string { return []string{"issued", "rejected", "revoked"} }

// StreamAdmissions returns the result values of
// ruralz_control_stream_reconnects_total in label order: a Control Stream
// was accepted, or shed with a time to come back.
func StreamAdmissions() []string { return []string{"accepted", "shed"} }

// ControlOperations returns the operation registry of the REST API
// (docs/architecture/04-control-plane-and-gitops.md "API summary"), the
// values of ruralz_control_api_requests_total{operation}: one name per
// operation, <resource>.<verb>, and _unmatched for a request no operation
// matches.
func ControlOperations() []string {
	return []string{
		"_unmatched", "openapi.get", "session.create", "session.delete",
		"access.get", "access.users.create", "access.users.delete", "access.enroll", "access.bindings.create", "access.bindings.delete",
		"access.tokens.create", "access.tokens.delete", "audit.list", "audit.verify", "audit.export",
		"nodes.list", "nodes.get", "nodes.revoke", "enrollment-tokens.create",
		"replicas.list", "replicas.create", "replicas.delete", "replicas.allow", "replicas.transfer", "control-store.get", "control-store.finalize", "control-store.confirm",
		"backup.list", "backup.create", "backup.revocation-list",
		"trust.get", "trust.rotate", "trust.anchor-sets.create", "trust.root-links.create",
		"session.get", "replicas.health",
		"revocations.list", "revocations.get", "revocations.create", "revocations.delete",
		"access.signing-keys.create", "access.signing-keys.delete",
		"environments.list", "environments.get", "clusters.list", "clusters.get",
		"revisions.list", "revisions.get", "revisions.content", "revisions.diff", "revisions.resources.list", "revisions.resources.get",
		"promotions.list", "promotions.get", "promotions.approve", "promotions.reject", "promotions.retry",
		"rollouts.list", "rollouts.get", "rollouts.start", "rollouts.pause", "rollouts.resume", "rollouts.rollback", "rollouts.approve", "rollouts.reject",
		"drift.list", "drift.act",
		"revisions.push", "changes.files", "changes.file", "changes.validate", "changes.create", "hooks.git", "sources.list",
	}
}

// ControlAuditActions returns the action registry, the audit events of
// docs/architecture/08-security-and-identity.md "Compliance", the values
// of ruralz_control_audit_events_total{action}.
func ControlAuditActions() []string {
	return []string{
		"session.created", "token.created", "session.failed", "session.revoked", "user.changed", "rbac.binding.changed",
		"source.changed", "crd.changed", "revision.recorded", "revision.pushed", "revision.rejected", "revision.tombstoned",
		"writeback.submitted", "rollout.changed", "node.token.issued", "node.enrolled", "node.revoked", "node.quarantined",
		"node.redelivered", "definition.changed", "credential.revoked", "control.confirmed",
		"trust-policy.changed", "signature.failed", "control.backup.created", "control.restored", "control.config.applied",
		"control.ca.created", "control.join-token.issued", "control.replica.joined", "control.replica.changed", "control.replica.removed",
		"control.leadership.transferred", "control.finalized", "sso.config.changed",
	}
}

// ControlLeaderFamilies returns the leader series (L) of ControlFamilies:
// only the leader exports them, each term anew.
func ControlLeaderFamilies() []string {
	return []string{
		ControlAuditEventsTotal, ControlAuditExportLagEntries, ControlBuildFailuresTotal, ControlGitDivergenceSeconds,
		ControlGitFetchesTotal,
		ControlRolloutsTotal, ControlRolloutStateInfo, ControlRolloutDurationSeconds, ControlDriftNodes,
		ControlQuarantinedNodes, ControlClusterNodes, ControlSchemaSkewNodes, ControlNacksTotal, ControlEnrollmentsTotal,
		ControlRevocationEntries, ControlRevokedKeysServed, ControlFeedSilentRelays, ControlFeedDroppedTotal,
	}
}

// ControlFamilies returns the families only ruralz-control exports, beside
// ProcessFamilies.
func ControlFamilies() []Family {
	cluster := Label{Name: "cluster"}
	code := Label{Name: "code", Code: true}
	return []Family{
		{ControlLeaderInfo, Gauge, BoundsNone, "1", nil, ClassListener, false},
		{ControlLeaderContactAgeSeconds, Gauge, BoundsNone, "s", nil, ClassListener, false},
		{ControlRaftCommitDurationSeconds, Histogram, BoundsRequest, "s", nil, ClassListener, false},
		{ControlConfigReloadsTotal, Counter, BoundsNone, "{reloads}", []Label{{Name: "result", Values: []string{"applied", "refused"}}}, ClassListener, false},
		{ControlConfigInfo, Gauge, BoundsNone, "1", []Label{{Name: "digest"}}, ClassListener, false},
		{ControlAPIRequestsTotal, Counter, BoundsNone, "{requests}", []Label{{Name: "operation", Values: ControlOperations()}, {Name: "status_class", Values: statusClasses()}}, ClassListener, false},
		{ControlAuthFailuresTotal, Counter, BoundsNone, "{events}", nil, ClassListener, false},
		{ControlAuditEventsTotal, Counter, BoundsNone, "{events}", []Label{{Name: "action", Values: ControlAuditActions()}, {Name: "result", Values: []string{"success", "failure"}}}, ClassListener, false},
		{ControlAuditExportLagEntries, Gauge, BoundsNone, "{entries}", nil, ClassListener, false},
		{ControlRetiredInfo, Gauge, BoundsNone, "1", nil, ClassListener, false},
		{ControlConnections, Gauge, BoundsNone, "{connections}", []Label{{Name: "port", Values: ControlPorts()}}, ClassListener, false},
		{ControlConnectionsRefusedTotal, Counter, BoundsNone, "{connections}", []Label{{Name: "port", Values: ControlCeilingPorts()}}, ClassListener, false},
		{ControlRelayRequestsTotal, Counter, BoundsNone, "{requests}", []Label{{Name: "kind", Values: RelayKinds()}, {Name: "result", Values: RelayRequestResults()}}, ClassListener, false},
		{ControlRelayFetchesTotal, Counter, BoundsNone, "{fetches}", []Label{{Name: "kind", Values: RelayKinds()}, {Name: "result", Values: RelayFetchResults()}}, ClassListener, false},
		{ControlRelayCacheBytes, Gauge, BoundsNone, "By", nil, ClassListener, false},
		{ControlCRDConversionsTotal, Counter, BoundsNone, "{conversions}", []Label{{Name: "result", Values: CRDConversionResults()}}, ClassListener, false},
		{ControlCRDConversionDurationSeconds, Histogram, BoundsRequest, "s", nil, ClassListener, false},
		{ControlBuildFailuresTotal, Counter, BoundsNone, "{failures}", []Label{{Name: "environment"}, code}, ClassNamed, false},
		{ControlGitFetchesTotal, Counter, BoundsNone, "{fetches}", []Label{{Name: "result", Values: []string{"success", "failure"}}}, ClassListener, false},
		{ControlGitDivergenceSeconds, Gauge, BoundsNone, "s", []Label{cluster}, ClassNamed, false},
		{ControlRolloutsTotal, Counter, BoundsNone, "{rollouts}", []Label{cluster, {Name: "state", Values: rolloutEndStates()}}, ClassNamed, false},
		{ControlRolloutStateInfo, Gauge, BoundsNone, "1", []Label{cluster, {Name: "state", Values: RolloutStates()}}, ClassNamed, false},
		{ControlRolloutDurationSeconds, Histogram, BoundsControl, "s", []Label{cluster, {Name: "strategy", Values: RolloutStrategies()}, {Name: "size_class", Values: RolloutSizeClasses()}}, ClassNamed, false},
		{ControlDriftNodes, Gauge, BoundsNone, "{nodes}", []Label{cluster, {Name: "kind", Values: DriftKinds()}}, ClassNamed, false},
		{ControlQuarantinedNodes, Gauge, BoundsNone, "{nodes}", []Label{cluster}, ClassNamed, false},
		{ControlClusterNodes, Gauge, BoundsNone, "{nodes}", []Label{cluster}, ClassNamed, false},
		{ControlSchemaSkewNodes, Gauge, BoundsNone, "{nodes}", []Label{cluster}, ClassNamed, false},
		{ControlNacksTotal, Counter, BoundsNone, "{nacks}", []Label{cluster, {Name: "kind", Values: NackKinds()}, code}, ClassNamed, false},
		{ControlEnrollmentsTotal, Counter, BoundsNone, "{enrollments}", []Label{{Name: "result", Values: EnrollmentResults()}}, ClassListener, false},
		{ControlConnectedNodes, Gauge, BoundsNone, "{nodes}", []Label{cluster}, ClassNamed, false},
		{ControlStreamReconnectsTotal, Counter, BoundsNone, "{reconnects}", []Label{{Name: "result", Values: StreamAdmissions()}}, ClassListener, false},
		{ControlHeartbeatAggregatesDroppedTotal, Counter, BoundsNone, "{aggregates}", nil, ClassListener, false},
		{ControlFeedRelays, Gauge, BoundsNone, "{relays}", nil, ClassListener, false},
		{ControlFeedStatesTotal, Counter, BoundsNone, "{states}", []Label{{Name: "reason", Values: FeedStateReasons()}}, ClassListener, false},
		{ControlFeedSilentRelays, Gauge, BoundsNone, "{relays}", nil, ClassListener, false},
		{ControlFeedDroppedTotal, Counter, BoundsNone, "{messages}", []Label{{Name: "kind", Values: FeedDropKinds()}}, ClassListener, false},
		{ControlRevocationEntries, Gauge, BoundsNone, "{entries}", nil, ClassListener, false},
		{ControlRevokedKeysServed, Gauge, BoundsNone, "{keys}", nil, ClassListener, false},
	}
}

// ControlFamiliesOf returns the families of ControlFamilies that one process of
// Ruralz Control has, in catalog order: a replica all but what only a regional relay
// counts, and a relay all but the replica series of what it does not do. Those of the
// leader it has like a follower, which exports none of them. A series at 0 of what a
// process does not do would read as an outage, as that of ruralz_control_leader_info
// does (docs/architecture/10-observability.md "Control plane observability").
func ControlFamiliesOf(relay bool) []Family {
	without := []string{ControlFeedStatesTotal}
	if relay {
		without = []string{
			ControlLeaderInfo, ControlRaftCommitDurationSeconds, ControlAPIRequestsTotal, ControlAuthFailuresTotal,
			ControlCRDConversionsTotal, ControlCRDConversionDurationSeconds, ControlFeedRelays,
		}
	}
	return slices.DeleteFunc(ControlFamilies(), func(f Family) bool { return slices.Contains(without, f.Name) })
}

// processFamilyNames are the families of Families that both binaries
// export: the Go runtime's and the telemetry pipeline's own, without the
// access log's, which only a Node writes.
func processFamilyNames() []string {
	return []string{
		RuntimeGoroutines, RuntimeHeapBytes, RuntimeGCCyclesTotal, RuntimeGCCPUSecondsTotal, RuntimeAllocationsTotal,
		TelemetrySpansTotal, TelemetrySpansDroppedTotal, TelemetryTracesUnsampledTotal, TelemetryLogsTotal, TelemetryLogsDroppedTotal,
		TelemetryFoldedLabelSets, TelemetrySeries,
	}
}

// ProcessFamilies returns the families of Families that ruralz-control
// exports too, in catalog order.
func ProcessFamilies() []Family {
	names := processFamilyNames()
	var out []Family
	for _, f := range Families() {
		if slices.Contains(names, f.Name) {
			out = append(out, f)
		}
	}
	return out
}

// Lookup returns the family named name, of Ruralz Gateway or Ruralz
// Control.
func Lookup(name string) (Family, bool) {
	fs := append(Families(), ControlFamilies()...)
	i := slices.IndexFunc(fs, func(f Family) bool { return f.Name == name })
	if i < 0 {
		return Family{}, false
	}
	return fs[i], true
}

// Reason is a ruralz_node_degraded_info reason.
type Reason uint8

// Degraded reasons of docs/architecture/10-observability.md "Degraded
// states", all exported at 0 from process start.
const (
	ReasonLKGBoot Reason = iota + 1
	ReasonLKGWriteFailed
	ReasonStateStoreMemoryFallback
	ReasonStateStoreUnauthenticated
	ReasonStateStoreBreakerOpen
	ReasonStateStoreEvictionPolicy
	ReasonSemanticCacheUnsupported
	ReasonUpstreamPanic
	ReasonDiscoveryStale
	ReasonBalancerBudget
	ReasonProbesSkipped
	ReasonHeaderLimitCapped
	ReasonSnapshotEndingOverdue
	ReasonSecretRotationFailed
	ReasonJWKSStale
	ReasonCleartextHop
	ReasonTelemetryExportFailing
	ReasonCRLStale
	ReasonCacheRevalidationSaturated
	ReasonGeoIPDatabaseStale
	// Plugin host reasons (docs/architecture/05-wasm-plugin-system.md).
	ReasonPluginPoolDegraded
	ReasonPluginParkedBoundLow
	ReasonPluginMemlimit
	ReasonPluginCompilerMissing
	// Artifact signing reasons (docs/adr/0017-artifact-signing.md).
	ReasonRevisionSignatureOff
	ReasonPluginSignatureOff
	ReasonOCISequenceMarkInvalid
	// Revocation reasons (docs/architecture/08-security-and-identity.md
	// "Revocation").
	ReasonRevocationSequenceGap
	ReasonRevocationWriteFailed
	ReasonRevocationFileStale
	// Control mode reasons (docs/architecture/04-control-plane-and-gitops.md
	// "Behavior during a Ruralz Control outage"; foundation pack section 8.8).
	ReasonDetached
	ReasonStateStoreMemoryMultiNode
	ReasonNodeCountUnknown
	// ReasonBrokerUnreachable is raised for the Upstream of a message broker
	// (docs/architecture/07-multi-protocol.md "Connections to brokers").
	ReasonBrokerUnreachable
	// ReasonEventSourceDown is raised for an event source that takes no messages
	// (docs/architecture/07-multi-protocol.md "Limits of an event source").
	ReasonEventSourceDown
	NumReasons
)

// String returns the label value.
func (r Reason) String() string {
	if r == 0 || r >= NumReasons {
		return ""
	}
	return ReasonNames()[r-1]
}

// ReasonNames returns the label values in Reason order.
func ReasonNames() []string {
	return []string{
		"lkg_boot", "lkg_write_failed", "state_store_memory_fallback", "state_store_unauthenticated",
		"state_store_breaker_open", "state_store_eviction_policy", "semantic_cache_unsupported",
		"upstream_panic", "discovery_stale", "balancer_budget", "probes_skipped", "header_limit_capped",
		"snapshot_ending_overdue",
		"secret_rotation_failed", "jwks_stale", "cleartext_hop", "telemetry_export_failing", "crl_stale",
		"cache_revalidation_saturated", "geoip_database_stale", "plugin_pool_degraded",
		"plugin_parked_bound_low", "plugin_memlimit", "plugin_compiler_missing", "revision_signature_off",
		"plugin_signature_off", "oci_sequence_mark_invalid", "revocation_sequence_gap", "revocation_write_failed",
		"revocation_file_stale", "detached", "state_store_memory_multi_node", "node_count_unknown",
		"broker_unreachable", "event_source_down",
	}
}

// Hop is a cleartext hop kind.
type Hop uint8

// Hops.
const (
	HopClient Hop = iota
	HopUpstream
	HopStateStore
	HopTelemetry
	HopAdmin
	NumHops
)

// HopNames returns the label values in Hop order.
func HopNames() []string { return []string{"client", "upstream", "state_store", "telemetry", "admin"} }

// String returns the label value.
func (h Hop) String() string {
	if h >= NumHops {
		return ""
	}
	return HopNames()[h]
}

// Span names and prefixes (foundation pack section 2).
const (
	SpanRouteMatch     = "ruralz.route.match"
	SpanFilterPrefix   = "ruralz.filter."
	SpanUpstreamPrefix = "ruralz.upstream."
)

// SpanProcess begins the name of the span of an attempt of a message that is a request,
// "process <route>", and is its whole name without a Route
// (docs/architecture/10-observability.md "Span model").
const SpanProcess = "process"

// SpanRolloutBatch names the span of one batch of a Rollout: the spans of
// Ruralz Control are outside the registered names.
const SpanRolloutBatch = "rollout batch"

// FilterSpanName returns "ruralz.filter.<policy>"; call it at snapshot
// compile time only.
func FilterSpanName(policy string) string { return SpanFilterPrefix + policy }

// UpstreamSpanName returns "ruralz.upstream.<upstream>"; compile time only.
func UpstreamSpanName(upstream string) string { return SpanUpstreamPrefix + upstream }

// Span attribute keys.
const (
	AttrRoute         = "ruralz.route"
	AttrListener      = "ruralz.listener"
	AttrRevision      = "ruralz.revision"
	AttrConsumer      = "ruralz.consumer"
	AttrTier          = "ruralz.tier"
	AttrCode          = "ruralz.code"
	AttrPolicyType    = "ruralz.policy.type"
	AttrPhase         = "ruralz.phase"
	AttrOutcome       = "ruralz.outcome"
	AttrFailureMode   = "ruralz.failure_mode"
	AttrStateOp       = "ruralz.state.op"
	AttrStateDuration = "ruralz.state.duration"
	AttrStateBatch    = "ruralz.state.batch"
	AttrAttempt       = "ruralz.upstream.attempt"
	AttrHedge         = "ruralz.upstream.hedge"
	AttrCompStep      = "ruralz.composition.step"
	// The span of an onChunk Policy covers a whole stream: the chunks it saw
	// and the time its calls took.
	AttrChunkCount    = "ruralz.chunk.count"
	AttrChunkDuration = "ruralz.chunk.duration"
	// The span of an ai.guardrail Policy that has decided: what it did, the
	// names of the detectors that found something, and the classes of input
	// that no detector read, each list with commas in between.
	AttrGuardrailAction      = "ruralz.guardrail.action"
	AttrGuardrailDetectors   = "ruralz.guardrail.detectors"
	AttrGuardrailUninspected = "ruralz.guardrail.uninspected"

	// Resource attributes of an enrolled Node, which the span of a batch of
	// a Rollout has too.
	AttrCluster     = "ruralz.cluster"
	AttrEnvironment = "ruralz.environment"
)

// Span attribute keys of the OpenTelemetry conventions for RPC, on the server
// span of a gRPC, gRPC-Web or Connect call and on the spans of its attempts: the
// system, RPCSystemGRPC, the full name of the method,
// "<package>.<Service>/<Method>", and the name of the gRPC status the call ended
// with.
const (
	AttrRPCSystem = "rpc.system.name"
	AttrRPCMethod = "rpc.method"
	AttrRPCStatus = "rpc.response.status_code"
)

// RPCSystemGRPC is the value of AttrRPCSystem.
const RPCSystemGRPC = "grpc"

// Span attribute keys of the OpenTelemetry conventions for GraphQL, on the server
// span of a request whose operation the Node has read, and for an operation of a session,
// which has no such span, on those of its requests to Upstreams: its type, query, mutation
// or subscription, and its name, which an anonymous one has none of. No metric has either
// as a label.
const (
	AttrGraphQLOperationType = "graphql.operation.type"
	AttrGraphQLOperationName = "graphql.operation.name"
)

// Span attribute keys of the OpenTelemetry conventions for messaging, on the span of an
// attempt to send a message to a broker, beside the system and the operation that
// emit.UpstreamAttrs.Messaging gives it, and on that of an attempt of a message that is a
// request (emit.MessageAttrs): the topic or the subject, the ID of the message, and the
// partition and the offset at which a Kafka broker has it; on the latter also the consumer
// group of the event source. Neither its key nor its value is on a span.
const (
	AttrMessagingDestination   = "messaging.destination.name"
	AttrMessagingMessageID     = "messaging.message.id"
	AttrMessagingPartition     = "messaging.destination.partition.id"
	AttrMessagingOffset        = "messaging.kafka.offset"
	AttrMessagingConsumerGroup = "messaging.consumer.group.name"
)

// EventStreamEnded names the event on the span of an onChunk Policy whose
// closed failure ended the stream; it has ruralz.code.
const EventStreamEnded = "ruralz.stream.ended"

// AttrNode is the span attribute key of a Control Stream RPC, beside
// ruralz.cluster and ruralz.code: the node.id of the Node it served.
const AttrNode = "ruralz.node"

// AttrOperation is the span attribute key of a REST API request to Ruralz
// Control: the name of its operation, of ControlOperations.
const AttrOperation = "ruralz.operation"

// Span attribute keys of a batch of a Rollout, beside ruralz.cluster,
// ruralz.environment, ruralz.revision, ruralz.outcome and ruralz.code.
const (
	AttrRollout      = "ruralz.rollout"
	AttrRolloutBatch = "ruralz.rollout.batch"
	AttrRolloutNodes = "ruralz.rollout.nodes"
)

// Process log keys (snake_case; sloglint no-raw-keys).
const (
	KeyComponent    = "component"
	KeyNodeID       = "node_id"
	KeyRevision     = "revision"
	KeyTraceID      = "trace_id"
	KeySpanID       = "span_id"
	KeyCode         = "code"
	KeyError        = "error"
	KeyFile         = "file"
	KeyLine         = "line"
	KeyColumn       = "column"
	KeyResourceKind = "resource_kind"
	KeyResourceName = "resource_name"
	KeyPath         = "path"
	KeyProvider     = "provider"
	KeyReference    = "reference"
	KeyShard        = "shard"
	KeyPolicy       = "policy"
	KeyUpstream     = "upstream"
	KeyListener     = "listener"
	KeyReason       = "reason"
	KeyPhase        = "phase"
	KeyPanicType    = "panic_type"
	KeyPanicText    = "panic_text" // of an error that the Go runtime raised
	KeyStack        = "stack"
	KeyErrorType    = "error_type"
	KeyMetric       = "metric" // a metric family name
	KeyPlugin       = "plugin"
	KeyFunctions    = "functions" // of a Plugin's host functions, by name
	KeyGuestText    = "guest_text"
	KeyTruncated    = "truncated"
	KeyBytes        = "bytes"
	KeyBound        = "bound"
	KeyCluster      = "cluster"
	KeySequence     = "sequence"
	// Key custody of Ruralz Control: a key's ID, the root a root link
	// follows, an anchor set's version and whether it opens a storeEpoch,
	// an external key, a count of keys, and a key-encryption key's ID.
	KeyKeyID            = "key_id"
	KeyPreviousKeyID    = "previous_key_id"
	KeyAnchorSetVersion = "anchor_set_version"
	KeyOpensEpoch       = "opens_epoch"
	KeyExternal         = "external"
	KeyCount            = "count"
	KeyKEKID            = "kek_id"
	// Ruralz Control replicas and relays: a server ID, a peer address, a
	// binary's version, whether a start is the first serve of an empty data
	// directory, a process configuration digest, the settings a reload applies
	// only at restart, a local credential and a certificate's end of validity.
	KeyServerID   = "server_id"
	KeyAddress    = "address"
	KeyVersion    = "version"
	KeyFirstServe = "first_serve"
	KeyDigest     = "digest"
	KeySettings   = "settings"
	KeyCredential = "credential"
	KeyNotAfter   = "not_after"
	// Git sources and Revision builds of Ruralz Control: an Environment, a
	// repository's URL without credentials, a branch and a commit.
	KeyEnvironment = "environment"
	KeyRepository  = "repository"
	KeyBranch      = "branch"
	KeyCommit      = "commit"
	// A decision of an ai.guardrail Policy, as its span has it.
	KeyAction      = "action"
	KeyDetectors   = "detectors"
	KeyUninspected = "uninspected"
	// A message of an event source: where its broker has it, and how often it was tried
	// with the status of the last time.
	KeyEventSource = "event_source"
	KeyTopic       = "topic"
	KeyPosition    = "position"
	KeyStatus      = "status"
	KeyAttempts    = "attempts"
	// A partition of Kafka beside its topic: its number, the offset that a consumer was
	// at, and the one at which it goes on.
	KeyPartition  = "partition"
	KeyOffset     = "offset"
	KeyNextOffset = "next_offset"
)
