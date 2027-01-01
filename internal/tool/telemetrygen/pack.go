// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"strconv"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// rateWindow is the range of every dashboard rate: Grafana's interval that
// always spans at least four scrapes.
const rateWindow = "[$__rate_interval]"

// dashboards returns the dashboards of OBS "Grafana dashboard pack", in the
// table's order.
func dashboards() []dashboardDef {
	return []dashboardDef{
		overviewDashboard(),
		routeDashboard(),
		policiesDashboard(),
		upstreamsDashboard(),
		stateDashboard(),
		nodeDashboard(),
		telemetryDashboard(),
		sloDashboard(),
		pluginsDashboard(),
		controlDashboard(),
		aiDashboard(),
	}
}

// dashboardTitles returns the titles of the pack.
func dashboardTitles() []string {
	var out []string
	for _, d := range dashboards() {
		out = append(out, d.title)
	}
	return out
}

func overviewDashboard() dashboardDef {
	return dashboardDef{
		uid: "ruralz-gateway-overview", title: dashOverview,
		description: "Request rate, errors by origin, gateway-added latency and degraded states of every Node, and the connections to its listeners, with the devices of MQTT listeners.",
		panels: []panelDef{
			ts("Requests by status class", unitReqps,
				q(`sum by (status_class) (rate(ruralz_http_listener_requests_total`+rateWindow+`))`, "{{status_class}}")),
			ts("5xx responses by origin", unitReqps,
				q(`sum by (origin) (rate(ruralz_http_listener_requests_total{status_class="5xx"}`+rateWindow+`))`, "{{origin}}")).
				withDescription("upstream: passed through from an Upstream; dependency: Node-generated for an Upstream failure; node: every other Node-generated response (SLO-GW-1)."),
			ts("Node-generated responses by code", unitReqps,
				q(`sum by (code) (rate(ruralz_http_node_responses_total`+rateWindow+`))`, "{{code}}")),
			ts("Gateway-added time", unitSeconds,
				q(`histogram_quantile(0.5, sum by (le) (rate(ruralz_http_gateway_duration_seconds_bucket`+rateWindow+`)))`, "p50"),
				q(`histogram_quantile(0.99, sum by (le) (rate(ruralz_http_gateway_duration_seconds_bucket`+rateWindow+`)))`, "p99")).
				withDescription("Wall-clock time minus client I/O, upstream I/O and State Store round trips (SLO-GW-2, SLO-GW-3)."),
			ts("Requests within the gateway-added time objectives", unitPercent,
				q(`sum(rate(ruralz_http_gateway_duration_seconds_bucket{le="0.001"}`+rateWindow+`)) / sum(rate(ruralz_http_gateway_duration_seconds_count`+rateWindow+`))`, "within 1 ms (SLO-GW-2)"),
				q(`sum(rate(ruralz_http_gateway_duration_seconds_bucket{le="0.00015"}`+rateWindow+`)) / sum(rate(ruralz_http_gateway_duration_seconds_count`+rateWindow+`))`, "within 150 µs (SLO-GW-3)")),
			ts("Active requests", unitShort,
				q(`sum by (listener) (ruralz_http_active_requests)`, "{{listener}}")),
			ts("Degraded reasons", unitShort,
				q(`max by (instance, reason) (ruralz_node_degraded_info{reason!="cleartext_hop"}) > 0`, "{{instance}} {{reason}}")).
				withDescription("Reasons currently raised; cleartext_hop is charted apart."),
			ts("Cleartext hop", unitShort,
				q(`max by (instance) (ruralz_node_degraded_info{reason="cleartext_hop"})`, "{{instance}}")).
				withDescription("1 while any hop runs in cleartext; the Node runtime and configuration dashboard breaks it down by hop."),
			ts("Open connections", unitShort,
				q(`sum by (listener, protocol) (ruralz_listener_open_connections)`, "{{listener}} {{protocol}}")),
			ts("Accepted and refused connections", unitOps,
				q(`sum by (listener, result) (rate(ruralz_listener_connections_total`+rateWindow+`))`, "{{listener}} {{result}}")),
			ts("Devices of MQTT listeners", unitShort,
				q(`sum by (listener, version) (ruralz_mqtt_connections)`, "{{listener}} MQTT {{version}}")).
				withDescription("The devices that are signed in, by the version of MQTT that they speak."),
			ts("Sign-ins of devices by result", unitOps,
				q(`sum by (listener, result) (rate(ruralz_mqtt_connects_total`+rateWindow+`))`, "{{listener}} {{result}}")).
				withDescription("denied: the Policy of mqtt.authentication refused the device; unavailable: nobody could decide, or the Node had no room; invalid: MQTT does not allow the CONNECT, or it asks for what a Node does not have; lost: the device left or took too long."),
			ts("Ends of device connections by reason", unitOps,
				q(`sum by (listener, reason) (rate(ruralz_mqtt_disconnects_total`+rateWindow+`))`, "{{listener}} {{reason}}")).
				withDescription("revoked, withdrawn, expired and superseded: what signed the device in does not hold any more, since its credential was revoked, is none any more or expired, or since a new Revision changed it. resend: MQTT 3.1.1 can refuse a message in no other way."),
			ts("Messages of devices by result", unitOps,
				q(`sum by (listener, result) (rate(ruralz_ingress_messages_total`+rateWindow+`) and on (instance, listener) ruralz_mqtt_connections)`, "{{listener}} {{result}}")).
				withDescription("refused: the device knows that the message failed, and may send it again; dropped: it does not learn of it."),
		},
	}
}

func routeDashboard() dashboardDef {
	sel := `{route=~"$route"}`
	return dashboardDef{
		uid: "ruralz-route-detail", title: dashRoute,
		description: "Rate, errors, duration with exemplars, Response Cache results and revalidations, and the operations of GraphQL sessions of the selected Routes.",
		vars:        []queryVar{{name: "route", label: "Route", metric: catalog.HTTPRequestsTotal}},
		panels: []panelDef{
			ts("Requests by status class", unitReqps,
				q(`sum by (route, status_class) (rate(ruralz_http_requests_total`+sel+rateWindow+`))`, "{{route}} {{status_class}}")),
			ts("5xx ratio", unitPercent,
				q(`sum by (route) (rate(ruralz_http_requests_total{route=~"$route",status_class="5xx"}`+rateWindow+`)) / sum by (route) (rate(ruralz_http_requests_total`+sel+rateWindow+`))`, "{{route}}")),
			ts("Duration", unitSeconds,
				targetDef{expr: `histogram_quantile(0.5, sum by (le, route) (rate(ruralz_http_request_duration_seconds_bucket` + sel + rateWindow + `)))`, legend: "p50 {{route}}", exemplar: true},
				targetDef{expr: `histogram_quantile(0.9, sum by (le, route) (rate(ruralz_http_request_duration_seconds_bucket` + sel + rateWindow + `)))`, legend: "p90 {{route}}", exemplar: true},
				targetDef{expr: `histogram_quantile(0.99, sum by (le, route) (rate(ruralz_http_request_duration_seconds_bucket` + sel + rateWindow + `)))`, legend: "p99 {{route}}", exemplar: true}).
				withDescription("Per Route, for unary exchanges; exemplars link sampled requests to their traces.").withWidth(gridColumns),
			ts("Response Cache results", unitReqps,
				q(`sum by (route, result) (rate(ruralz_cache_requests_total`+sel+rateWindow+`))`, "{{route}} {{result}}")),
			ts("Response Cache hit ratio", unitPercent,
				q(`sum by (route) (rate(ruralz_cache_requests_total{route=~"$route",result=~"hit|stale"}`+rateWindow+`)) / sum by (route) (rate(ruralz_cache_requests_total{route=~"$route",result!="bypass"}`+rateWindow+`))`, "{{route}}")),
			ts("Response Cache origin offload", unitPercent,
				q(`sum by (route) (rate(ruralz_cache_requests_total{route=~"$route",result=~"hit|stale|coalesced"}`+rateWindow+`)) / sum by (route) (rate(ruralz_cache_requests_total{route=~"$route",result!="bypass"}`+rateWindow+`))`, "{{route}}")).
				withDescription("Requests served without an origin fetch of their own, bypasses aside: hits, stale hits and coalesced misses. The hit ratio leaves coalesced misses out."),
			ts("Response Cache revalidations", unitOps,
				q(`sum by (route, result) (rate(ruralz_cache_revalidations_total`+sel+rateWindow+`))`, "{{route}} {{result}}")).
				withDescription("Background revalidations of stale entries by outcome: refreshed by a 304, ended, kept after a 5xx or no response, or skipped without a change."),
			ts("Operations of GraphQL sessions", unitOps,
				q(`sum by (route, result) (rate(ruralz_graphql_session_operations_total`+sel+rateWindow+`))`, "{{route}} {{result}}")).
				withDescription("What became of the operations that clients sent on GraphQL sessions: completed, those with errors of their services included; refused before a service was asked; failed from then on; canceled, since the client let go of the operation or the session ended."),
			ts("Duration of the operations of GraphQL sessions", unitSeconds,
				q(`histogram_quantile(0.5, sum by (le, route, type) (rate(ruralz_graphql_session_operation_duration_seconds_bucket`+sel+rateWindow+`)))`, "p50 {{route}} {{type}}"),
				q(`histogram_quantile(0.99, sum by (le, route, type) (rate(ruralz_graphql_session_operation_duration_seconds_bucket`+sel+rateWindow+`)))`, "p99 {{route}} {{type}}")).
				withDescription("From the client's message to the end of its operation, for all but refused ones. A subscription takes as long as it goes on."),
		},
	}
}

func policiesDashboard() dashboardDef {
	sel := `{policy=~"$policy"}`
	return dashboardDef{
		uid: "ruralz-policies", title: dashPolicies,
		description: "Filter duration, short-circuits, failures and authentication decisions per Policy and Phase.",
		vars:        []queryVar{{name: "policy", label: "Policy", metric: catalog.FilterDurationSeconds + "_count"}},
		panels: []panelDef{
			ts("Filter calls", unitOps,
				q(`sum by (policy, phase) (rate(ruralz_filter_duration_seconds_count`+sel+rateWindow+`))`, "{{policy}} {{phase}}")),
			ts("Filter duration p99", unitSeconds,
				q(`histogram_quantile(0.99, sum by (le, policy, phase) (rate(ruralz_filter_duration_seconds_bucket`+sel+rateWindow+`)))`, "{{policy}} {{phase}}")),
			ts("Short-circuits by status class", unitReqps,
				q(`sum by (policy, phase, status_class) (rate(ruralz_filter_short_circuits_total`+sel+rateWindow+`))`, "{{policy}} {{phase}} {{status_class}}")),
			ts("Filter failures by mode", unitOps,
				q(`sum by (policy, phase, mode) (rate(ruralz_filter_failures_total`+sel+rateWindow+`))`, "{{policy}} {{phase}} {{mode}}")).
				withDescription("Failures applied with the Policy's failure mode: open lets the request continue, closed rejects it."),
			ts("Authentication decisions", unitOps,
				q(`sum by (policy, result) (rate(ruralz_auth_decisions_total`+sel+rateWindow+`))`, "{{policy}} {{result}}")),
			ts("Authentication denials by code", unitOps,
				q(`sum by (policy, code) (rate(ruralz_auth_decisions_total{policy=~"$policy",result="deny"}`+rateWindow+`))`, "{{policy}} {{code}}")),
			ts("JWKS and upstream token age", unitSeconds,
				q(`max by (policy) (ruralz_auth_jwks_age_seconds`+sel+`)`, "JWKS {{policy}}"),
				q(`max by (policy) (ruralz_auth_upstream_token_age_seconds`+sel+`)`, "token {{policy}}")),
			ts("Upstream token refresh failures", unitShort,
				q(`sum by (policy) (increase(ruralz_auth_upstream_refresh_failures_total`+sel+rateWindow+`))`, "{{policy}}")),
		},
	}
}

func upstreamsDashboard() dashboardDef {
	sel := `{upstream=~"$upstream"}`
	return dashboardDef{
		uid: "ruralz-upstreams", title: dashUpstreams,
		description: "Attempts, retries, hedges, circuit breakers, Endpoints, ejections and connection pools of the selected Upstreams, the messages and sign-ins of those that are message brokers, and the messages of every event source, whichever Upstream it reads from.",
		vars:        []queryVar{{name: "upstream", label: "Upstream", metric: catalog.UpstreamAttemptDurationSeconds + "_count"}},
		panels: []panelDef{
			ts("Attempts by status class", unitOps,
				q(`sum by (upstream, status_class) (rate(ruralz_upstream_attempts_total`+sel+rateWindow+`))`, "{{upstream}} {{status_class}}")),
			ts("Attempt errors", unitOps,
				q(`sum by (upstream, error) (rate(ruralz_upstream_attempts_total{upstream=~"$upstream",error!="none"}`+rateWindow+`))`, "{{upstream}} {{error}}")),
			ts("Attempt duration", unitSeconds,
				targetDef{expr: `histogram_quantile(0.5, sum by (le, upstream) (rate(ruralz_upstream_attempt_duration_seconds_bucket` + sel + rateWindow + `)))`, legend: "p50 {{upstream}}", exemplar: true},
				targetDef{expr: `histogram_quantile(0.99, sum by (le, upstream) (rate(ruralz_upstream_attempt_duration_seconds_bucket` + sel + rateWindow + `)))`, legend: "p99 {{upstream}}", exemplar: true}).
				withDescription("Connect to last byte of one attempt."),
			ts("Retries and exhausted retry budgets", unitOps,
				q(`sum by (upstream) (rate(ruralz_upstream_retries_total`+sel+rateWindow+`))`, "retries {{upstream}}"),
				q(`sum by (upstream) (rate(ruralz_upstream_retry_budget_exhausted_total`+sel+rateWindow+`))`, "budget exhausted {{upstream}}")),
			ts("Hedges by result", unitOps,
				q(`sum by (upstream, result) (rate(ruralz_upstream_hedges_total`+sel+rateWindow+`))`, "{{upstream}} {{result}}")).
				withDescription("Requests sent to a second Endpoint while the first one had not answered, which the retries count too: won, when the answer of the second one was used; lost, when it was not."),
			ts("Circuit breakers not closed", unitShort,
				q(`max by (upstream, state) (ruralz_upstream_breaker_state_info{upstream=~"$upstream",state!="closed"})`, "{{upstream}} {{state}}")),
			ts("Healthy Endpoints", unitShort,
				q(`min by (upstream) (ruralz_upstream_healthy_endpoints`+sel+`)`, "{{upstream}}")),
			ts("Ejections", unitShort,
				q(`sum by (upstream, reason) (increase(ruralz_upstream_ejections_total`+sel+rateWindow+`))`, "{{upstream}} {{reason}}")),
			ts("Upstream degraded states", unitShort,
				q(`max by (upstream, reason) (ruralz_upstream_degraded_info`+sel+`) > 0`, "{{upstream}} {{reason}}")),
			ts("Pool connections", unitShort,
				q(`sum by (upstream, state) (ruralz_upstream_pool_connections`+sel+`)`, "{{upstream}} {{state}}")),
			ts("Skipped probes and CEL errors", unitShort,
				q(`sum by (upstream) (increase(ruralz_upstream_probes_skipped_total`+sel+rateWindow+`))`, "probes skipped {{upstream}}"),
				q(`sum by (upstream, field) (increase(ruralz_upstream_cel_errors_total`+sel+rateWindow+`))`, "{{field}} errors {{upstream}}")),
			ts("Mirrors by result", unitOps,
				q(`sum by (route, upstream, result) (rate(ruralz_upstream_mirrors_total`+sel+rateWindow+`))`, "{{route}} to {{upstream}} {{result}}")).
				withDescription("Copies of Route requests sent to the selected Upstreams as mirrors: sent got a response, which was discarded; dropped past maxInFlight or for want of a body copy; failed got no response."),
			ts("Messages that no broker has confirmed", unitShort,
				q(`max by (instance, upstream) (ruralz_upstream_unconfirmed_messages`+sel+`)`, "{{instance}} {{upstream}}")).
				withDescription("A Node holds at most 1,024 of them for each Upstream and answers RZ-UP-012 beyond.").withWidth(gridColumns / 3),
			ts("Age of the credentials for message brokers", unitSeconds,
				q(`max by (upstream) (ruralz_upstream_token_age_seconds`+sel+`)`, "{{upstream}}")).
				withDescription("The access token or the keyless AWS credentials of the last sign-in. A Node fetches the next ones at two thirds of their lifetime.").withWidth(gridColumns / 3),
			ts("Failed fetches of credentials for message brokers", unitShort,
				q(`sum by (upstream, reason) (increase(ruralz_upstream_token_refresh_failures_total`+sel+rateWindow+`)) > 0`, "{{upstream}} {{reason}}")).
				withDescription("A Node signs in with the credentials it holds until they expire.").withWidth(gridColumns / 3),
			ts("Messages of event sources by end", unitOps,
				q(`sum by (listener, result) (rate(ruralz_ingress_messages_total`+rateWindow+`) and on (instance, listener) ruralz_ingress_held_messages)`, "{{listener}} {{result}}")).
				withDescription("done: a Route took the message; dead_letter: its dead letter is at the Upstream of onPoison; skip: it was poison and is left out; dropped: an MQTT broker sent one that is too large to be read, which nobody gets. A message that goes back to its broker has not ended."),
			ts("Lag of event sources", unitShort,
				q(`sum by (listener) (`+catalog.IngressLagMessages+`{protocol="kafka"})`, "{{listener}}"),
				q(`max by (listener) (`+catalog.IngressLagMessages+`{protocol="nats"})`, "{{listener}}")).
				withDescription("Messages at the broker that no Node is done with. The Nodes of a Kafka source each count their own partitions, so they are added up; those of a NATS source all count the whole stream, so the greatest number holds. An MQTT broker never says how many wait, and a source that reads nothing has no number."),
			ts("Paused partitions of event sources", unitShort,
				q(`sum by (instance, listener) (ruralz_ingress_paused_partitions)`, "{{instance}} {{listener}}")).
				withDescription("A poison message stops its partition, or a whole source of NATS or MQTT, which counts as one.").withWidth(gridColumns / 3),
			ts("Messages of event sources that wait", unitShort,
				q(`sum by (instance, listener) (ruralz_ingress_held_messages)`, "{{instance}} {{listener}}")).
				withDescription("The Node holds them for room, for their Upstream or for the one of their dead letters, and tries again within 10 s.").withWidth(gridColumns / 3),
			ts("Waits of messages of event sources", unitOps,
				q(`sum by (listener) (rate(ruralz_ingress_holds_total`+rateWindow+`))`, "begun {{listener}}"),
				q(`sum by (listener) (rate(ruralz_ingress_hold_expiries_total`+rateWindow+`))`, "given back {{listener}}")).
				withDescription("given back: a message of JetStream that waited for 60 s goes back to its stream, for a Node with more room.").withWidth(gridColumns / 3),
		},
	}
}

func stateDashboard() dashboardDef {
	return dashboardDef{
		uid: "ruralz-state-store", title: dashState,
		description: "State Store round trips, breaker and fallbacks, dropped writes, Rate Limit, Quota and Response Cache decisions, and dropped revalidations.",
		panels: []panelDef{
			ts("Round trips by op", unitOps,
				q(`sum by (op) (rate(ruralz_state_calls_total`+rateWindow+`))`, "{{op}}")),
			ts("Failed and skipped round trips", unitOps,
				q(`sum by (op, result) (rate(ruralz_state_calls_total{result!="ok"}`+rateWindow+`))`, "{{op}} {{result}}")),
			ts("Round-trip duration p99", unitSeconds,
				q(`histogram_quantile(0.99, sum by (le, op, zone) (rate(ruralz_state_call_duration_seconds_bucket`+rateWindow+`)))`, "{{op}} {{zone}}")),
			ts("Same-zone GCRA round trips within 1 ms", unitPercent,
				q(`sum(rate(ruralz_state_call_duration_seconds_bucket{op="gcra",zone="same",le="0.001"}`+rateWindow+`)) / sum(rate(ruralz_state_call_duration_seconds_count{op="gcra",zone="same"}`+rateWindow+`))`, "SLO-GW-5")),
			ts("Operations by kind", unitOps,
				q(`sum by (kind) (rate(ruralz_state_ops_total`+rateWindow+`))`, "{{kind}}")),
			ts("State Store degraded states", unitShort,
				q(`max by (instance, reason) (ruralz_node_degraded_info{reason=~"state_store_breaker_open|state_store_memory_fallback|state_store_unauthenticated|state_store_eviction_policy|semantic_cache_unsupported"}) > 0`, "{{instance}} {{reason}}")),
			ts("Dropped writes and write queue", unitShort,
				q(`sum by (kind) (increase(ruralz_state_writes_dropped_total`+rateWindow+`))`, "dropped {{kind}}"),
				q(`sum(ruralz_state_write_queue_items)`, "queued")),
			ts("Rate Limit decisions", unitOps,
				q(`sum by (policy, result) (rate(ruralz_ratelimit_decisions_total`+rateWindow+`))`, "{{policy}} {{result}}")),
			ts("Rate Limit and Quota fail-open", unitOps,
				q(`sum by (policy) (rate(ruralz_ratelimit_decisions_total{result="fail_open"}`+rateWindow+`))`, "rate limit {{policy}}"),
				q(`sum by (policy) (rate(ruralz_quota_decisions_total{result="fail_open"}`+rateWindow+`))`, "quota {{policy}}")),
			ts("Quota decisions", unitOps,
				q(`sum by (policy, result) (rate(ruralz_quota_decisions_total`+rateWindow+`))`, "{{policy}} {{result}}")),
			ts("Local bucket evictions", unitOps,
				q(`sum by (policy) (rate(ruralz_ratelimit_bucket_evictions_total`+rateWindow+`))`, "{{policy}}")),
			ts("Response Cache stores skipped", unitOps,
				q(`sum by (policy, reason) (rate(ruralz_cache_store_skipped_total`+rateWindow+`))`, "{{policy}} {{reason}}")),
			ts("Response Cache revalidation drops", unitShort,
				q(`sum by (reason) (increase(ruralz_cache_revalidation_drops_total`+rateWindow+`))`, "dropped {{reason}}"),
				q(`max by (instance) (ruralz_node_degraded_info{reason="cache_revalidation_saturated"})`, "saturated {{instance}}")).
				withDescription("Background revalidations the Nodes dropped: queue_full, queue_wait or partitions_full; saturated is 1 while drops exceed 10% of those offered over a minute."),
		},
	}
}

func nodeDashboard() dashboardDef {
	return dashboardDef{
		uid: "ruralz-node-runtime", title: dashNode,
		description: "Go runtime, buffered bytes, Revision activations, retired snapshots, secret rotation, revocation mark age and cleartext hops per Node.",
		panels: []panelDef{
			ts("Goroutines", unitShort, q(catalog.RuntimeGoroutines, "{{instance}}")),
			ts("Live heap", unitBytes, q(catalog.RuntimeHeapBytes, "{{instance}}")),
			ts("GC cycles", unitOps, q(`rate(ruralz_runtime_gc_cycles_total`+rateWindow+`)`, "{{instance}}")),
			ts("Buffered body bytes", unitBytes, q(catalog.NodeBufferedBytes, "{{instance}}")).
				withDescription("Bytes held against limits.maxBufferedBytes."),
			ts("Active and Last-Known-Good Revisions", unitShort,
				q(`max by (instance, role, revision) (ruralz_config_revision_info) > 0`, "{{instance}} {{role}} {{revision}}")),
			ts("Activations", unitShort,
				q(`sum by (result, code) (increase(ruralz_config_activations_total`+rateWindow+`))`, "{{result}} {{code}}")),
			ts("Activation stage duration p99", unitSeconds,
				q(`histogram_quantile(0.99, sum by (le, stage) (rate(ruralz_config_activation_duration_seconds_bucket`+rateWindow+`)))`, "{{stage}}")),
			ts("Retired snapshots", unitShort,
				q(catalog.ConfigRetiredSnapshots, "pinned {{instance}}"),
				q(`increase(ruralz_snapshot_retirement_ended_total`+rateWindow+`)`, "requests ended {{instance}}")),
			ts("Secret rotation failures", unitShort,
				q(`sum by (provider) (increase(ruralz_config_secret_rotation_failures_total`+rateWindow+`))`, "{{provider}}")),
			ts("Revocation mark age", unitSeconds, q(catalog.NodeRevocationMarkAgeSeconds, "{{instance}}")).
				withDescription("Age of the newest high-water mark of the signed revocation feed; above 30 s the Node is degraded with revocation_sequence_gap."),
			ts("Cleartext hops", unitShort,
				q(`max by (instance, hop) (ruralz_security_cleartext_hops)`, "{{instance}} {{hop}}")).
				withDescription("state_store, telemetry and admin hops raise a ticket; client and upstream hops behind a TLS-terminating load balancer chart here only."),
			ts("TLS handshake duration p99", unitSeconds,
				q(`histogram_quantile(0.99, sum by (le, listener) (rate(ruralz_listener_tls_handshake_duration_seconds_bucket`+rateWindow+`)))`, "{{listener}}")),
			ts("Body sizes p99", unitBytes,
				q(`histogram_quantile(0.99, sum by (le) (rate(ruralz_http_request_body_bytes_bucket`+rateWindow+`)))`, "request"),
				q(`histogram_quantile(0.99, sum by (le) (rate(ruralz_http_response_body_bytes_bucket`+rateWindow+`)))`, "response")),
		},
	}
}

func telemetryDashboard() dashboardDef {
	return dashboardDef{
		uid: "ruralz-telemetry-health", title: dashTelemetry,
		description: "Dropped spans and log records, rate-capped traces, folded and retiring series and export health.",
		panels: []panelDef{
			ts("Spans offered and dropped", unitOps,
				q(`sum(rate(ruralz_telemetry_spans_total`+rateWindow+`))`, "offered"),
				q(`sum by (reason) (rate(ruralz_telemetry_spans_dropped_total`+rateWindow+`))`, "dropped {{reason}}")),
			ts("Traces left unsampled by the rate caps", unitOps,
				q(`sum by (reason) (rate(ruralz_telemetry_traces_unsampled_total`+rateWindow+`))`, "{{reason}}")),
			ts("Log records produced and dropped", unitOps,
				q(`sum by (stream) (rate(ruralz_telemetry_logs_total`+rateWindow+`))`, "{{stream}}"),
				q(`sum by (stream, reason) (rate(ruralz_telemetry_logs_dropped_total`+rateWindow+`))`, "dropped {{stream}} {{reason}}")),
			ts("Export failing", unitShort,
				q(`max by (instance) (ruralz_node_degraded_info{reason="telemetry_export_failing"})`, "{{instance}}")),
			ts("Folded label sets", unitShort,
				q(`sum by (instrument) (ruralz_telemetry_folded_label_sets) > 0`, "{{instrument}}")).
				withDescription("Label sets folded into _overflow by the cardinality budget."),
			ts("Series", unitShort,
				q(`sum by (state) (ruralz_telemetry_series)`, "{{state}}")),
			ts("Dropped /tap events", unitOps,
				q(`sum(rate(ruralz_tap_events_dropped_total`+rateWindow+`))`, "dropped")),
			ts("Gateway-added time skipped", unitOps,
				q(`sum by (reason) (rate(ruralz_http_gateway_duration_skipped_total`+rateWindow+`))`, "{{reason}}")),
		},
	}
}

// sloDashboard charts, for every SLO, the error budget left over 30 days
// and the burn rate over the alerting windows. SLOs with burn-rate rules
// draw the ticket and page burn rates as threshold lines; SLO-GW-3, whose
// 50% budget caps its burn rate at 2, draws the line at 1 where its
// RuralzGatewayP50 threshold rule tickets.
func sloDashboard() dashboardDef {
	d := dashboardDef{
		uid: "ruralz-slo-burn-rates", title: dashSLO,
		description: "Error budget remaining over 30 days and burn rate of every SLO; 1 is the rate that spends the budget in exactly 30 days.",
	}
	for _, s := range slos() {
		budget := s.budget()
		pct := strconv.FormatFloat(float64(s.objective)*100/objectiveScale, 'f', -1, 64)
		thresholds := []float64{ticketFactor, pageFactor}
		burnDesc := fmt.Sprintf("Lines at %d (ticket when the 6 h and 30 min windows both exceed it) and %d (page when the 1 h and 5 min windows both exceed it).",
			ticketFactor, pageFactor)
		if s.objective < burnMinimum {
			maxBurn := strconv.FormatFloat(float64(objectiveScale)/float64(objectiveScale-s.objective), 'f', -1, 64)
			thresholds = []float64{1}
			burnDesc = fmt.Sprintf("No burn-rate rule: a %s%% objective caps the burn rate at %s. The line at 1 is the %s threshold, which tickets when the 1 h burn rate stays above 1 for 30 minutes.",
				pct, maxBurn, s.thresholdRule)
		}
		d.panels = append(d.panels,
			stat(fmt.Sprintf("%s budget remaining", s.id), unitPercent,
				q(fmt.Sprintf("1 - (%s) / %s", s.errorRatio("30d"), budget), "remaining")).
				withDescription(fmt.Sprintf("%s: %s, objective %s%% over 30 days.", s.id, s.title, pct)),
			panelDef{
				title: fmt.Sprintf("%s burn rate", s.id), description: burnDesc, kind: panelTimeseries, unit: unitShort, width: 18,
				thresholds: thresholds,
				targets: []targetDef{
					q(fmt.Sprintf("(%s) / %s", s.errorRatio("5m"), budget), "5 min"),
					q(fmt.Sprintf("(%s) / %s", s.errorRatio("1h"), budget), "1 h"),
					q(fmt.Sprintf("(%s) / %s", s.errorRatio("6h"), budget), "6 h"),
				},
			},
		)
	}
	return d
}

// pluginsDashboard charts the Policies that run a Plugin: their guest calls
// and what the host adds to each, their instance pools, failures and memory,
// and what the guests themselves report.
func pluginsDashboard() dashboardDef {
	sel := `{policy=~"$policy"}`
	return dashboardDef{
		uid: "ruralz-plugins", title: dashPlugins,
		description: "Guest calls and host overhead, instance pools, failures by code, reserved memory and guest telemetry of the selected Policies.",
		vars:        []queryVar{{name: "policy", label: "Policy", metric: catalog.PluginCallDurationSeconds + "_count"}},
		panels: []panelDef{
			ts("Guest calls", unitOps,
				q(`sum by (policy, phase) (rate(ruralz_plugin_call_duration_seconds_count`+sel+rateWindow+`))`, "{{policy}} {{phase}}")).
				withDescription("Calls that reached the guest; a call refused before it counts as a failure only."),
			ts("Call duration p99", unitSeconds,
				q(`histogram_quantile(0.99, sum by (le, policy, phase) (rate(ruralz_plugin_call_duration_seconds_bucket`+sel+rateWindow+`)))`, "{{policy}} {{phase}}")).
				withDescription("The whole call: instance checkout, guest and host functions."),
			ts("Call overhead p99", unitSeconds,
				q(`histogram_quantile(0.99, sum by (le, policy, phase) (rate(ruralz_plugin_call_overhead_seconds_bucket`+sel+rateWindow+`)))`, "{{policy}} {{phase}}")).
				withDescription("Host time around the guest: instance checkout to guest entry, and guest return to call end."),
			ts("Calls within the overhead objective", unitPercent,
				q(`sum by (policy) (rate(ruralz_plugin_call_overhead_seconds_bucket{policy=~"$policy",le="5e-05"}`+rateWindow+`)) / sum by (policy) (rate(ruralz_plugin_call_overhead_seconds_count`+sel+rateWindow+`))`, "{{policy}}")).
				withDescription("Share of calls whose overhead stays within 50 µs (SLO-GW-4)."),
			ts("Failures by code", unitOps,
				q(`sum by (policy, code) (rate(ruralz_plugin_failures_total`+sel+rateWindow+`))`, "{{policy}} {{code}}")).
				withDescription("Failed calls and failed background instantiations; what the client saw is the Policy's failure mode, on Policies and Filter Chain."),
			ts("Instance wait p99", unitSeconds,
				q(`histogram_quantile(0.99, sum by (le, policy) (rate(ruralz_plugin_pool_wait_seconds_bucket`+sel+rateWindow+`)))`, "{{policy}}")).
				withDescription("Time calls wait for a free instance, those that ran out of time included."),
			ts("Instances", unitShort,
				q(`sum by (policy, state) (ruralz_plugin_pool_instances`+sel+`)`, "{{policy}} {{state}}")).
				withDescription("Idle and busy instances over every Node; Policies that share a pool each show it."),
			ts("Reserved memory per Node", unitBytes,
				q(`sum by (instance) (ruralz_plugin_memory_reserved_bytes)`, "{{instance}}")).
				withDescription("Linear memory reserved against limits.maxPluginMemoryBytes, for every Plugin."),
			ts("Reserved memory by Plugin", unitBytes,
				q(`max by (plugin) (ruralz_plugin_memory_reserved_bytes)`, "{{plugin}}")).
				withDescription("On the Node that reserves the most; a pool Policies of several Plugins share counts under the first by name."),
			ts("Plugin degraded reasons", unitShort,
				q(`max by (instance, reason) (ruralz_node_degraded_info{reason=~"plugin_.*"}) > 0`, "{{instance}} {{reason}}")),
			ts("Guest events", unitOps,
				q(`sum by (policy, name) (rate(ruralz_plugin_guest_events_total`+sel+rateWindow+`))`, "{{policy}} {{name}}")).
				withDescription("What the guest counts with metric_add."),
			ts("Guest log lines", unitOps,
				q(`sum by (policy, result) (rate(ruralz_plugin_guest_logs_total`+sel+rateWindow+`))`, "{{policy}} {{result}}")).
				withDescription("Written, truncated at the message limit, or dropped past the call's or the Policy's limit."),
		},
	}
}

// controlDashboard charts Ruralz Control: its leader and replicas, the
// Rollouts, Drift and Node count of the selected Clusters, the audit export,
// the revocation feeds, the REST API, Control Streams, the connections to its
// ports, the Plugin pull relay and the conversion webhook. Leader series are
// read through max, so a former leader's last samples never count twice.
func controlDashboard() dashboardDef {
	sel := `{cluster=~"$cluster"}`
	return dashboardDef{
		uid: "ruralz-control", title: dashControl,
		description: "Leader and replicas, Rollouts, NACKs, Drift and Node count of the selected Clusters, Revision builds, audit export, revocation feeds, REST API, Control Streams, regional relays, connections to the ports, Plugin pull relay and conversion webhook.",
		vars:        []queryVar{{name: "cluster", label: "Cluster", metric: catalog.ControlClusterNodes}},
		panels: []panelDef{
			ts("Leader", unitShort,
				q(`max by (instance) (ruralz_control_leader_info)`, "{{instance}}")).
				withDescription("1 on the replica that leads. RuralzControlNoLeader pages after a minute without one."),
			ts("Time since the leader was heard", unitSeconds,
				q(`max by (instance) (ruralz_control_leader_contact_age_seconds)`, "{{instance}}")).
				withDescription("The line at 10 s is where RuralzControlReplicaStale tickets; at 30 s a stale replica or regional relay sends its Nodes elsewhere.").
				withThresholds(staleReplicaSeconds),
			ts("Current Rollout state", unitShort,
				q(`max by (cluster, state) (ruralz_control_rollout_state_info`+sel+`) > 0`, "{{cluster}} {{state}}")),
			ts("Rollouts ended", unitShort,
				q(`max by (cluster, state) (increase(ruralz_control_rollouts_total`+sel+rateWindow+`))`, "{{cluster}} {{state}}")).
				withDescription("Complete, rolled back or failed; a failed one pages (RuralzRolloutFailed)."),
			ts("Rollout duration p95", unitSeconds,
				q(`histogram_quantile(0.95, sum by (le, strategy, size_class) (rate(ruralz_control_rollout_duration_seconds_bucket`+sel+rateWindow+`)))`, "{{strategy}} {{size_class}}")).
				withDescription("All-at-once Rollouts to at most 100 Nodes have 30 s (SLO-CP-1)."),
			ts("NACKs by kind and code", unitShort,
				q(`max by (cluster, kind, code) (increase(ruralz_control_nacks_total`+sel+rateWindow+`)) > 0`, "{{cluster}} {{kind}} {{code}}")).
				withDescription("RZ-CFG-027 pages (RuralzTampering)."),
			ts("Drift", unitShort,
				q(`max by (cluster, kind) (ruralz_control_drift_nodes`+sel+`)`, "{{cluster}} {{kind}}")).
				withDescription("Nodes that lag, run Last-Known-Good or hold a tampered form."),
			ts("Quarantined and schema-skewed Nodes", unitShort,
				q(`max by (cluster) (ruralz_control_quarantined_nodes`+sel+`)`, "quarantined {{cluster}}"),
				q(`max by (cluster) (ruralz_control_schema_skew_nodes`+sel+`)`, "schema skew {{cluster}}")),
			ts("Node count", unitShort,
				q(`max by (cluster) (ruralz_control_cluster_nodes`+sel+`)`, "published {{cluster}}"),
				q(`sum by (cluster) (ruralz_control_connected_nodes`+sel+`)`, "connected {{cluster}}")).
				withDescription("published: the clusterNodeCount Nodes divide their local Rate Limit shares by; connected: open Control Streams."),
			ts("Git divergence", unitSeconds,
				q(`max by (cluster) (ruralz_control_git_divergence_seconds`+sel+`)`, "{{cluster}}")).
				withDescription("How long a Cluster's Revision has differed from its branch head. The line at 1 hour is where RuralzDriftPersistent tickets after 30 minutes.").
				withThresholds(gitDivergenceSeconds),
			ts("Revision build failures", unitShort,
				q(`max by (environment, code) (increase(ruralz_control_build_failures_total`+rateWindow+`)) > 0`, "{{environment}} {{code}}")),
			ts("Git fetches", unitShort,
				q(`max by (result) (increase(ruralz_control_git_fetches_total`+rateWindow+`))`, "{{result}}")).
				withDescription("Fetches of the tracked branches, by a poll or a webhook."),
			ts("Audit entries waiting for export", unitShort,
				q(`max(ruralz_control_audit_export_lag_entries)`, "waiting")).
				withDescription("Committed audit entries the audit sink has not acknowledged. The line is where RuralzAuditExportLagging tickets after 15 minutes.").
				withThresholds(auditLagEntries),
			ts("Revocation entries", unitShort,
				q(`max(ruralz_control_revocation_entries)`, "entries")).
				withDescription("Those in force of the Cluster nearest its cap of 100,000. The line is where RuralzRevocationFeedFilling tickets.").
				withThresholds(revocationEntries),
			ts("Revoked keys still served", unitShort,
				q(`max(ruralz_control_revoked_keys_served)`, "keys")).
				withDescription("Revoked IdP keys that a connected Node still sees in their issuer's JWKS. The first one tickets (RuralzRevokedKeyServed)."),
			ts("Audited actions", unitShort,
				q(`max by (action, result) (increase(ruralz_control_audit_events_total`+rateWindow+`)) > 0`, "{{action}} {{result}}")),
			ts("Enrollments", unitShort,
				q(`max by (result) (increase(ruralz_control_enrollments_total`+rateWindow+`))`, "{{result}}")),
			ts("REST API requests by status class", unitReqps,
				q(`sum by (status_class) (rate(ruralz_control_api_requests_total`+rateWindow+`))`, "{{status_class}}")),
			ts("REST API 5xx responses by operation", unitReqps,
				q(`sum by (operation) (rate(ruralz_control_api_requests_total{status_class="5xx"}`+rateWindow+`)) > 0`, "{{operation}}")).
				withDescription("Their share of every request is the SLI of SLO-CP-2."),
			ts("Sign-in failures over the cap", unitOps,
				q(`sum(rate(ruralz_control_auth_failures_total`+rateWindow+`))`, "failures")),
			ts("Control Streams accepted and shed", unitOps,
				q(`sum by (result) (rate(ruralz_control_stream_reconnects_total`+rateWindow+`))`, "{{result}}")).
				withDescription("A shed stream is told when to come back."),
			ts("Heartbeat aggregates dropped", unitOps,
				q(`sum by (instance) (rate(ruralz_control_heartbeat_aggregates_dropped_total`+rateWindow+`))`, "{{instance}}")).
				withDescription("Aggregates a replica dropped before it could forward them to the leader."),
			ts("Regional relays", unitShort,
				q(`max by (instance) (ruralz_control_feed_relays)`, "fed by {{instance}}"),
				q(`max(ruralz_control_feed_silent_relays)`, "silent")).
				withDescription("fed by: the relays that take their state from this replica; silent: those on record without a report of the last 15 s, which ticket after 5 minutes (RuralzControlRelaySilent)."),
			ts("Whole states taken by a regional relay", unitShort,
				q(`sum by (instance, reason) (increase(ruralz_control_feed_states_total`+rateWindow+`))`, "{{reason}} {{instance}}")).
				withDescription("A relay takes the changes alone wherever it can. start: it had no state; epoch: a restore began another storeEpoch; sight: it may see something else than before; forgotten: it was away for too many changes, or could not take them as fast as they came; lost: the deployment lost a part of its history."),
			ts("Messages of regional relays dropped", unitShort,
				q(`max by (kind) (increase(ruralz_control_feed_dropped_total`+rateWindow+`))`, "{{kind}}")).
				withDescription("What a relay said that it may not say, such as of a Node of another Cluster, or could not prove. A relay that works does neither: the leader's log names it."),
			ts("Open connections by port", unitShort,
				q(`max by (instance, port) (ruralz_control_connections)`, "{{port}} {{instance}}")).
				withDescription("8090: REST API and Ruralz Console; 8091: Nodes; 8092: other replicas and regional relays; 8093: conversion webhook; 9902: health, metrics and profiles."),
			ts("Connections refused at a ceiling", unitOps,
				q(`sum by (instance, port) (rate(ruralz_control_connections_refused_total`+rateWindow+`))`, "{{port}} {{instance}}")).
				withDescription("A port with as many connections as it takes closes the next one. The log of the replica says which ceiling it was."),
			ts("Raft commit time p99", unitSeconds,
				q(`histogram_quantile(0.99, sum by (le, instance) (rate(ruralz_control_raft_commit_duration_seconds_bucket`+rateWindow+`)))`, "{{instance}}")),
			ts("Plugin pull relay requests", unitReqps,
				q(`sum by (kind, result) (rate(ruralz_control_relay_requests_total`+rateWindow+`))`, "{{kind}} {{result}}")).
				withDescription("Nodes' requests for manifests, blobs and referrers."),
			ts("Relay fetches from registries", unitOps,
				q(`sum by (kind, result) (rate(ruralz_control_relay_fetches_total`+rateWindow+`))`, "{{kind}} {{result}}")),
			ts("Relay disk cache", unitBytes,
				q(`max by (instance) (ruralz_control_relay_cache_bytes)`, "{{instance}}")),
			ts("CRD conversions", unitOps,
				q(`sum by (result) (rate(ruralz_control_crd_conversions_total`+rateWindow+`))`, "{{result}}")).
				withDescription("Requests of the Kubernetes API server to the conversion webhook. refused: the request names what the release does not convert, or cannot be read, as the log tells; busy: the API server was told to come back."),
			ts("CRD conversion time p99", unitSeconds,
				q(`histogram_quantile(0.99, sum by (le, instance) (rate(ruralz_control_crd_conversion_duration_seconds_bucket`+rateWindow+`)))`, "{{instance}}")).
				withDescription("From a request's arrival to its answer, its wait for a turn included. The API server waits 30 s."),
			ts("Process configuration", unitShort,
				q(`max by (instance, digest) (ruralz_control_config_info) > 0`, "{{instance}} {{digest}}"),
				q(`sum by (instance, result) (increase(ruralz_control_config_reloads_total`+rateWindow+`))`, "reload {{result}} {{instance}}")).
				withDescription("The digest of the file each replica applies, which differs between replicas until all have reloaded, and the reloads. A regional relay has a file of its own."),
			ts("Retired replicas", unitShort,
				q(`max by (instance) (ruralz_control_retired_info)`, "{{instance}}")).
				withDescription("1 on a replica that serves no more because a restored deployment replaced its own."),
		},
	}
}
