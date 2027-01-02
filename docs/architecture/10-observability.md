# Observability

## Summary

This document fixes how Ruralz Gateway and Ruralz Control report what they do: metrics, spans with W3C Trace Context propagation, logs, AI telemetry on the OpenTelemetry `gen_ai` conventions, Grafana dashboards, alerts, SLOs, debugging tools, and cardinality and overhead budgets. Telemetry is OpenTelemetry-first ([ADR-0018](../adr/0018-telemetry-opentelemetry-prometheus-exporter.md)), never blocks a request and carries no secrets. It carries no payloads either, except the prompts and completions of an `AIModel` that opts in ([Content capture](#content-capture)). Operators and contributors read it before wiring collectors or adding instruments.

## Scope and non-goals

In scope: every metric, span and log record `ruralzd` and `ruralz-control` emit, with budgets, Grafana dashboards, alerts, SLOs and debugging tools. "Pack 8.7" names a [foundation pack](../_meta/foundation-pack.md) section. Of the [Configuration model](02-configuration-model.md), telemetry reads only four `Gateway.spec.telemetry` fields (`otlp.endpoint`, `otlp.tls`, `traceSampling`, `accessLog.when`) and `AIModel.captureContent`; other settings are [Open questions](#open-questions).

Non-goals: storing or querying telemetry (the operator's Collector and stores); time series in Ruralz Console; and the admin endpoint list, owned by [Data plane](03-data-plane.md#admin-endpoints).

## Observability principles

P10 requires OpenTelemetry signals and a metric for every degraded state; P3 forbids request-path coordination ([Vision and positioning](../vision/01-vision-and-positioning.md#principles)). Every component MUST follow these rules.

| ID | Rule | Consequence |
|---|---|---|
| O1 | OpenTelemetry first: traces and metrics through the OpenTelemetry Go SDK, logs through `log/slog` and the `otelslog` bridge ([ADR-0018](../adr/0018-telemetry-opentelemetry-prometheus-exporter.md)) | One layer feeds OTLP and `/metrics` |
| O2 | Telemetry never blocks, slows or fails a request | Bounded span and log queues drop with a counter (TB-12); only the audit export, across its own boundary TB-14, lags instead |
| O3 | Every degraded state is a metric | `ruralz_node_degraded_info` with a fixed `reason` |
| O4 | No secrets, credentials or payloads in any signal, except captured AI content | No resolved secret, credential header, query string (`url.full`, `url.query`) or body reaches a signal or `/tap` (threat T9, [Security and identity](08-security-and-identity.md)); prompts and completions reach spans only where an `AIModel` opts in ([Content capture](#content-capture)). Of a GraphQL operation the type and the name alone reach the [spans](#span-model) |
| O5 | Bounded cardinality | Label values are Revision-bounded names or enumerations admitted at compile time, except Plugin guest event names ([Cardinality budget](#cardinality-budget)) |
| O6 | One correlation key | (`trace_id`, server `span_id`) links logs, spans and exemplars; `requestId` carries the trace ID ([Data plane](03-data-plane.md#error-response-format)); the span ID is OQ-observability-13 |
| O7 | Pay only for what is attached or sampled | Unsampled requests create no spans; `/tap` without a subscriber costs one atomic load |
| O8 | Self-hosted and air-gapped | No phone-home; the FIPS build (Planned (M5)) emits the same signals (P1) |

The Go SDK's traces, metrics and, since v1.47.0, its Logs API and SDK are stable ([source](https://github.com/open-telemetry/opentelemetry-go/blob/main/README.md)) ([source](https://github.com/open-telemetry/opentelemetry-go/releases/tag/v1.47.0)); logs keep the `slog` bridge, which feeds the stable SDK. `/metrics` is the OpenTelemetry Prometheus exporter on a private `client_golang` registry, golden-tested for identical names; only `internal/telemetry` and `internal/testkit/otlpsink` import OpenTelemetry ([ADR-0018](../adr/0018-telemetry-opentelemetry-prometheus-exporter.md)).

Metric values live in Ruralz-owned aggregates, not SDK synchronous instruments, kept by name across Hot Reloads and read by both exporters through one external producer, so each operation aggregates once and Ruralz ends series. A label set is hot by reach, when every request on a Node may record into it, whatever its label kind. Hot label sets shard into S = min(`GOMAXPROCS` at start, 8) stripes (target) padded to 64-byte cache lines, chosen at compile time within caps (target):

- listener-scoped and enumeration-only families: at most 1,000 counter or gauge series and 64 histogram label sets (target);
- label sets of Gateway-scoped Policies, which every Route inherits (five in the [Configuration model worked example](02-configuration-model.md#worked-example)), bounded by Gateway Policies × Phases: at most 1,024 counter series and 256 histogram label sets (target); the `ruralz_plugin_*` ones never shard, since each Phase call of a Plugin already takes its instance pool's lock;
- the `ruralz_http_requests_total` and `ruralz_http_request_duration_seconds` label sets of the first 1,000 admitted Routes, and the `ruralz_upstream_attempts_total` and `ruralz_upstream_attempt_duration_seconds` label sets of the first 1,000 admitted Upstreams, one 64-byte line per stripe holding up to eight counters of one Route or Upstream (its status classes); rarer error series stay unsharded (target).

The stripe is assigned round robin per connection at accept, offset by the stream ID when multiplexed, and kept in the pooled request context; no runtime internal is read. Other label sets use one unpadded atomic per value. A histogram `_sum` is an integer (nanoseconds for `fast`, microseconds for `request` and `control`, bytes, or millionths for `ratio`) added with `atomic.AddUint64`, so no float compare-and-swap loop runs on the request path; collection adds each stripe's delta since the previous collection, modulo 2^64, to a float64 total, so a wrap never shows.

At most one collection is in flight per process. The OTLP periodic reader and every `/metrics` scrape that arrives meanwhile share it, a result is reused for up to 1 s (target), and the next collection reuses the pooled structure of the last once its readers finish. `/metrics` encodes from that collection into a pooled 64 KiB buffer (target) flushed chunk by chunk; at most 4 scrapes encode at once (target), a fifth waits up to 10 s (target) and then gets 503, and a scrape still writing after 10 s (target) is cut off. Memory therefore does not grow with the number of scrapers.

### Telemetry pipeline

A Node pushes OTLP only when `Gateway.spec.telemetry.otlp.endpoint` is set; otherwise `/metrics` on 9901 still serves metrics, logs go to stdout as JSON lines, and trace context propagates without spans. OTLP across TB-12 MUST use TLS ([System overview](01-system-overview.md)) until OQ-security-and-identity-29 rewords TB-12; an `https` collector is verified with `telemetry.otlp.tls`, or against system roots without it ([Configuration model](02-configuration-model.md#gateway)). A cleartext endpoint, same-host included, breaks TB-12: the Node still exports, reports a cleartext `telemetry` hop and raises `cleartext_hop` (loopback exception: OQ-observability-20). Ruralz Control takes OTLP settings from process configuration (OQ-observability-11) and serves `/metrics` on 9902. Spans and logs pass through Ruralz bounded queues that never block, counting `queue_full`; a worker calls the SDK exporter, counting `export_error` per record of a failed batch. Log records reach stdout and the OTLP log queue independently, so a blocked stdout never stops OTLP log export and a failing collector never stops stdout ([Process logs](#process-logs)).

Spans, metrics and logs share one OTLP/gRPC connection. Metrics are pushed every 15 s (target) from the collection `/metrics` reads. The log queue holds at most 8,192 records and 4 MiB (target) and exports batches of 512 records, or what it holds every 1 s (target). Spans leave in batches of the same size and rhythm; a batch whose spans hold more than about 1 MiB of [captured AI content](#content-capture) goes out in several messages (target), since a gRPC server refuses one of more than 4 MiB unless it is told otherwise ([source](https://pkg.go.dev/google.golang.org/grpc#MaxRecvMsgSize)). One export attempt is bounded by 10 s and retried from 1 s up to 5 s apart for up to 10 s (target). When one signal's exports have failed continuously for longer than one push interval, the Node raises `telemetry_export_failing`, logging each failing signal at WARN at most once per interval; the reason clears when every failing signal has exported again. An activation that changes the endpoint or `telemetry.otlp.tls` builds the new connection off the request path, swaps it in and closes the old one within 5 s (target); other activations keep the connection. At the end of a [Drain](../operations/02-zero-downtime-upgrades-and-hot-reload.md#drain-timeline-defaults) the Node exports what is left before it exits, for which it has 1 s (target) at least, whatever the State Store does. The SDK reads no `OTEL_*` variable ([ADR-0018](../adr/0018-telemetry-opentelemetry-prometheus-exporter.md)) and reports its own errors as rate-limited WARN records instead of on stderr.

*Figure 1: telemetry pipeline to OpenTelemetry collectors and stores; dashed edges are optional.*

```mermaid
flowchart LR
    subgraph nodes["Ruralz Gateway (ruralzd) Nodes"]
        agg["Ruralz aggregates and OTel SDK traces"]
        slog["slog with otelslog bridge"]
        adm["Admin 9901: /metrics and /tap"]
    end
    subgraph ctl["Ruralz Control (ruralz-control)"]
        csdk["Ruralz aggregates, OTel SDK and slog"]
        cadm["Admin 9902: /metrics"]
        aud["Audit export from the leader"]
    end
    col["OpenTelemetry Collector run by the operator"]
    scr["Prometheus-compatible scraper"]
    ship["Log shipper reading stdout"]
    ms["Metrics store"]
    ts["Trace store"]
    ls["Log store"]
    graf["Grafana dashboards from the Ruralz pack"]
    alert["Alerting with SLO burn-rate rules"]
    tap["ruralz dev tap"]
    agg -->|"OTLP over TLS (TB-12)"| col
    slog -->|"OTLP logs"| col
    slog -->|"JSON lines on stdout"| ship
    csdk -->|"OTLP"| col
    aud -.->|"OTLP logs, lag instead of drop"| col
    scr -->|"scrape"| adm
    scr -->|"scrape"| cadm
    col --> ms
    col --> ts
    col --> ls
    scr --> ms
    ship --> ls
    graf --> ms
    graf --> ts
    graf --> ls
    ms --> alert
    tap -.->|"token or mTLS"| adm
```

Resource attributes are `service.name`, `service.version`, `service.instance.id` (`node.id` or replica) and, in Control mode, `ruralz.cluster` and `ruralz.environment`, never the active Revision. Providers rebuild once after each Enrollment, whose `node.id` a re-enrollment changes; aggregates, queues and the collector connection carry over, so counters never reset.

```yaml
apiVersion: ruralz/v1beta1
kind: Gateway
metadata:
  name: edge
spec:
  listeners:
    - name: http
      protocol: http
      port: 8080
  admin:
    port: 9901                      # /metrics, /tap, /debug/* (token or mTLS)
  telemetry:
    otlp:
      endpoint: ${OTEL_EXPORTER_OTLP_ENDPOINT:-https://otel-collector.observability:4317}   # TLS per TB-12; http:// is a reported cleartext hop
    traceSampling: 0.01             # root ratio when no parent decision arrives
    accessLog:
      when: 'response.status >= 400 || response.code != "" || duration > duration("1s")'   # CEL; errors and slow requests only
```

## Metrics catalog

### Naming and label rules

- Names follow `ruralz_<component>_<name>_<unit>` (pack 2): base units, a counted noun for gauges, `total` for counters, `ratio` for fractions, `info` for 1-or-0 gauges. Instruments register UCUM units; `/metrics` MUST NOT append suffixes.
- `route`, `upstream`, `policy`, `plugin` and `listener` are resource or listener names (`route="_unmatched"` without a match); `tool` is the name that an `ai.mcp` Policy gives a tool; `phase` is a Phase; `code` a registered `RZ` code; `status_class` `1xx` to `5xx`, so a request whose client went away before any response, which has no status, counts in no `status_class` series; `protocol` `http1`, `http2`, `sse`, `grpc`, `graphql`, `websocket`, `http3`, or `kafka`, `nats` or `mqtt` for a [message that is a request](07-multi-protocol.md#a-message-as-a-request) (Planned (M4: Event ingress)). The `listener` of such a message is the event source or the MQTT listener that it came from, and the connection of a device counts under `mqtt`, over TLS too: an `mqtt` or `mqtts` listener has the label sets of this `protocol` alone, and no other listener has them. A request that a Node publishes to a broker counts as any other, under the HTTP version of its client. A request whose response is an event stream with content counts under `sse`, whatever HTTP version carries it and also when a gate buffered it. A gRPC, gRPC-Web or Connect call counts under `grpc`, with the `status_class` of the HTTP status that its gRPC status stands for ([Status mapping](07-multi-protocol.md#status-mapping)), or `2xx` once a stream has its response headers. Where a Route [transcodes](07-multi-protocol.md#httpjson-transcoding-and-reflection), what the client sent decides, a request with the HTTP status of its response or a call. A request on a Route that takes GraphQL operations from its clients counts under `graphql`, a refused one too, but any answer in an event stream under `sse`: that of a subscription, and that of a [client of events alone](07-multi-protocol.md#clients-of-events-alone), with its status 200. A WebSocket session on such a Route is one request under `graphql`, whatever its operations, which count in `ruralz_graphql_session_operations_total`. Of the other requests on GraphQL Routes, one that is refused before its Route is found, and one of a Route with a [fixed operation](07-multi-protocol.md#fixed-operations), whose clients speak plain HTTP, count under their HTTP version. Other labels are enumerations in their row or a named registry.
- Never a label: Consumer, credential, client address, HTTP method, path, query, host, trace ID, `node.id` or any user-supplied string other than Plugin guest event names (O5). Tier is allowed (Bundle-bounded).
- The stream of an AI Route counts as an event stream in every framing of a model API, newline-delimited JSON and the AWS event stream included.
- Histograms use five sets of 13 boundaries (16 series per label set); every SLO threshold is a boundary:

```yaml
fast:    [0.00001, 0.000025, 0.00005, 0.0001, 0.00015, 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.1]  # s, in-Node work
request: [0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 60]   # s, requests, attempts, handshakes, Raft commits
control: [0.01, 0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 30, 60, 120, 3600]          # s, activations, sessions, Rollouts, AI requests
bytes:   [64, 256, 1024, 4096, 16384, 65536, 262144, 1048576, 4194304, 16777216, 67108864, 268435456, 1073741824]
ratio:   [0.5, 0.75, 0.9, 0.95, 0.98, 0.99, 1, 1.01, 1.02, 1.05, 1.1, 1.25, 1.5]  # estimate divided by actual
```

### Ruralz Gateway metrics

The `ruralz_ingress_*` and `ruralz_mqtt_*` metrics are Planned (M4: Event ingress). A CI check fails when a `ruralz_*` name or a `ruralz_node_degraded_info` reason under `docs/architecture/` is missing from this catalog.

| Metric | Type | Unit | Labels | Meaning or values |
|---|---|---|---|---|
| `ruralz_http_requests_total` | Counter | requests | `route`, `status_class` | Includes sessions |
| `ruralz_http_listener_requests_total` | Counter | requests | `listener`, `protocol`, `status_class`, `origin` | SLI of SLO-GW-1 |
| `ruralz_http_node_responses_total` | Counter | responses | `code` | Node-generated responses |
| `ruralz_http_request_duration_seconds` | Histogram, request | seconds | `route` | Unary exchange |
| `ruralz_http_session_duration_seconds` | Histogram, control | seconds | `listener`, `protocol` | Lifetime of a session, an event stream or a gRPC call whose messages stream, from the start of its request, which then records no `ruralz_http_request_duration_seconds` |
| `ruralz_http_gateway_duration_seconds` | Histogram, fast | seconds | `listener` | SLI of SLO-GW-2, SLO-GW-3 |
| `ruralz_http_gateway_duration_skipped_total` | Counter | requests | `reason` | clock_anomaly |
| `ruralz_http_request_body_bytes`, `ruralz_http_response_body_bytes` | Histogram, bytes | bytes | `listener` | Body sizes, that of a request as the client sent it, whatever a Policy made of it. That of the answer to a [message](07-multi-protocol.md#a-message-as-a-request) is 0, since nobody gets it, Planned (M4: Event ingress) |
| `ruralz_http_active_requests` | Gauge | requests | `listener` | In flight |
| `ruralz_listener_open_connections` | Gauge | connections | `listener`, `protocol` | Open connections; `http1` until a connection is known to speak HTTP/2 (ALPN `h2` or the h2c preface); a QUIC connection is `http3` from its first packet on |
| `ruralz_listener_connections_total` | Counter | connections | `listener`, `protocol`, `result` | accepted, tls_failure, refused; once per connection, accepted with its protocol once known, and `http1` before it is known, so every tls_failure and refused of a TCP connection counts under `http1`; every result of a QUIC connection counts under `http3`, a refusal once however many packets the client sends within 1 s (target). Every result of a connection to an `mqtt` or `mqtts` listener counts under `mqtt`, where one over `mqtt.maxConnections` is refused too |
| `ruralz_listener_tls_handshake_duration_seconds` | Histogram, request | seconds | `listener` | TLS handshake; the QUIC handshake, from the client's first packet to its end |
| `ruralz_mqtt_connections` | Gauge | connections | `listener`, `version` | 3.1.1, 5.0: the devices that are signed in, by the version of MQTT that they speak. Only an `mqtt` or `mqtts` listener has the label sets of this metric and of the next two |
| `ruralz_mqtt_connects_total` | Counter | connects | `listener`, `version`, `result` | Each CONNECT in one of these versions once, by its [answer](07-multi-protocol.md#mqtt-listeners): accepted; denied, by the Policy of `mqtt.authentication`; unavailable, where nobody could decide or the Node had no room; invalid, which MQTT does not allow, or which asks for what a Node does not have; lost, where the device left or took too long. A connection that never named such a version is in `ruralz_listener_connections_total` alone |
| `ruralz_mqtt_disconnects_total` | Counter | disconnects | `listener`, `reason` | Each connection of a signed-in device once, by its [end](07-multi-protocol.md#mqtt-listeners): disconnected by the device; lost, without a word of it; invalid, over a packet that it may not send; taken_over by its next connection; revoked, withdrawn (the credential is none any more, as after a rotation), expired, superseded by a Revision that changed what signed it in; resend, over a message that MQTT 3.1.1 can refuse in no other way; shutdown; fault, over a [fault of the Node](03-data-plane.md#goroutines) |
| `ruralz_filter_duration_seconds` | Histogram, fast | seconds | `policy`, `phase` | One Filter or Plugin call |
| `ruralz_filter_short_circuits_total` | Counter | responses | `policy`, `phase`, `status_class` | Policy responses |
| `ruralz_filter_failures_total` | Counter | failures | `policy`, `phase`, `mode` | open, closed |
| `ruralz_auth_decisions_total` | Counter | decisions | `policy`, `result`, `code` | allow, deny |
| `ruralz_auth_jwks_age_seconds`, `ruralz_auth_upstream_token_age_seconds` | Gauge | seconds | `policy` | Key age; the age of the `auth.upstream-oauth2` token or `auth.upstream-sigv4` keyless credentials a request used |
| `ruralz_auth_upstream_refresh_failures_total` | Counter | failures | `policy` | Failed token and keyless credential fetches |
| `ruralz_auth_basic_refusals_total` | Counter | refusals | `cause` | queue, create, delay, source: `auth.basic` attempts the Node-wide throttle refused before any hash ([Pre-authentication throttling](08-security-and-identity.md#pre-authentication-throttling)) |
| `ruralz_security_cleartext_hops` | Gauge | hops | `hop` | client, upstream, state_store, telemetry, admin |
| `ruralz_ratelimit_decisions_total` | Counter | decisions | `policy`, `result` | allow, deny_local, deny_global, fail_open, fail_closed (503 under `closed`), allow_local (admitted by a local-only entry or a `localOnly` Policy, without GCRA) ([ADR-0008](../adr/0008-rate-limiting-local-bucket-and-gcra.md)) |
| `ruralz_ratelimit_bucket_evictions_total` | Counter | entries | `policy`, `segment` | Local keys evicted, by key-table segment: main (keys with buckets or a GCRA answer), local_only (first-seen keys past the budget) |
| `ruralz_quota_decisions_total` | Counter | decisions | `policy`, `result` | allow, deny, no_quota, fail_open, fail_closed (503 under `closed`); a Policy that takes an earlier Policy's decision for a counter already charged counts that decision |
| `ruralz_cache_requests_total` | Counter | requests | `route`, `result` | hit, miss, bypass, stale, stale_error, coalesced (a miss that reused a concurrent miss's fetch); GET and HEAD requests only, a range answer (206, or 416 `RZ-RT-026`) or client-validation 304 counting as hit; none that runs a fixed GraphQL mutation |
| `ruralz_cache_store_skipped_total` | Counter | stores | `policy`, `reason` | size_limit, buffer_budget, memory ([Traffic management and resilience](09-traffic-management-and-resilience.md#response-caching)); size_limit also when an entry's header blocks and saved request alone pass 128 KiB (target), buffer_budget also when the encoded entry finds no room |
| `ruralz_cache_revalidations_total` | Counter | revalidations | `route`, `result` | refreshed, ended, kept, skipped: background revalidations by outcome, on the Route that queued them |
| `ruralz_cache_revalidation_drops_total` | Counter | revalidations | `reason` | queue_full, queue_wait, partitions_full: background revalidations the Node dropped for its full queue, a queue wait or its tracked-partition cap |
| `ruralz_upstream_attempts_total` | Counter | attempts | `upstream`, `status_class`, `error` | none, connect, timeout, reset, tls, and of a broker refused; attempts the caller canceled are not counted, nor is one that lost to the other of a [hedged](09-traffic-management-and-resilience.md#hedging) leg; a bulkhead wait that expired counts as timeout |
| `ruralz_upstream_attempt_duration_seconds` | Histogram, request | seconds | `upstream` | Connect to last byte |
| `ruralz_upstream_retries_total`, `ruralz_upstream_retry_budget_exhausted_total` | Counter | retries | `upstream` | Made, [hedges](09-traffic-management-and-resilience.md#hedging) among them; skipped |
| `ruralz_upstream_hedges_total` | Counter | hedges | `upstream`, `result` | won, lost: each [hedge](09-traffic-management-and-resilience.md#hedging) that went out, won where its leg took the answer of the hedge; no label set for the Upstream of a broker |
| `ruralz_upstream_breaker_state_info` | Gauge | info | `upstream`, `state` | closed, open, half_open |
| `ruralz_upstream_ejections_total` | Counter | ejections | `upstream`, `reason` | passive, active. This metric and the next two have no label set for the Upstream of a broker, among whose addresses no balancer chooses |
| `ruralz_upstream_healthy_endpoints` | Gauge | endpoints | `upstream` | Eligible Endpoints |
| `ruralz_upstream_probes_skipped_total` | Counter | probes | `upstream` | Active health probes skipped for lack of probe slots |
| `ruralz_upstream_degraded_info` | Gauge | info | `upstream`, `reason` | panic, discovery_stale, balancer_budget, and broker_unreachable |
| `ruralz_upstream_cel_errors_total` | Counter | errors | `upstream`, `field` | hashKey, retryOn, failureWhen; when: the condition of a candidate of an `AIModel`, which the request then passes over ([Model routing](06-ai-llm-gateway.md#model-routing)); topicExpression, key, headers, messageId: an expression of a [message](07-multi-protocol.md#publishing-from-http) that fails, or whose result the message cannot take, and so ends its request |
| `ruralz_upstream_pool_connections` | Gauge | connections | `upstream`, `state` | idle, active; every connection to a broker counts as active |
| `ruralz_upstream_unconfirmed_messages` | Gauge | messages | `upstream` | Messages that wait for the confirmation of a broker, at most 1,024 for each Upstream (target) ([Connections to brokers](07-multi-protocol.md#connections-to-brokers)); only the Upstream of a broker has the label set |
| `ruralz_upstream_token_age_seconds` | Gauge | seconds | `upstream` | Age of the access token or the keyless AWS credentials that the last sign-in at a broker used; only an Upstream whose credentials the Node fetches has the label set |
| `ruralz_upstream_token_refresh_failures_total` | Counter | failures | `upstream`, `reason` | Failed fetches of these: secret, connect, timeout, denied, unavailable, invalid; `RuralzBrokerCredentialRefresh` tickets on each |
| `ruralz_upstream_mirrors_total` | Counter | mirrors | `route`, `upstream`, `result` | sent, dropped, failed: each sampled copy of a Route's request to a mirror Upstream ([Mirroring](09-traffic-management-and-resilience.md#mirroring)) |
| `ruralz_state_call_duration_seconds` | Histogram, fast | seconds | `op`, `zone` | SLI of SLO-GW-5, `zone="same"` calls only |
| `ruralz_state_calls_total` | Counter | calls | `op`, `result` | ok, error, timeout, skipped |
| `ruralz_state_ops_total`, `ruralz_state_writes_dropped_total` | Counter | operations, writes | `kind` | In round trips; post-commit writes dropped: a full class, an open breaker, a failed invalidation retry, the Drain flush |
| `ruralz_state_write_queue_items` | Gauge | items | none | Queue depth |
| `ruralz_state_inflight_calls` | Gauge | calls | none | State Store calls in flight, at most 8,192 per Node (target) ([Scalability](11-scalability-and-distributed-state.md#per-node-limits)) |
| `ruralz_plugin_call_duration_seconds`, `ruralz_plugin_call_overhead_seconds` | Histogram, fast | seconds | `policy`, `phase` | Each call that reached the guest: whole call; host time around the guest call, SLI of SLO-GW-4 |
| `ruralz_plugin_pool_wait_seconds` | Histogram, fast | seconds | `policy` | Instance wait, one that ran out of time included |
| `ruralz_plugin_failures_total` | Counter | failures | `policy`, `code` | The `RZ-PLG` or `RZ-STS` code of each failed call, one that never reached the guest included (`RZ-PLG-004`, `RZ-PLG-005`, `RZ-PLG-009`), and `RZ-PLG-008` of each failed background instantiation, in every Policy of the pool; a call its request ended counts nothing |
| `ruralz_plugin_pool_instances` | Gauge | instances | `policy`, `state` | idle, busy: the instances of the Policy's pools, that of a replaced version included until its last snapshot is freed; one of a proxy-wasm filter is busy while it has a request; Policies that share a pool each show it |
| `ruralz_plugin_memory_reserved_bytes` | Gauge | bytes | `plugin` | Linear memory the Plugin's instances reserve against the Node cap; a pool that Policies of several Plugins share counts once, under the Plugin first by name |
| `ruralz_plugin_guest_events_total` | Counter | events | `policy`, `name` | Guest `metric_add`, or the counters of a proxy-wasm filter ([Host functions of a filter](05-wasm-plugin-system.md#host-functions-of-a-filter)), at most 16 names (target); a name's series starts with its first call |
| `ruralz_plugin_guest_logs_total` | Counter | lines | `policy`, `result` | Guest log lines: written, truncated (written, cut at the message limit), dropped past the call's or the Policy's limit ([Default limits](05-wasm-plugin-system.md#default-limits)). What one write of a proxy-wasm filter has past it counts as one line ([Host functions of a filter](05-wasm-plugin-system.md#host-functions-of-a-filter)) |
| `ruralz_sse_buffered_total` | Counter | responses | `route` | SSE buffered for a gate, once per request as the gate begins to read, whatever becomes of the stream; only a Route whose effective chain or Upstreams hold a response-body gate has the label set |
| `ruralz_graphql_session_operations_total` | Counter | operations | `route`, `result` | The operations that clients ask for on [GraphQL sessions](07-multi-protocol.md#operations-of-a-session), each once at its end: completed, with errors of its services too; refused before a service was asked; failed from then on; canceled by its client or by the end of its session. Only a Route on which clients can begin such a session has the label sets |
| `ruralz_graphql_session_operation_duration_seconds` | Histogram, control | seconds | `route`, `type` | From the client's message to the end of its operation, for all of these but the refused ones: query, mutation, subscription |
| `ruralz_ingress_messages_total` | Counter | messages | `listener`, `protocol`, `result` | Every message once, by its [end](07-multi-protocol.md#how-a-message-ends): done, dead_letter or skip for an event source, or dropped for one of an MQTT broker that is too large to be read, so that nobody gets it. One that goes back to its broker has not ended. For a device: accepted, refused (told so, or cut off so that it sends the message again) or dropped (it never learns of it) ([MQTT listeners](07-multi-protocol.md#mqtt-listeners)) |
| `ruralz_ingress_lag_messages` | Gauge | messages | `listener`, `protocol` | Messages that [wait at the broker](07-multi-protocol.md#limits-of-an-event-source) of an event source and that no Node of the source is done with. With `kafka` each Node counts the partitions that it has, so a dashboard adds the Nodes up; with `nats` every Node says the same number, so it takes the greatest. No series with `mqtt`, whose brokers do not say how many wait, nor while the source cannot read or the broker has not said a number for 20 s (target) |
| `ruralz_ingress_holds_total` | Counter | holds | `listener`, `protocol` | Messages of an event source that began to wait for room, by backpressure of the Node or of what is behind it, a dead letter that waits for its Upstream included |
| `ruralz_ingress_held_messages` | Gauge | messages | `listener`, `protocol` | Messages that wait so now |
| `ruralz_ingress_paused_partitions` | Gauge | partitions | `listener`, `protocol` | Paused by poison messages, or by dead letters that were refused for good; a source of NATS or MQTT counts as one; `RuralzEventSourcePaused` tickets on it, and [How a message ends](07-multi-protocol.md#how-a-message-ends) tells how to find the message and what to do about it |
| `ruralz_ingress_hold_expiries_total` | Counter | holds | `listener`, `protocol` | Holds after which a message went back to its JetStream stream, for a Node with more room |
| `ruralz_config_revision_info` | Gauge | info | `revision`, `role` | active, lkg |
| `ruralz_config_activations_total` | Counter | activations | `result`, `code` | activated, rejected; a rejected file-mode load counts once with its first error's code, parse and schema stages included, and a load that renders the active digest counts nothing |
| `ruralz_config_activation_duration_seconds` | Histogram, control | seconds | `stage`, `size_class` | SLI of SLO-GW-6 |
| `ruralz_config_retired_snapshots` | Gauge | snapshots | none | Pinned retired |
| `ruralz_config_engine_memory_bytes` | Gauge | bytes | none | The active snapshot's distinct `authz.opa` and `authz.cedar` engines: estimated compiled memory ([OPA and Cedar schemas](08-security-and-identity.md#opa-and-cedar-schemas)) |
| `ruralz_config_engine_entities` | Gauge | entities | none | The active snapshot's distinct `authz.cedar` engines: Cedar entities |
| `ruralz_snapshot_retirement_ended_total` | Counter | requests | none | Ended by `RZ-RT-014` |
| `ruralz_config_secret_rotation_failures_total` | Counter | failures | `provider` | env, file, kubernetes, vault |
| `ruralz_node_degraded_info` | Gauge | info | `reason` | [Degraded states](#degraded-states) |
| `ruralz_node_buffered_bytes` | Gauge | bytes | none | Of `limits.maxBufferedBytes` |
| `ruralz_node_detached_seconds`, `ruralz_node_revocation_mark_age_seconds` | Gauge | seconds | none | Since Control Stream loss; age of the newest revocation high-water mark, or time without one, and 0 on a file-mode Node |
| `ruralz_node_control_stream_reconnects_total` | Counter | reconnects | `result` | success, failure |
| `ruralz_runtime_goroutines`, `ruralz_runtime_heap_bytes`, `ruralz_runtime_gc_cycles_total` | Gauge; Counter for cycles | goroutines, bytes, cycles | none | Live goroutines, live heap, GC cycles |
| `ruralz_runtime_gc_cpu_seconds_total`, `ruralz_runtime_allocations_total` | Counter | seconds, objects | none | GC CPU time (`/cpu/classes/gc/total:cpu-seconds`) and heap allocations (`/gc/heap/allocs:objects`), for the GC share of Node CPU and the allocation rate |
| `ruralz_telemetry_spans_total`, `ruralz_telemetry_spans_dropped_total` | Counter | spans | `reason` when dropped | Offered to export; queue_full, export_error |
| `ruralz_telemetry_traces_unsampled_total` | Counter | traces | `reason` | rate_cap_root, rate_cap_parent |
| `ruralz_telemetry_logs_total`, `ruralz_telemetry_logs_dropped_total` | Counter | records | `stream`; `sink` and `reason` when dropped | access, process; stdout, otlp, each sink counting a record it loses once; queue_full, export_error |
| `ruralz_telemetry_access_log_cel_errors_total` | Counter | errors | none | `Gateway.spec.telemetry.accessLog.when` runtime errors; each still writes its entry |
| `ruralz_telemetry_folded_label_sets` | Gauge | label sets | `instrument` | Folded into `_overflow` |
| `ruralz_telemetry_series` | Gauge | series | `state` | live, retiring |
| `ruralz_tap_events_dropped_total` | Counter | events | none | Slow `/tap` subscribers |

`origin` is `upstream`, `node`, or `dependency` for Node-generated Upstream or `AIProvider` failures (`RZ-UP` codes, `RZ-AI-004`, `RZ-AI-005`, `RZ-AI-013`). `stage` is verify, plugin_compile, compile, swap or total; `size_class` is le1000, le10000 or gt10000 Routes. `op` is gcra, quota, budget, cache_get, semantic_get, plugin_get or plugin_incr (a Plugin's `state_get` and `state_incr`), script_multi (merged consumptive calls), pipeline (a read batch, pack 8.7 rule 3), or a write kind: cache_set, semantic_set, cache_invalidate, refund, settle or plugin_incr (a Plugin's `onLog` write). `kind` is a write kind for dropped writes, any single-operation `op` otherwise. `zone` is same, cross or unknown: the zone of the server a call went to, from its connection's `stateStore.zones` or `stateStore.cache.zones`, compared with the Node's `RURALZ_ZONE` ([State client](11-scalability-and-distributed-state.md#state-client-and-rz-sts-error-codes)).

Both binaries read `ruralz_runtime_*` from `runtime/metrics` (SDK names: OQ-observability-15). The Plugin names and reasons follow [WASM plugin system](05-wasm-plugin-system.md#observability); `ruralz_plugin_call_overhead_seconds`, the SLI of SLO-GW-4, spans instance checkout to guest entry and guest return to call end.

The gauges of an `ai` Upstream add up its candidates, each of which has an Endpoint, connections and a breaker of its own ([Model routing](06-ai-llm-gateway.md#model-routing)). Each state of `ruralz_upstream_breaker_state_info` therefore counts the candidates whose breaker is in it.

A `kafka`, `nats` or `mqtt` Upstream has no Endpoints that the Node balances or probes, so it is in no `ruralz_upstream_healthy_endpoints`, `ruralz_upstream_ejections_total` or `ruralz_upstream_probes_skipped_total` series. Its connections to brokers are the active ones of `ruralz_upstream_pool_connections`.

An attempt of a message is a request in every signal, Planned (M4: Event ingress): it counts in the request metrics, by the status that it ended with, has a trace and gets an access log record. Only one that ends in backpressure of an event source counts in none of them and gets no record, since the same message comes again: it is a hold, so a topic that waits for room spends nothing of the budget of SLO-GW-1.

### Gateway-added time

`ruralz_http_gateway_duration_seconds` is wall-clock time minus the union of excluded sections: client reads and writes, upstream I/O, State Store round trips and declared remote calls (pack 8.7 rule 6). Upstream I/O is time blocked on the Upstream (pooled-connection wait, dial, TLS, awaiting headers, blocked body reads and writes); Filters and copy work during a leg stay gateway-added. The Upstream layer marks each attempt's round trip, that of a [hedge](09-traffic-management-and-resilience.md#hedging) until its leg ends, and each read of a leg's response body, the drain of a retried response included; its bulkhead wait and retry backoff stay gateway-added. The driver of the State Store marks each round trip that a Policy waits for, up to the reply or the timeout; the `memory` driver makes none, so its time stays gateway-added, and `state_store_duration` is 0. A declared remote call is marked while the request waits for it: the fetch of an upstream credential that the Node does not hold ([Upstream authentication](08-security-and-identity.md#upstream-authentication)) and the call of an `ai.semantic-cache` or `ai.guardrail` Policy to its `AIProvider`. Unary exchanges end at the last byte, `text/event-stream` responses at header commit; sessions and gRPC calls whose messages stream are not measured. The access log reuses it, within the Metrics CPU budget, and SLO-GW-2 and SLO-GW-3 read it ([SLO definitions](#slo-definitions)).

The union takes constant space, however many sections or chunks a request has. One 64-bit word per request packs an excluded depth (16 bits) and the start of the current excluded run (48 bits of monotonic nanoseconds since request start, about 78 hours), updated by compare-and-swap:

1. Entering a section increments the depth; the 0-to-1 transition stores the run start.
2. Leaving it decrements the depth; the 1-to-0 transition adds the run to the request's excluded total with `atomic.AddInt64`.
3. The result is wall-clock time minus that total, read once where the gateway-added time of the request ends. What comes later, such as the reads and writes of an event stream or `onLog`, changes nothing any more.

One goroutine's sections never overlap, and parallel `aggregate` legs overlap only in the depth, so the union is exact with no cap and no lock; only the legs of one request share the word. A result below 0 or above wall-clock time is skipped and counted with reason `clock_anomaly`, the only use of `ruralz_http_gateway_duration_skipped_total`.

### Degraded states

| `reason` | Raised while |
|---|---|
| `detached` | The Control Stream is lost |
| `lkg_boot` | Booted Last-Known-Good; no source answered |
| `lkg_write_failed` | Last-Known-Good writes keep failing, or the artifact cache cannot take what a restart needs of the active Revision ([Data plane](03-data-plane.md#activation)) |
| `revision_signature_off`, `plugin_signature_off` | Revision or Plugin verification is `off` ([ADR-0017](../adr/0017-artifact-signing.md)) |
| `oci_sequence_mark_invalid` | The file-mode OCI sequence high-water mark, `${RURALZ_DATA_DIR}/lkg/sequence.json` ([Data plane](03-data-plane.md#last-known-good-files)), does not parse, carries an unknown `format` or names another Environment than the trust policy, so OCI pulls are refused |
| `plugin_pool_degraded` | A pool is degraded after `RZ-PLG-008` |
| `plugin_parked_bound_low` | A `state.*` Plugin pool's guaranteed parked bound is below 16 (target) |
| `plugin_memlimit` | Plugins are active and the Go runtime got no memory limit at start, from `GOMEMLIMIT` or the Node's cgroup, or one below the Plugin memory cap plus M_fix, K-5 of [Capacity planning](../operations/03-capacity-planning.md#coefficients) |
| `plugin_compiler_missing` | wazero's compiler does not run on this platform, so the Node activates no Revision with a Plugin ([ADR-0004](../adr/0004-wasm-runtime-wazero.md)) |
| `state_store_memory_fallback` | No State Store, Node count unknown |
| `state_store_memory_multi_node` | `memory` in a multi-Node Cluster (pack 8.8) |
| `state_store_unauthenticated` | A loopback `stateStore.url` carries no credentials; a non-loopback one is rejected with RZ-CFG-042 ([Security and identity](08-security-and-identity.md#transport-security)) |
| `state_store_breaker_open` | The State client breaker is open |
| `state_store_eviction_policy` | The State Store a `ratelimit` or `quota` Policy uses is not `noeviction`, or a `stateStore.cache` connection a `cache` Policy uses runs neither `noeviction` nor `volatile-ttl`. A connection that holds a Semantic Cache does not run `noeviction` |
| `semantic_cache_unsupported` | The State Store that holds a Semantic Cache has no vector commands, or a version below the floors of [Semantic Cache](06-ai-llm-gateway.md#semantic-cache) |
| `upstream_panic`, `discovery_stale` | An Upstream is in panic mode; keeps its last Endpoint set |
| `balancer_budget` | An Upstream fell back to weighted `random` at the 256 MiB balancer budget (target) |
| `broker_unreachable` | The Node has no connection to a broker of a `kafka`, `nats` or `mqtt` Upstream, or its sign-in is refused ([Connections to brokers](07-multi-protocol.md#connections-to-brokers)) |
| `event_source_down` | An event source takes no messages, or those of one topic or partition not: its broker is away or refuses the sign-in, the topic or stream is missing, its consumer is one that the Node cannot use, a batch of records does not fit `maxFetchBytes` or is damaged, or the Node has no room for those bytes ([Limits of an event source](07-multi-protocol.md#limits-of-an-event-source)); Planned (M4: Event ingress) |
| `probes_skipped` | More than 10% of active health probes skipped for 1 minute (target) |
| `cache_revalidation_saturated` | More than 10% of the Response Cache background revalidations offered over the last minute were dropped, `queue_full`, `queue_wait` or `partitions_full` (target); re-checked every second, so it clears once the share falls back; tickets |
| `header_limit_capped` | The header limit exceeds the process ceiling |
| `snapshot_ending_overdue` | A snapshot stays ending past the zero-pin bound of [Data plane](03-data-plane.md#configuration-snapshots-and-hot-reload), so no newer Revision activates; pages |
| `secret_rotation_failed`, `jwks_stale` | A secret rotation or JWKS fetch fails; the last value, if any, serves until it expires |
| `crl_stale` | An `auth.mtls` CRL is past its `nextUpdate`; the last CRL stays enforced ([Security and identity](08-security-and-identity.md#basic-and-mtls-schemas)) |
| `geoip_database_stale` | The last read of the `RURALZ_GEOIP_DATABASE_FILE` file failed or found no valid database, the last valid one, if any, serving; or an `authz.geoip` Policy is active while the Node has no valid database, so its requests fail closed with RZ-AUTH-015 ([Security and identity](08-security-and-identity.md#ip-filtering-and-geoip)) |
| `cleartext_hop` | `ruralz_security_cleartext_hops` is above 0; alerts only for `state_store`, `telemetry` and `admin` ([Alert rules](#alert-rules)) |
| `node_count_unknown` | A derived Rate Limit ceiling lacks the published Node count |
| `revocation_sequence_gap` | The Node cannot show that it holds every revocation of its Cluster: an update left a sequence out or did not verify, the newest high-water mark is older than 30 s (target), or the Node has been behind that mark for 30 s (target) ([Security and identity](08-security-and-identity.md#revocation)) |
| `revocation_write_failed` | Revocation entries of the signed feed cannot be stored under `${RURALZ_DATA_DIR}`: they are enforced, and a restart while detached would lose them |
| `revocation_file_stale` | The last read of the `RURALZ_REVOCATION_FILE` file failed or found no valid list, so the last valid one stays enforced |
| `telemetry_export_failing` | OTLP export fails past one interval |

File mode without a declared ceiling uses the full limit (pack 8.8), which is not degraded. [Failure matrix](09-traffic-management-and-resilience.md#failure-matrix) rows map to these reasons, call results, `fail_open`, `memory` store skips, dropped writes, bucket evictions, Upstream metrics and, for lost Nodes, `ruralz_control_cluster_nodes`; failover and Cell loss show only as call errors (OQ-observability-18).

## Tracing

### Propagation

Ruralz Gateway uses W3C Trace Context on every hop:

1. It extracts `traceparent` and `tracestate`; a valid `traceparent` parents the server span, otherwise a trace starts. For a message they are its headers or, in MQTT 5, its user properties, Planned (M4: Event ingress).
2. It decides sampling once: a valid parent's flag, else `Gateway.spec.telemetry.traceSampling` (default: OQ-observability-1, 0.01 assumed). Two per-Node token buckets admit sampled traces (target): root at 1,000 per second, parent at 500, bursts equal to rates, so client-forced sampling cannot starve root sampling. A request over its bucket is unsampled and counted, never dropped.
3. It injects `traceparent`, with its decision, and `tracestate` into every upstream leg, in the header fields of an HTTP or gRPC one and in the headers or user properties of a message to a broker.
4. It returns the trace ID as `requestId` in every problem document.

A valid `traceparent` is one field line in the W3C Trace Context format, outer spaces and tabs ignored ([source](https://www.w3.org/TR/trace-context/#traceparent-header-field-values)). Version `00` is exactly `00-<trace-id>-<parent-id>-<trace-flags>`, 55 characters, so any character after the flags, even a single `-`, makes it invalid; version `ff` is invalid, and a higher version is read on its first 55 characters when the next one is `-` or absent ([source](https://www.w3.org/TR/trace-context/#versioning-of-traceparent)). Trace and parent IDs are lowercase hex and not all zeros; flag bits other than sampled never make a value invalid and are never forwarded, as the injected `traceparent` is always version `00`, 55 characters, with flags `01` when sampled and `00` otherwise. Where the OpenTelemetry Go SDK's propagator reads values otherwise, Ruralz follows the specification: the SDK refuses a version `00` value with flags above `03` and accepts one followed by a single `-`, reading the 55 characters before it ([source](https://github.com/open-telemetry/opentelemetry-go/blob/v1.47.0/propagation/trace_context.go)).

Trace and span IDs, needed even unsampled, come from a lock-free per-connection random source. The root cap is twice the default rate at an assumed 50,000 requests per second per Node (hypothesis); at 15 spans per trace (Figure 2) both caps allow 22,500 spans per second (target). Untrusted clients' flags are OQ-observability-4. Baggage is never propagated.

Each Ruralz Control replica applies these rules, and two buckets of its own, to the requests of its [REST API](04-control-plane-and-gitops.md#api-summary) and the RPCs of the Control Stream. It samples every trace that starts there, since both are few. A follower that forwards a request to the leader sends its decision with its span as the parent, and the leader keeps that decision without a token from a bucket, so the request is one trace across the replicas. The trace ID is the ID of the request, sampled or not: every answer carries it in `X-Request-Id`, and every problem document as `requestId`. Ruralz Control sends no trace context to other systems, such as Git hosts and registries.

### Span model

A sampled request has a server span `<method> <route>` (`_OTHER` for methods outside RFC 9110 and PATCH) and children named per pack 2.

| Span | Kind | Created | Key attributes |
|---|---|---|---|
| Server span | SERVER | Once per request | HTTP conventions minus `url.full` and `url.query`; Route, listener, Revision, Consumer, Tier, `RZ` code; for a model call, the [virtual model and the candidates tried](#gen_ai-attributes-and-stability); for a GraphQL request the type and the name of its operation |
| `ruralz.route.match` | INTERNAL | Before `onRequestHeaders` | Matched Route or `_unmatched` |
| `ruralz.filter.<name>` | INTERNAL | Once per Policy Phase call | Type, Phase, outcome, `failureMode` applied, State Store `op` and duration |
| `ruralz.upstream.<name>` | CLIENT | Once per leg attempt | Attempt, Endpoint, status or error, composition step or [subgraph](07-multi-protocol.md#subgraph-requests); `ruralz.upstream.hedge` on a [hedge](09-traffic-management-and-resilience.md#hedging); at an `AIProvider`, the [`gen_ai` attributes](#gen_ai-attributes-and-stability); for an operation of a [GraphQL session](07-multi-protocol.md#operations-of-a-session) its type and its name |

- Children follow pack 8.12 order; upstream-scoped Policies are children of their leg's span.
- The spans of the two attempts of a [hedged](09-traffic-management-and-resilience.md#hedging) leg overlap. That of the hedge has `ruralz.upstream.hedge` true, and that of the attempt that lost ends where it was canceled, with neither a status nor an error.
- `headers` and `transform` run, and create spans, only in the Phases their config uses ([Configuration model](02-configuration-model.md#worked-example)).
- The span of an attempt that sends a message to a broker is of kind PRODUCER, and the one in place of the server span for an attempt of a [message that is a request](07-multi-protocol.md#a-message-as-a-request) is `process <route>`, of kind CONSUMER, Planned (M4: Event ingress). The first names no server, since the client of the brokers chooses one by itself. Both have the attributes of the messaging conventions ([source](https://github.com/open-telemetry/semantic-conventions/blob/v1.43.0/docs/messaging/messaging-spans.md)) instead of those for HTTP: `messaging.system`, which is `kafka`, `nats` or `mqtt`; `messaging.operation.name` and `messaging.operation.type`, `send` or `process`; `messaging.destination.name`, the topic or subject; `messaging.message.id`; for Kafka `messaging.destination.partition.id` and `messaging.kafka.offset`; and for an event source `messaging.consumer.group.name`. Neither the key nor the value of a message is on a span.
- The `process` span, Planned (M4: Event ingress), has the status Error unless its attempt succeeded, with the `RZ` code, or without one the HTTP status, as `error.type`; an attempt that was cut off has neither. A [hold](07-multi-protocol.md#how-a-message-ends) leaves no span, which the Node knows only at its end. So the spans of the Policies and the legs of each attempt of an event source's message wait for the end of the attempt before they are queued for export, at most 8,192 on a Node (target), as many as the queue has. One beyond them is dropped, and counts with the reason `queue_full` if it was an attempt.
- The server span of a gRPC, gRPC-Web or Connect call and the spans of its attempts also carry `rpc.system.name` `grpc`, the full `rpc.method` and `rpc.response.status_code`, the name of the gRPC status. That status may come behind the response headers of a 200, so the span's status goes by it: Error on the server span for `UNKNOWN`, `DEADLINE_EXCEEDED`, `UNIMPLEMENTED`, `INTERNAL`, `UNAVAILABLE` and `DATA_LOSS`, and on the span of an attempt for every status but `OK`, with the name as `error.type` ([source](https://github.com/open-telemetry/semantic-conventions/blob/v1.43.0/docs/rpc/grpc.md)). Where a Route [transcodes](07-multi-protocol.md#httpjson-transcoding-and-reflection), each span is that of what was sent: a request that becomes a call has these attributes on the spans of its attempts alone, and a call that becomes a request on its server span alone.
- The server span of a GraphQL request also carries `graphql.operation.type`, which is `query`, `mutation` or `subscription`, and `graphql.operation.name`, left out for an anonymous operation ([source](https://opentelemetry.io/docs/specs/semconv/graphql/graphql-spans/)). They tell of the operation that the client sent, or named by the hash of a [persisted query](07-multi-protocol.md#depth-complexity-and-persisted-queries), whatever a Policy makes of it, and also of one that the Node then refuses. The document, its variables and every other name in it stand in no signal, and no metric has the type or the name as a label.
- An operation of a [GraphQL session](07-multi-protocol.md#operations-of-a-session) has no server span of its own, and that of the session names none, since a session can have many. So the span of each attempt that the operation causes at an Upstream carries both attributes: of a query, of a mutation, of the request that opens a subscription, and of each request to a [subgraph](07-multi-protocol.md#subgraph-requests), those for the events of a subscription included. The attempts of a GraphQL request carry neither, since its server span does.
- Neither attribute is on any span where the Node has read no operation: for a request that it cannot read, for one that a Policy of `onRequestHeaders` or the Response Cache answers, for one to an `http` Upstream, and for the clients of a [fixed operation](07-multi-protocol.md#fixed-operations), who send none.
- `onChunk` creates one span per subscribed Policy per stream, both directions of a gRPC call included, from the first chunk the Policy sees to the end of the stream, with the number of its chunks, `ruralz.chunk.count`, and the time its calls took, `ruralz.chunk.duration`; a `failureMode: closed` ending adds the span event `ruralz.stream.ended` with `ruralz.code`. On a session of GraphQL operations, each operation is a stream of its own.
- The span of an `ai.guardrail` Policy that has decided has its last action but `skip` in `ruralz.guardrail.action`, the names of the detectors that have found something in `ruralz.guardrail.detectors`, and the classes of input that none has read in `ruralz.guardrail.uninspected`, each a list with commas. It never holds the text that was found.
- `onLog` creates no span.
- A mirror leg creates no span: its copy carries the trace context fields the primary attempt sent, so the mirror Upstream's spans join the trace under that attempt's `ruralz.upstream.<name>` span.
- A string attribute holds at most 256 bytes of UTF-8 (target): a longer value is cut, and bytes that are not UTF-8 read U+FFFD, so no client's header keeps the spans of its batch from the collector. An attribute that is a list holds at most 32 such strings (target), the first ones. Captured AI content has a limit of its own ([Content capture](#content-capture)).
- State Store calls are attributes of the calling Filter's span; a shared round trip is recorded on the first Filter's span and named by the others in `ruralz.state.batch`.
- The span of an `ai.semantic-cache` Policy in `onRequestBody` says in `ruralz.semantic_cache.result` whether the request is a hit, a miss or a bypass, and in `ruralz.semantic_cache.reason` why it [bypasses the cache](06-ai-llm-gateway.md#requests-that-bypass-the-semantic-cache), wants no entry, or gets nothing of the entry found. It says nothing of the question.
- The span of an `ai.mcp` Policy in `onRequestBody` says which message the request was and how it ended, in the attributes of the conventions for MCP ([MCP requests](#mcp-requests)).

*Figure 2: the 15 Ruralz spans of one sampled request to the Configuration model's `orders-summary` Route, which aggregates two Upstreams.*

```mermaid
flowchart TD
    root["SERVER span: GET orders-summary"]
    match["ruralz.route.match"]
    cors["ruralz.filter.cors-partner, onRequestHeaders"]
    jwt["ruralz.filter.jwt-default"]
    geo["ruralz.filter.geo-block-default, Plugin"]
    authz["ruralz.filter.authz-orders"]
    rlg["ruralz.filter.ratelimit-global, State Store attributes"]
    rlo["ruralz.filter.ratelimit-orders"]
    up1["ruralz.upstream.orders, CLIENT, attempt 1"]
    oauth["ruralz.filter.upstream-oauth"]
    hdr1["ruralz.filter.headers-internal, onUpstreamRequest"]
    ext1["orders service spans via traceparent"]
    up2["ruralz.upstream.inventory, CLIENT, attempt 1"]
    hdr2["ruralz.filter.headers-internal, onUpstreamRequest"]
    sec["ruralz.filter.headers-security, onResponse"]
    corsr["ruralz.filter.cors-partner, onResponse"]
    root --> match
    root --> cors
    root --> jwt
    root --> geo
    root --> authz
    root --> rlg
    root --> rlo
    root --> up1
    root --> up2
    root --> sec
    root --> corsr
    up1 --> oauth
    up1 --> hdr1
    up1 --> ext1
    up2 --> hdr2
```

SSE, gRPC and WebSocket sessions produce one server span per call or session, never per message. The spans of the Policies and the legs of each operation on a GraphQL session are children of that one too. Ruralz Control emits server spans for REST API requests and Control Stream RPCs and an INTERNAL `rollout batch` span per batch, none of them under a `ruralz.*` name.

The batches of a Rollout share one trace, whose ID is the Rollout's ID, a ULID, whichever leaders recorded them, and none is sampled away. A `rollout batch` span runs from the batch's dispatch until the next batch dispatches, the Rollout completes or its revert is decided; the leader that commits that change records it, from committed times. It carries `ruralz.cluster`, `ruralz.environment`, `ruralz.rollout`, `ruralz.revision`, `ruralz.rollout.batch` (0 for the first), `ruralz.rollout.nodes` and `ruralz.outcome`: `passed`, `rolled-back` after `ruralz rollout rollback`, or `failed`. A failed batch's span has the status Error and, where a NACK failed it, the NACK's code as `ruralz.code`.

A Control Stream RPC has one span, `ControlStream/Enroll` or `ControlStream/Stream`, from its start to its end, however many messages a stream carries. Its trace is decided on as that of a REST API request is; a Node sends no trace context, so its RPCs are the roots of traces of their own. It carries `rpc.system.name` `grpc`, the full `rpc.method`, `client.address`, `client.port`, and once the Node proved its identity `ruralz.cluster` and `ruralz.node`. `rpc.response.status_code` names the gRPC status the RPC ended with, for a stream `OK` once the Node said goodbye or was told to dial again and `CANCELLED` when it went away, and `ruralz.code` the `RZ-CP` code of a refusal. The span's status is Error, with `error.type`, only when Ruralz Control could not serve the RPC, as for `UNAVAILABLE` and `INTERNAL`, so neither a refused Node nor one that went away counts as a failure.

A request of the REST API has one span, named by its method and the path pattern of its operation, such as `POST /api/v1/rollouts/{id}/pause`, or by its method alone when no operation matches. It ends with the answer, however long that streams. A forwarded request has one on each replica, the leader's under the follower's, and both tell of the client that the follower saw. No span holds the path, the query, a credential, a user or another header field of a request. The files of Ruralz Console and port 9902 create no spans.

| Attribute | Value on the span of a REST API request |
|---|---|
| `http.request.method` | The method, or `_OTHER` with the original in `http.request.method_original`, as on a Node |
| `http.route` | The path pattern of the operation; absent when none matches |
| `ruralz.operation` | The operation's name in the [operation registry](04-control-plane-and-gitops.md#api-summary), or `_unmatched`, as in `ruralz_control_api_requests_total` |
| `url.scheme`, `server.address`, `server.port` | `https`, and the host and port of the request's `Host`, never its user information; a `Host` without a port gives none |
| `client.address`, `client.port` | The peer of the connection to 8090 |
| `network.protocol.version`, `user_agent.original` | The HTTP version of the replica's connection, and the client's `User-Agent` |
| `http.response.status_code` | The status that went out; absent when none did |
| `ruralz.code` | The code of the problem document, or of the error that broke the answer off |
| `error.type` | The status of a 5xx, or `aborted` for an answer that Ruralz Control broke off, such as a failed backup; the span's status is then Error |

A client that goes away is no failure of Ruralz Control. A request that fails once its client is gone has no answer, so its span has no status code and no error, and it counts in no `status_class`; a refusal keeps its status. An answer that Ruralz Control breaks off counts by the status that went out, and as `5xx` when none did.

## Logging and access logs

### Process logs

Both binaries log through `log/slog` as JSON lines on stdout and, with an OTLP endpoint, as OTLP logs through the bridge and a bounded processor that drops with a counter. No request goroutine writes stdout: process records wait in a queue of at most 4,096 records and 1 MiB (target), access records in theirs ([Access logs](#access-logs)), and one worker writes both streams to stdout in 64 KiB batches. The bridge takes each record when it is queued, never after its stdout write, so a blocked stdout loses only stdout lines: a full queue drops records with `queue_full` and a failed write counts `export_error`, while OTLP export goes on and output resumes when stdout is read again. Each sink counts a record it loses once, so `ruralz_telemetry_logs_dropped_total` carries a `sink` label, `stdout` or `otlp`, beside `stream` and `reason`, and each sink's losses show apart. `http.Server` error-log lines pass at most 10 per second (target). `RURALZ_LOG_LEVEL` (`debug`, `info`, `warn`, `error`; default `info`) never changes a Revision (pack 2). Records carry time, level, component, `node.id` or replica, the active Revision, trace and span IDs, and error codes. Changing the level live is OQ-observability-6.

A URL in a process record, such as a JWKS, token or Endpoint URL, carries no user information, query string or fragment (O4). Its path keeps the escapes it was written with, and only a byte a path cannot hold unescaped, such as a space or a non-ASCII byte, is percent-encoded, so an escaped `@` or `/` is never decoded and the URL holds no `@`. A URL that does not parse, an opaque URL, and one with a `@` that does not end user information before a host read `[REDACTED]`, since a credential could sit anywhere in it.

An attribute whose own method panics as a sink writes it ends nothing of the work that logs it ([Faults](03-data-plane.md#faults)). In its place, a line on stdout has `!PANIC:` with the type of the panic's value, or `<nil>` for a nil receiver. The OTLP sink can lose such a record, which counts as `export_error`.

### Access logs

A Node writes one access log record per request in `onLog`, or per session at close; `Gateway.spec.telemetry.accessLog.when` (CEL over the base variables, `response`, `upstream` and `duration`) selects them, and a runtime error writes the entry and counts in `ruralz_telemetry_access_log_cel_errors_total`, which the request handler records. `response` is what the client got, also where the deadline of a Drain put a 503 in the place of another answer. Without `when` every request is logged, possibly tens of MB per second per Node (hypothesis), so busy Nodes SHOULD set an errors-only `when`. A request with an attempt at an `AIProvider`, whether for its answer, a cache embedding or a moderation and even when it failed, is logged whatever `when` selects, since `ruralz ai cost` reads its usage from the record ([Cost tracking and attribution](06-ai-llm-gateway.md#cost-tracking-and-attribution)). Destination, format and sampling are OQ-observability-3.

In `when`, `response.status` is the status that the response began with: a WebSocket session has 101 and a stream that has begun 200, however they end. `response.code` is the `code` of the record, the `RZ` code that the request, stream or session ended with, and empty without one. An errors-only `when` is therefore `response.status >= 400 || response.code != ""`, which selects the error responses, and the streams and sessions that the Node ends with an error code. For a Policy in `onResponse` it is the code of an answer that the Node makes itself ([Variables](02-configuration-model.md#variables)), so such a Policy learns of no failure behind the beginning of a response.

Pre-routing responses run no Filter Chain. `RZ-RT-001`, `RZ-RT-002`, `RZ-RT-006` and `RZ-RT-017` still get a record, selected by the pinned snapshot's `when`, and a `/tap` event; 503 `RZ-RT-005`, decided before any snapshot is pinned, gets neither, so overload adds no log work. Every pre-routing response counts in `ruralz_http_listener_requests_total`, `ruralz_http_node_responses_total` and, under `route="_unmatched"`, `ruralz_http_requests_total`.

The sign-in of a device at an [MQTT listener](07-multi-protocol.md#mqtt-listeners), Planned (M4: Event ingress), gets a record as a request does, one for each CONNECT, and `when` selects it in the same way. `protocol` is `mqtt`, over TLS too, `method` is `CONNECT` and `route` `_unmatched`. `status` is 200 for a device that may connect, 0 where its connection ended before anybody had decided, and else the status of the refusal beside its `code`. `duration` is the time that the decision took. `client_address`, `tls_version` and, once it is known, `consumer` are those of the device. `host` and `path` are empty, and no field has the user name, the password or the Client Identifier. A sign-in counts in none of the request metrics above, and has no span and no `/tap` event. A device that is turned away before anybody looked at it, with `RZ-RT-005` or `RZ-RT-016`, gets no record either, and counts in `ruralz_mqtt_connects_total` alone.

The request goroutine evaluates `when` and copies every field, truncated, into a pooled record buffer for a worker to encode; a record MUST NOT reference request memory, so a queued record never keeps a header block alive. A record is at most 4 KiB (target) without its `ai` field, with fields past that cut and flagged in `truncated`. `consumer` and `tier` get their room first, so a record whose other fields are long still says whose usage it holds. The queue is bounded twice (target): at most 8,192 records, and each record reserves its actual size from a 4 MiB byte budget released after encoding; when either is exhausted the record drops with reason `queue_full`.

| Field | Content |
|---|---|
| `time` | Request start, RFC 3339 with microseconds |
| `trace_id`, `span_id`, `sampled` | Server span context (O6) |
| `node_id`, `revision` | `node.id`; the pinned Revision as `rev-<12 hex>` |
| `listener`, `protocol`, `route` | Listener name and protocol; matched Route or `_unmatched` |
| `method`, `host`, `path`, `truncated` | No query string; `host` and `path` cut at 256 and 1,024 bytes (target), flagged in `truncated` |
| `status`, `code` | Final status, the number of the gRPC status of a call, 1 for `CANCELLED` when its client left first, or WebSocket close code, 1005 for a close frame without one and 1006 for a session that ended without a close frame ([Session end](07-multi-protocol.md#session-end), [End of a multiplexed session](07-multi-protocol.md#end-of-a-multiplexed-session), [End of a session of operations](07-multi-protocol.md#end-of-a-session-of-operations)); the `RZ` code, for a session of GraphQL operations that of the session and of none of them |
| `duration`, `request_bytes`, `response_bytes` | Total time or session lifetime; body bytes as they came from the client and went to it, for a WebSocket session those of the frames on the client's connection, and for a [message](07-multi-protocol.md#a-message-as-a-request) its value and 0, Planned (M4: Event ingress) |
| `gateway_duration`, `upstream_duration`, `state_store_duration` | Gateway-added time; upstream I/O; State Store round trips |
| `client_address` | `source.ip` after trusted-proxy handling, the address without a port, empty when unknown; masking is OQ-observability-7 |
| `user_agent`, `tls_version` | `User-Agent` cut at 256 bytes (target), flagged in `truncated`; TLS version `1.2` or `1.3`, as CEL `source.tlsVersion`, empty on cleartext |
| `consumer`, `tier`, `auth_method` | When authenticated |
| `upstream`, `endpoint`, `attempts` | Last upstream leg, with a [hedge](09-traffic-management-and-resilience.md#hedging) among its `attempts` and the `endpoint` of the attempt whose result it took; for a composition, the last step in list order that ran, and for a GraphQL operation on a supergraph the last request of its plan that ran. A session of GraphQL operations names the leg that answered last, whichever operation it was of. A WebSocket session that found its [shared connection](07-multi-protocol.md#shared-connections) open records one attempt, which no attempt metric or span has. A message to a broker has no `endpoint`, since the client of the brokers chooses one by itself |
| `short_circuit`, `failure_modes` | Policy and Phase that responded (among composition steps, the first in request order), for a [hedge](09-traffic-management-and-resilience.md#hedging) only where that was the answer of its leg; undecided Policies with `failureMode` applied, upstream-leg Policies and those of the operations on a GraphQL session included, at most 8 (target), a longer list flagged in `truncated` |
| `cache` | Response Cache or Semantic Cache result the cache Policy recorded: for `cache`, the `result` of `ruralz_cache_requests_total`, empty for a method other than GET and HEAD and for a request that runs a fixed GraphQL mutation; for `ai.semantic-cache` that of `ruralz_ai_semantic_cache_requests_total`; empty when none ran |
| `messages_in`, `messages_out` | Messages of a session or stream that came from the client and that came for it, those a Policy took out included; absent for an event stream no `onChunk` Policy reads, whose events the Node never tells apart, but for the results of a GraphQL operation, which it always does. For a session of GraphQL operations, the messages that the client sent and those that it got |
| `message_position`, `message_attempt` | Of a message from an event source: `<topic>/<partition>/<offset>` in Kafka or `<stream>/<sequence>` in JetStream, absent for MQTT; and which attempt of the message the record is of, from 1; Planned (M4: Event ingress) |
| `ai` | A list with one object per model call ([Usage in the access log](#usage-in-the-access-log)), each at most 1 KiB (target) |

Bodies, header values, query strings, secrets and prompt or completion text never appear (O4), whatever `captureContent` says.

## AI observability

AI telemetry follows the OpenTelemetry `gen_ai` semantic conventions and [AI/LLM gateway](06-ai-llm-gateway.md#ai-observability) under [ADR-0014](../adr/0014-ai-api-surface.md). Each `AIModel` candidate attempt against an `AIProvider` is a `ruralz.upstream.<name>` span, so Provider Fallback shows as sibling attempts; the server span carries the virtual model.

### `gen_ai` attributes and stability

The span of an attempt says what the call asked for and of whom, how the answer ended and what it used, in the attributes of the conventions ([source](https://github.com/open-telemetry/semantic-conventions-genai/blob/v0.1.0/docs/gen-ai/client-inference.md)) and, for the names of the Bundle, in attributes of Ruralz:

| Attribute | Span | Value |
|---|---|---|
| `gen_ai.operation.name` | Attempt | `chat`, or `generate_content` for the Gemini API; `embeddings` |
| `gen_ai.provider.name` | Attempt | Whose API the provider speaks, by the `dialect` of the `AIProvider` whatever its `baseUrl`: `openai`, `anthropic`, `aws.bedrock`, `mistral` or `ollama`. For `gemini` the host decides: `gcp.gemini` for `generativelanguage.googleapis.com`, `gcp.vertex_ai` for `aiplatform.googleapis.com` and its locations, else `gcp.gen_ai` |
| `gen_ai.request.model` | Attempt, server | The model by the provider's own name; on the server span the virtual model, left out when a `composition` called several |
| `gen_ai.request.stream` | Attempt | `true` for a stream, else left out |
| `gen_ai.response.finish_reasons` | Attempt | One reason, since an answer has one choice: `stop`, `length`, `tool_call`, `content_filter`, the provider's own word for any other, and `error` for an answer that failed or broke off. Left out without an answer, and for embeddings |
| `gen_ai.usage.input_tokens` | Attempt | Every input token, those of the Prompt Cache included |
| `gen_ai.usage.output_tokens` | Attempt | Every output token, reasoning included |
| `gen_ai.usage.cache_read.input_tokens`, `gen_ai.usage.cache_write.input_tokens` | Attempt | The input tokens read from the Prompt Cache, and those written to it in both lifetimes; left out when zero |
| `gen_ai.usage.reasoning.output_tokens` | Attempt | The output tokens spent on reasoning; left out when zero |
| `ruralz.ai.candidate`, `ruralz.ai.provider` | Attempt | The candidate of the `AIModel` and its `AIProvider`, by their names in the Bundle |
| `ruralz.ai.candidates` | Server | The candidates tried, in order, each as `<aimodel>/<candidate>`; another try at the same one is not listed again |

- **Counts.** They are those of the attempt's [usage record](#usage-in-the-access-log): what the provider reported, or had reported until the answer broke off. A count it did not report is left out. The server span has none, since a backend that adds up the spans of a trace would count them twice.
- **The list of models.** The conventions have no operation for such a request, so its span has the names of the Bundle alone.
- **No call.** The span of an attempt that asked no provider, since its candidate cannot take the request or a Policy of the Upstream answered it, has none of these attributes.
- **Text.** Spans hold the text of prompts and completions only under [Content capture](#content-capture).

The conventions left the main repository in semantic-conventions v1.42.0 ([source](https://github.com/open-telemetry/semantic-conventions/releases/tag/v1.42.0)); the first release of their own repository, v0.1.0, renames metrics and attributes ([source](https://github.com/open-telemetry/semantic-conventions-genai/releases/tag/v0.1.0)) and still marks them Development ([source](https://github.com/open-telemetry/semantic-conventions-genai/blob/v0.1.0/docs/gen-ai/client-inference.md)). Each release of Ruralz therefore pins one commit of them, named in its release notes: `d0e74ba6c48bcc4ded473b1828a8212f06b23753`, the one of v0.1.0. The names stand in one file, `internal/telemetry/catalog/genai.go`, and the unit tests hold them, and every message a span captures, to the attribute registry and the JSON Schemas of that commit. The `ruralz_ai_*` metrics are the stable contract.

### Content capture

No signal holds prompts or completions by default. An `AIModel` with `captureContent: true` ([AIModel](02-configuration-model.md#aimodel)) records them on the span of the attempt that answered the request, or of the last attempt when none did ([source](https://github.com/open-telemetry/semantic-conventions-genai/blob/v0.1.0/docs/gen-ai/client-inference.md)):

| Attribute | Content |
|---|---|
| `gen_ai.system_instructions` | The system prompt, when the request carries it apart from its messages |
| `gen_ai.input.messages` | The messages the provider got, in order |
| `gen_ai.output.messages` | The answer, one message per choice |

- **Where.** Only a sampled request has spans, and only a Node with `telemetry.otlp.endpoint` exports them. No metric, access log, process log, stdout line or `/tap` event holds the text.
- **What.** Text, reasoning, tool calls and tool results, as structured values in the message schemas of the pinned commit; a refusal is a text, and a tool that the provider runs has the schemas' own kinds of call and result. Media show only whether they are an image, audio, video or a document. A part by reference, and one the Node does not recognize, shows only its type behind the name of the API, such as `openai.file`. Bytes, file IDs and URLs of media never show.
- **What is no message.** The definitions of tools, output schemas, parameters, predictions, prompt variables, and labels such as the title of a citation are left out.
- **Tool data.** The arguments of a call and the result of a tool show as the JSON value they are, up to 16 levels and 256 entries in one array or object, and as its text beyond that (target). Arguments that Vertex AI gives in the pieces of `partialArgs` show as one list of all of these. In a value that the API itself nests, a string that is no inline text ([Uninspected input](06-ai-llm-gateway.md#uninspected-input)), such as base64 data or a signature, is left out with its name.
- **After the guardrails.** The text is what the `ai.guardrail` Policies left: a redacted part stays redacted, and a blocked prompt or answer is not recorded.
- **As the client got it.** An answer is recorded as it goes to the client, in the API that the client speaks. Of a stream the span holds what the client got, also where a guardrail, a failure or the client ended it. An answer that is one document is recorded only when the client got all of it. A response that a Policy or the Node gives in place of the answer is not recorded, so the span has the prompt alone.
- **Steps.** The answer of a `composition` step is recorded whole, whatever the `composition` makes of it.
- **Size.** An attribute holds at most 32 KiB of JSON text (target). Of the messages, the newest is always there, and the older ones are left out oldest first, each as a whole. Where the newest one, the system prompt or an answer does not fit, all of its texts and values get the same length and only a longer one loses its end, so a long document leaves the question behind it whole, and a long reasoning the answer. Below 1 KiB for each (target) parts are left out: the oldest of a message, the last of a system prompt or an answer.
- **Memory.** The copies are reserved from `limits.maxBufferedBytes` before they are made, until the span is exported or dropped, and so is an answer that is one document while it goes to the client. The captured text of a Node holds at most a sixteenth of that budget (target), so a collector that does not answer takes no buffers from requests. Where there is no room, the request goes on and its span holds no text.
- **Incomplete text.** Each model call whose span lacks text for one of these two reasons counts once in `ruralz_ai_incomplete_captures_total`, as it ends: as `size_limit` when a part of the prompt or the answer did not fit in its attribute, and as `buffer_budget` when there was no room for the copies. What the other rules leave out does not count.
- **Nothing to capture.** A Semantic Cache hit has no attempt, and an embeddings request, a cache embedding and a moderation call record no text.

The telemetry backend then holds personal data that clients put into prompts, in whatever Region it runs, which `allowedRegions` does not cover. TB-12 requires TLS on the way there. `ruralz bundle audit` reports each such `AIModel` under `ai-content-capture`, and says whether the collector's connection uses TLS ([CLI and API surface](../reference/01-cli-and-api-surface.md#bundle-audit)).

### MCP requests

The span `ruralz.filter.<name>` of an `ai.mcp` Policy in `onRequestBody` stands for the message that its [MCP Server](06-ai-llm-gateway.md#mcp-server) answers. It has the attributes that the conventions of the pinned commit give the span of a server ([source](https://github.com/open-telemetry/semantic-conventions-genai/blob/v0.1.0/docs/gen-ai/mcp.md)):

| Attribute | Value |
|---|---|
| `mcp.method.name` | The method of the message: `server/discover` or one that the conventions list, `_OTHER` for any other |
| `mcp.protocol.version` | The protocol version of the message, for an answered `initialize` that of the answer; left out for one that the server does not speak |
| `gen_ai.operation.name` | `execute_tool` for `tools/call`, else left out |
| `gen_ai.tool.name` | The tool that the message calls; left out for one that the server does not have |
| `rpc.status_code` | The code of the JSON-RPC error in the answer, else left out |
| `error.type` | `tool_error` when the result of a call has `isError: true`, the code for the JSON-RPC errors `-32020` and `-32022`, else left out |

- **Errors.** A span with `error.type` has the status Error. The codes `-32700`, `-32600`, `-32601` and `-32602` set none: by the conventions they say that a client asked for what the server cannot serve. A body that is no message has the code alone.
- **Calls.** The request that a call makes of its tool's Route has a server span of its own under that of the MCP request ([Upstream layer](03-data-plane.md#upstream-layer)).
- **What only the client chose.** The arguments and the result of a call, the `id` of a message and any name that is none of the server's stand in no span and no metric. The server keeps no session, so there is no `mcp.session.id`, and the trace is that of the HTTP request, whatever `traceparent` the `_meta` of a message holds.

### AI metrics

`aimodel` and `provider` are the names of the `AIModel` and the `AIProvider`, and `model` is the identifier that the provider knows the model by. Only token, cost and Semantic Cache counters carry `route`. No AI metric carries a Consumer label; per-Consumer usage lives in the access log, whose usage records `ruralz ai cost` adds up.

| Metric | Type | Unit | Labels | Mirrors, meaning or values |
|---|---|---|---|---|
| `ruralz_ai_tokens_total` | Counter | tokens | `route`, `aimodel`, `provider`, `model`, `type` | `gen_ai.client.inference.usage.*` ([source](https://github.com/open-telemetry/semantic-conventions-genai/blob/v0.1.0/docs/gen-ai/client-inference.md)); input, cache_read, cache_write (both cache lifetimes), output, reasoning |
| `ruralz_ai_cost_total` | Counter | currency units | `route`, `aimodel`, `provider`, `model`, `tier`, `currency` | Priced usage |
| `ruralz_ai_unpriced_requests_total` | Counter | requests | `aimodel`, `provider`, `model` | No pricing row |
| `ruralz_ai_request_duration_seconds` | Histogram, control | seconds | `aimodel`, `provider`, `model` | `gen_ai.client.inference.duration` ([source](https://github.com/open-telemetry/semantic-conventions-genai/blob/v0.1.0/docs/gen-ai/client-inference.md)) |
| `ruralz_ai_time_to_first_token_seconds` | Histogram, request | seconds | `aimodel`, `provider`, `model` | `gen_ai.client.inference.time_to_first_chunk` ([source](https://github.com/open-telemetry/semantic-conventions-genai/blob/v0.1.0/docs/gen-ai/client-inference.md)) |
| `ruralz_ai_time_per_output_chunk_seconds` | Histogram, request | seconds | `aimodel`, `provider`, `model` | `gen_ai.client.inference.time_per_output_chunk` ([source](https://github.com/open-telemetry/semantic-conventions-genai/blob/v0.1.0/docs/gen-ai/client-inference.md)); added here |
| `ruralz_ai_fallbacks_total` | Counter | fallbacks | `aimodel`, `from`, `to`, `error_class` | `AIProvider` names; connect, rate_limit, spend_cap, server_error, pre_content, credential, context_window, content_policy, unknown_model |
| `ruralz_ai_unfit_candidates_total` | Counter | candidates | `aimodel`, `provider`, `model` | Candidates passed over because their API, their model or their provider cannot take the request |
| `ruralz_ai_failed_attempts_total` | Counter | attempts | `provider`, `model`, `error_class` | Error status, or the provider was never reached; the classes of `ruralz_ai_fallbacks_total`, and invalid_request; `RuralzAIProviderCredential` tickets on credential |
| `ruralz_ai_abandoned_attempts_total` | Counter | attempts | `provider`, `model` | Canceled by Provider Fallback, usage lost |
| `ruralz_ai_provider_token_age_seconds` | Gauge | seconds | `provider` | Age of the token or the keyless AWS credentials that the last attempt used, for an `AIProvider` whose credentials the Node fetches |
| `ruralz_ai_provider_refresh_failures_total` | Counter | failures | `provider`, `reason` | Failed fetches of these: secret, connect, timeout, denied, unavailable, invalid; `RuralzAIProviderRefresh` tickets on each |
| `ruralz_ai_budget_decisions_total` | Counter | decisions | `policy`, `result` | reserved, denied, no_quota, fail_closed, fail_open; a Policy that takes an earlier Policy's decision for a Consumer quota already charged counts that decision; a request for the model list has none |
| `ruralz_ai_settlements_total` | Counter | settlements | `provider`, `model` | Attempts settled with reported usage |
| `ruralz_ai_usage_missing_total` | Counter | requests | `provider`, `model`, `reason` | disconnect, interrupted, none_reported, abandoned, oversized |
| `ruralz_ai_estimate_error_ratio` | Histogram, ratio | ratio | `provider`, `model` | Estimate divided by actual input |
| `ruralz_ai_semantic_cache_requests_total` | Counter | requests | `route`, `result` | hit, miss, bypass |
| `ruralz_ai_semantic_cache_store_skipped_total` | Counter | stores | `route`, `reason` | error, truncated, blocked, size_limit, buffer_budget, cap, memory, queue_full; memory covers the memory and store-rate rules, and `RuralzAISemanticCacheMemory` tickets on it |
| `ruralz_ai_guardrail_decisions_total` | Counter | decisions | `policy`, `phase`, `action` | block, redact, flag, skip |
| `ruralz_ai_cache_markers_dropped_total` | Counter | markers | `aimodel`, `provider`, `model` | Prompt Cache markers lost |
| `ruralz_ai_incomplete_captures_total` | Counter | captures | `reason` | Model calls whose span lacks text under [Content capture](#content-capture): size_limit, buffer_budget |
| `ruralz_ai_mcp_messages_total` | Counter | messages | `policy`, `method`, `version` | `server/discover`, `initialize`, `ping`, `tools/list`, `tools/call`, `notifications/initialized`, `notifications/cancelled`, `_OTHER`; 2026-07-28, 2025-11-25, 2025-06-18, `_OTHER` |
| `ruralz_ai_mcp_rpc_errors_total` | Counter | errors | `policy`, `error` | The code of the JSON-RPC error: -32700, -32600, -32601, -32602, -32020, -32022 |
| `ruralz_ai_mcp_tool_duration_seconds` | Histogram, control | seconds | `policy`, `tool` | `mcp.server.operation.duration` of `tools/call` ([source](https://github.com/open-telemetry/semantic-conventions-genai/blob/v0.1.0/docs/gen-ai/mcp.md)) |
| `ruralz_ai_mcp_tool_errors_total` | Counter | errors | `policy`, `tool` | Calls whose result has `isError: true` |

- **Tokens.** `input` leaves out the tokens that a Prompt Cache served or stored, which `cache_read` and `cache_write` count; the three add up to the input of a request. `reasoning` is a part of `output`, so a sum over `type` leaves it out.
- **Cost.** `tier` is the Tier of the Consumer, empty without one. The counter adds costs up exactly, in units of 10^-18 of the currency. OTLP and `/metrics` carry a float64, so what they export is the float64 nearest to that sum, exact to about 15 digits; the exact cost of an attempt is the decimal text of its [usage record](#usage-in-the-access-log). A model without an entry in the `pricing` of its `AIProvider` has no cost label set, and each attempt at it that reached the provider counts in `ruralz_ai_unpriced_requests_total`.
- **Time.** The duration is that of one attempt, from the time its request was sent until its answer was received whole or it ended otherwise. Only streamed answers record the other two: the time from the sending of the request to the first content event, and from each content event to the next. What a provider sends in one event counts as one, and the event that takes an answer over its output cap counts in neither. A Node reads a stream no faster than its client takes it, so a slow client shows in the duration and in the time from event to event.
- **Provider Fallback.** `from` and `to` are the `AIProvider`s of the candidate that failed and of the one that followed, which can be the same. Another try at the same candidate is no fallback, nor is a failure that no candidate follows. The label sets of every pair that the candidates of an `AIModel` can form exist at 0 from the activation of the Revision that serves it.
- **Candidates passed over.** A façade request can ask for something that the API of a candidate has no place for, such as a `seed` in the Messages API of Anthropic, the model of a candidate may be none for [InvokeModel](06-ai-llm-gateway.md#invokemodel), and its provider may not run [the guardrail that the client names](06-ai-llm-gateway.md#native-passthrough). The request then goes on to the next candidate without an attempt ([Model routing](06-ai-llm-gateway.md#model-routing)), and the candidate counts once in `ruralz_ai_unfit_candidates_total`, also where no other one can take the request. Only a candidate whose turn comes counts, so none behind the one that answers. A candidate that is passed over because its `when` fails counts in `ruralz_upstream_cel_errors_total`.
- **Settlement.** Each attempt counts once, by the [settlement](06-ai-llm-gateway.md#settlement) of its usage record: in `ruralz_ai_settlements_total`, in `ruralz_ai_usage_missing_total`, or in `ruralz_ai_failed_attempts_total` when it got an error status or never reached the provider. One that Provider Fallback abandoned counts in `ruralz_ai_abandoned_attempts_total` too. What an attempt used, cost and took is counted with its settlement, as the next attempt begins or the call is over, so the tokens of a stream show at its end. `ruralz_ai_estimate_error_ratio` divides the input tokens that the Node estimated by those that the provider reported, the ones of its Prompt Cache included.
- **Failed attempts.** `error_class` is the class of the failure in the [trigger matrix](06-ai-llm-gateway.md#provider-fallback), whether another candidate follows or not: the one that a Provider Fallback counts, or `invalid_request` for a request that the provider calls invalid, after which none is tried. An attempt that was given up before it was sent, as when its client left, counts as `connect`. So `credential` counts each refusal of a provider credential, also for the only candidate of an `AIModel`, for its last one and for a call of a Policy.
- **Fetched credentials.** A Node fetches the access token of `credentials.oauth2` and, unless its source is `static`, the AWS credentials of `credentials.sigv4` ([Credentials and trust boundaries](06-ai-llm-gateway.md#credentials-and-trust-boundaries)). Only an `AIProvider` with one of these that something calls has the two metrics, at 0 from the activation of the Revision. The age counts from the time the fetch was sent. A failed fetch counts once and logs one warning. Its `reason` is `secret` when the Node has no usable secret, key or token file to show, `connect` when it gets no connection or loses it, `timeout` when no answer comes in time, `denied` when the endpoint refuses what it is shown, `unavailable` when it answers with 408, 429 or 5xx or says so in its error code, and `invalid` when its answer has no credentials that the Node can use. What the Node holds serves until it expires, so attempts fail, with the class `credential`, only after that.
- **Guardrails.** `action` says what has become of what an `ai.guardrail` Policy has found, not what its config asks for: `block` where the message has ended, `redact` where a marker has taken the place of a match, and `flag` where it has gone on ([Guardrail failures and decisions](06-ai-llm-gateway.md#guardrail-failures-and-decisions)). `skip` is a streamed answer that the `moderation` detectors of a Policy with `streaming: incremental` do not read. A Policy counts each action once for a request, an answer or a stream. At `debug` the process log has a line `guardrail decided` for each but `skip`, with the Policy, the Phase, the action, the detectors and the classes of uninspected input.
- **Calls of Policies.** A cache embedding and a moderation call carry the `route` of their request and an empty `aimodel`. They record tokens, cost or a missing price, duration and settlement. A moderation endpoint reports no tokens, so a call it answered counts as settled.
- **Semantic Cache.** Each request for an answer of a model that reaches an `ai.semantic-cache` Policy counts once in `ruralz_ai_semantic_cache_requests_total`, whatever becomes of it then. Each miss ends as a store that the post-commit queue takes, or as one count of `ruralz_ai_semantic_cache_store_skipped_total` with the [reason](06-ai-llm-gateway.md#answers-that-the-semantic-cache-does-not-keep); a store from the queue that meets a cap in the State Store counts as `cap`. At `debug` the process log has a line `semantic cache decided` for each request, with the Policy, the result and its reason, and a line `semantic cache store skipped` for each answer that is not stored.
- **MCP Server.** Each body that is one JSON-RPC message counts once in `ruralz_ai_mcp_messages_total`, whatever becomes of it, and each JSON-RPC error in `ruralz_ai_mcp_rpc_errors_total`. A method and a version that the server does not know are `_OTHER`. The duration of a call runs from when its message was there until its result was made, and is recorded for every call that ran, so its count is the number of calls and `ruralz_ai_mcp_tool_errors_total` divided by it the share that failed. A call that a JSON-RPC error answers ran no tool and has no duration. A request refused in `onRequestHeaders` is no message: it counts in `ruralz_filter_short_circuits_total`, as every answer of the Policy does. The request that a call makes counts in the metrics of its Route and Upstream too.

### Usage in the access log

The access log field `ai` is a list of usage records, one object per model call. A Route with an `ai` Upstream has one, and a `composition` one for each `ai` step that ran, with the name of the step. Each cache embedding and each moderation call adds one that names its `AIProvider` and no virtual model. The Consumer, Tier, Route and Revision of a usage record are those of the access log record around it.

A request that the decoder refuses, with `RZ-AI-001`, `RZ-AI-002`, `RZ-AI-003` or `RZ-AI-015`, has called no model and has no usage record. One that is refused behind the decoder has a record without attempts: by a Token Budget (`RZ-AI-006`), by a guardrail (`RZ-AI-010`), or because no candidate may be asked (`RZ-AI-004`). A background revalidation of the [Response Cache](09-traffic-management-and-resilience.md#response-caching) has no access log record, so what its model calls use and cost is in the [AI metrics](#ai-metrics) alone, with an empty `tier`.

An object holds the virtual model, the candidates tried with the usage and cost of each attempt, the currency, `pricing.version`, and the cache, settlement and guardrail results. A member without a value is left out, and so is a count of zero:

| Member | Content |
|---|---|
| `step` | The `composition` step that made the call |
| `aimodel` | The `AIModel`, the virtual model that was called |
| `cache` | What the Semantic Cache answered: `hit`, `miss` or `bypass` |
| `attempts` | The attempts at a provider, in order, each an object of the members below; none when the Semantic Cache answered or the request was refused before one |
| `guardrails` | The decisions of the `ai.guardrail` Policies, each with its `policy`, `phase` and `action`: `block`, `redact`, `flag` or `skip`, as `ruralz_ai_guardrail_decisions_total` counts them; and in `detectors`, sorted, the names of the detectors that have found something, or for `skip` those of the `moderation` detectors, which have not read the answer. A decision about [uninspected input](06-ai-llm-gateway.md#uninspected-input) alone has no `detectors` |
| `truncated` | What was cut to fit: `step` or `aimodel` for a shortened name, `attempts` for attempts added up, `guardrails` for decisions left out, `detectors` for decisions that lack names of their detectors |

| Member of an attempt | Content |
|---|---|
| `candidate` | The candidate of the `AIModel`; a cache embedding or a moderation call has none |
| `provider`, `model` | The `AIProvider`, and the model by the provider's own name |
| `settlement` | `reported` for the provider's final usage, `failed` for an attempt that never reached the provider or got an error status, else why the final usage is lost, by the `reason` of `ruralz_ai_usage_missing_total` |
| `input`, `cache_read`, `cache_write`, `extended_cache_write`, `output`, `reasoning` | The tokens the provider reported, those of an attempt that lost its final usage included, as [Cost tracking and attribution](06-ai-llm-gateway.md#cost-tracking-and-attribution) defines them: `input` without cached tokens, `output` with `reasoning` |
| `web_search`, `web_fetch` | Calls of the provider's server tools |
| `currency`, `pricing_version`, `cost` | `pricing.currency` and `pricing.version` of the `AIProvider`, and the exact cost by its prices, a decimal string; none of them for a model without a price |
| `approximate` | `true` when the `pricing` lacks a price of its own for some of the usage |
| `summed`, `usage_missing` | Only on an entry that adds up attempts: how many, and how many of those lost their final usage |

This is the `ai` field of a request whose first candidate failed, with the prices of the [AIProvider](02-configuration-model.md#aiprovider) example:

```json
[
  {
    "aimodel": "support-chat",
    "cache": "miss",
    "attempts": [
      {"candidate": "primary", "provider": "openai-prod", "model": "gpt-4.1-mini", "settlement": "failed"},
      {
        "candidate": "backup", "provider": "anthropic-prod", "model": "claude-sonnet-4-5", "settlement": "reported",
        "input": 812, "cache_read": 4096, "output": 230,
        "currency": "USD", "pricing_version": "2026-09-01", "cost": "0.0071148"
      }
    ],
    "guardrails": [{"policy": "redact-pii", "phase": "onRequestBody", "action": "redact", "detectors": ["card-number"]}]
  }
]
```

An object is at most 1 KiB (target), which does not count toward the record's 4 KiB, and its `step` and `aimodel` take at most 128 bytes each (target). Attempts that do not fit are added up into one last entry per currency, flagged in `truncated`, so the usage and cost of a request are always complete; only such entries in many currencies make an object longer. They hold no `candidate`, `provider`, `model`, `settlement` or `pricing_version`. An attempt too long for any object is added up first, then those that used nothing, those that lost their usage and last those with reported usage, the earliest of each first. Guardrail decisions get the room the attempts leave, and the names of their detectors the room that is left then.

In the OTLP export the attribute `ai` of the log record holds the same list, as an array of maps. `ruralz ai cost` reads both forms ([CLI and API surface](../reference/01-cli-and-api-surface.md#ai-verbs-in-detail)). A reader MUST ignore members it does not know.

## Grafana dashboards and SLOs

### Grafana dashboard pack

Ruralz ships Grafana dashboards as Apache-2.0 JSON in the monorepo and in the Helm chart ([ADR-0016](../adr/0016-kubernetes-helm-and-crds.md)), with alert rules generated from the catalog. CI fails on a panel using an unlisted metric and parses every rule with a PromQL parser. The rules are one file per binary, `ruralz.rules.yaml` and `ruralz-control.rules.yaml`: `RuralzControlNoLeader` also pages when Prometheus scrapes no `ruralz_control_leader_info`, so a deployment without Ruralz Control leaves the second file out. The chart holds a byte-equal copy of every file of `deploy/grafana/`, each in a ConfigMap of its own ([Chart objects](../operations/01-deployment-topologies.md#chart-objects)), and ships those of Ruralz Control, dashboards and rules named `ruralz-control*`, only with a release that runs it. Of these a release of relays, Planned (M4: Multi-region), gets the panels and the rules whose metrics a relay has: no relay serves `ruralz_control_leader_info`, for one, so the alert on it would always fire ([A release of relays](../operations/01-deployment-topologies.md#a-release-of-relays)).

| Grafana dashboard | Main panels |
|---|---|
| Ruralz Gateway overview | Rate, errors by origin, gateway-added latency, degraded states; connections by listener; devices of MQTT listeners, their sign-ins, the ends of their connections and their messages |
| Route detail | Per-Route rate, errors, duration, exemplars; Response Cache results, revalidations, hit ratio (`hit` and `stale`) and origin offload (`hit`, `stale` and `coalesced`), each over every result but `bypass`; the operations of GraphQL sessions by result and their duration by type |
| Policies and Filter Chain | Duration, short-circuits, failures, auth |
| Upstreams and resilience | Attempts, retries, hedges by result, breakers, Endpoints, ejections, pools, mirrors by result; messages without a confirmation, age and failed fetches of the credentials of message brokers; messages of event sources by end, their lag, those that wait, paused partitions |
| State Store, Rate Limits and Quotas | Round trips, breaker, fail-open, dropped writes, dropped Response Cache revalidations |
| Node runtime and configuration | Runtime, buffers, activations, snapshots, revocation mark age, cleartext hops |
| Telemetry health | Drops, capped traces, folded and retiring series |
| SLO burn rates | Budget remaining and burn rate per SLO |
| Plugins | Call latency and overhead, pool wait, instances, failures, memory, degraded reasons, guest events and log lines |
| Ruralz Control and Rollouts | Rollouts, NACKs, Drift, leader, Node count, audit lag, retired replicas; Git divergence, Revision builds, Enrollments, REST API, Control Streams, regional relays, connections to the ports, Plugin pull relay; conversion webhook; revocation entries, revoked keys still served |
| AI gateway | Tokens and Prompt Cache share, cost by `AIModel`, Route and Tier, attempts without a price; duration, time to first token and per output chunk; Provider Fallbacks, candidates that cannot take the request, failures, fetched credentials, lost usage, estimate error; Token Budget, Semantic Cache and guardrail decisions, calls of Policies, degraded reasons, incomplete captures; messages, JSON-RPC errors, tool calls, their duration and failures of MCP Servers |

### SLO definitions

An SLO is a production objective; windows are 30 days.

| SLO ID | SLI | Objective |
|---|---|---|
| SLO-GW-1 | 1 − `ruralz_http_listener_requests_total{status_class="5xx", origin="node"}` / all of it | 99.95% (target) |
| SLO-GW-2 | `ruralz_http_gateway_duration_seconds` bucket `le="0.001"` / `_count` | 99% (target) |
| SLO-GW-3 | Same metric, bucket `le="0.00015"` / `_count` | 50% (target) |
| SLO-GW-4 | `ruralz_plugin_call_overhead_seconds` bucket `le="0.00005"` / `_count` | 99% (target) |
| SLO-GW-5 | `ruralz_state_call_duration_seconds{op="gcra",zone="same"}` bucket `le="0.001"` / `_count`, `script_multi` excluded; `cross` and `unknown` calls fall outside it ([State client](11-scalability-and-distributed-state.md#state-client-and-rz-sts-error-codes)) | 99% (hypothesis) |
| SLO-GW-6 | `ruralz_config_activation_duration_seconds{stage="compile", size_class!="gt10000"}` bucket `le="2"` / `_count` | 99% (target) |
| SLO-GW-7 | 1 − dropped / produced, summing the `ruralz_telemetry_spans_*` and `ruralz_telemetry_logs_*` counters; without OTLP, logs only | 99.9% (target) |
| SLO-AI-1 | 1 − M / (`ruralz_ai_settlements_total` + M), M being `ruralz_ai_usage_missing_total{reason=~"none_reported\|interrupted\|oversized"}`, both summed over `provider` and `model` | 99% (hypothesis) |
| SLO-CP-1 | `ruralz_control_rollout_duration_seconds{strategy="all-at-once", size_class="le100"}` bucket `le="30"` / `_count` | 95% (target) |
| SLO-CP-2 | 1 − `ruralz_control_api_requests_total{status_class="5xx"}` / all of it | 99.9% (target) |

For SLO-AI-1, `disconnect` and `abandoned` are not lost usage and leave both terms.

### Alert rules

Every enumeration label set an alert rule references exists at 0 before its first event: Node and R series from process start, L series from the moment leadership is acquired. That covers, for each Cluster, the `state` values of `ruralz_control_rollouts_total`, the `kind` values and the `RZ-CFG-027` code of `ruralz_control_nacks_total`, and the `all-at-once` and `le100` set of `ruralz_control_rollout_duration_seconds` that SLO-CP-1 counts, and every `ruralz_node_degraded_info` reason. `ruralz_control_cluster_nodes` alone has no series until its count is published, so its rule compares a published count with the one of an hour before. The label sets of the AI families and of event sources hold names, so they exist at 0 from the activation of the Revision that has those names, and the rules over `ruralz_ai_failed_attempts_total` and `ruralz_ai_provider_refresh_failures_total` keep the new-series clause below for a failure before their first scrape. A CI test checks that each alerted series exists at 0 after start and after a leader failover, and that each rule fires on a first event recorded before the first scrape.

`ruralz_security_cleartext_hops{hop}` stays the audit signal, and `cleartext_hop` still marks a Node degraded as [Security and identity](08-security-and-identity.md#transport-security) requires, but only `state_store`, `telemetry` and `admin` hops raise a ticket. `client` and `upstream` cleartext, which Security and identity allows behind a TLS-terminating load balancer, chart on the Node runtime and configuration Grafana dashboard, and the overview shows `cleartext_hop` apart from other reasons. This document's example Gateway, with cleartext on 8080, and the cleartext client and Upstream hops of the [Configuration model example Bundle](02-configuration-model.md#gateway) therefore raise no alert; that Bundle's `http://` OTLP endpoint tickets, because TB-12 requires TLS. Which hops warrant an alert is OQ-observability-21.

```yaml
# Burn-rate rules cover every SLO objective of 90% or more (target): page when the 1 h and
# 5 min windows both burn at 14 times the budget rate, ticket at 6 times over 6 h and 30 min (target).
# max by (cluster) over leader series avoids double counts and stale pages. Rare-event rules
# add "or (x > 0 unless x offset <window>)", so a series whose first sample already counts
# an event, such as a new leader's, still fires.
groups:
  - name: ruralz                               # ruralz.rules.yaml
    rules:
      - alert: RuralzNodeDegradedPage          # Grafana dashboard: Ruralz Gateway overview
        expr: ruralz_node_degraded_info{reason=~"state_store_breaker_open|upstream_panic|snapshot_ending_overdue"} == 1
        for: 5m                                # (target); snapshot_ending_overdue blocks every Hot Reload
        labels: {severity: page}
      - alert: RuralzNodeDegraded
        expr: ruralz_node_degraded_info{reason!~"state_store_breaker_open|upstream_panic|snapshot_ending_overdue|cleartext_hop"} == 1
        for: 5m                                # (target)
        labels: {severity: ticket}
      - alert: RuralzCleartextHop              # Node runtime and configuration; client and upstream hops chart only
        expr: ruralz_security_cleartext_hops{hop=~"state_store|telemetry|admin"} > 0
        for: 15m                               # (target)
        labels: {severity: ticket}
      - alert: RuralzGatewayP50                # SLO-GW-3 threshold rule
        expr: sum(rate(ruralz_http_gateway_duration_seconds_bucket{le="0.00015"}[1h])) / sum(rate(ruralz_http_gateway_duration_seconds_count[1h])) < 0.5   # 50% objective (target)
        for: 30m                               # (target)
        labels: {severity: ticket}
      - alert: RuralzBrokerCredentialRefresh   # Upstreams; a failed fetch of a token or of keyless AWS credentials for message brokers, before sign-ins fail
        expr: increase(ruralz_upstream_token_refresh_failures_total[15m]) > 0 or (ruralz_upstream_token_refresh_failures_total > 0 unless ruralz_upstream_token_refresh_failures_total offset 15m)
        labels: {severity: ticket}
      - alert: RuralzEventSourcePaused         # Upstreams; a poison message stops its partition, or a source of NATS or MQTT; RuralzNodeDegraded tickets event_source_down
        expr: ruralz_ingress_paused_partitions > 0
        for: 5m                                # (target); a message that succeeds at one of the first further tries ends the pause
        labels: {severity: ticket}
        annotations:
          description: "The messages behind it wait. The Node tries the message again every minute and with each new Revision; GET /debug/event-sources on its admin port has the message, its position and what its last attempt ended with, and so has its log"
      - alert: RuralzStateWritesDropped        # State Store, Rate Limits and Quotas
        expr: rate(ruralz_state_writes_dropped_total[5m]) > 0
        for: 10m                               # (target)
        labels: {severity: ticket}
      - alert: RuralzSeriesFolded              # Telemetry health; new folding only, since large Bundles fold by design
        expr: delta(ruralz_telemetry_folded_label_sets[15m]) > 0
        labels: {severity: ticket}
      - alert: RuralzAIProviderCredential      # AI gateway; provider credential failures (RZ-AUTH)
        expr: increase(ruralz_ai_failed_attempts_total{error_class="credential"}[15m]) > 0 or (ruralz_ai_failed_attempts_total{error_class="credential"} > 0 unless ruralz_ai_failed_attempts_total{error_class="credential"} offset 15m)
        labels: {severity: ticket}
      - alert: RuralzAIProviderRefresh         # AI gateway; a failed fetch of a token or of keyless AWS credentials, before attempts fail
        expr: increase(ruralz_ai_provider_refresh_failures_total[15m]) > 0 or (ruralz_ai_provider_refresh_failures_total > 0 unless ruralz_ai_provider_refresh_failures_total offset 15m)
        labels: {severity: ticket}
      - alert: RuralzAISemanticCacheMemory     # AI gateway; lasting skips only, since a burst over the store rate passes
        expr: rate(ruralz_ai_semantic_cache_store_skipped_total{reason="memory"}[5m]) > 0
        for: 10m                               # (target)
        labels: {severity: ticket}
  - name: ruralz-control                       # ruralz-control.rules.yaml
    rules:
      - alert: RuralzControlNoLeader           # Ruralz Control and Rollouts, as are the rules below
        expr: max by (job) (ruralz_control_leader_info) < 1 or absent(ruralz_control_leader_info)   # one job per Ruralz Control deployment
        for: 1m                                # (target)
        labels: {severity: page}
      - alert: RuralzControlReplicaStale
        expr: ruralz_control_leader_contact_age_seconds > 10   # 10 s (target): ten default election timeouts, below the 30 s Reconnect threshold
        labels: {severity: ticket}
        annotations:
          description: "Stale replica: serves only Nodes without an active digest; at 30 s stale it sends Reconnect and its Nodes move"   # 30 s (target)
      - alert: RuralzClusterNodesRising
        expr: max by (cluster) (ruralz_control_cluster_nodes) > 1.25 * max by (cluster) (ruralz_control_cluster_nodes offset 1h)   # 25% in 1 hour (target)
        labels: {severity: ticket}
      - alert: RuralzTampering
        expr: max by (cluster) (ruralz_control_drift_nodes{kind="tampering"}) > 0 or max by (cluster) (increase(ruralz_control_nacks_total{code="RZ-CFG-027"}[1h])) > 0 or max by (cluster) (ruralz_control_nacks_total{code="RZ-CFG-027"} > 0 unless ruralz_control_nacks_total{code="RZ-CFG-027"} offset 1h)
        labels: {severity: page}
      - alert: RuralzRolloutFailed
        expr: max by (cluster) (increase(ruralz_control_rollouts_total{state="failed"}[15m])) > 0 or max by (cluster) (ruralz_control_rollouts_total{state="failed"} > 0 unless ruralz_control_rollouts_total{state="failed"} offset 15m)
        labels: {severity: page}
      - alert: RuralzNodeQuarantined
        expr: max by (cluster) (ruralz_control_quarantined_nodes) > 0
        for: 15m                               # (target)
        labels: {severity: ticket}
      - alert: RuralzDriftPersistent
        expr: max by (cluster) (ruralz_control_drift_nodes{kind=~"laggard|lkg"}) > 0 or max by (cluster) (ruralz_control_git_divergence_seconds) > 3600   # 1 hour (target)
        for: 30m                               # (target)
        labels: {severity: ticket}
      - alert: RuralzAuditExportLagging
        expr: max(ruralz_control_audit_export_lag_entries) > 10000   # (target)
        for: 15m                               # (target)
        labels: {severity: ticket}
      - alert: RuralzRevocationFeedFilling
        expr: max(ruralz_control_revocation_entries) > 80000   # 80% (target) of the entry cap, at which new entries are refused with RZ-CP-022
        labels: {severity: ticket}
      - alert: RuralzRevokedKeyServed
        expr: max(ruralz_control_revoked_keys_served) > 0
        labels: {severity: ticket}
        annotations:
          description: "A connected Node still sees the key in the issuer's JWKS; the leader's log names the Cluster and the key"
      - alert: RuralzControlConnectionsRefused
        expr: rate(ruralz_control_connections_refused_total[5m]) > 0
        for: 10m                               # (target)
        labels: {severity: ticket}
        annotations:
          description: "The replica's log names the ceiling, and the Node that has reached its own"
      - alert: RuralzControlRelaySilent        # a regional relay on record without a report of the last 15 s
        expr: max(ruralz_control_feed_silent_relays) > 0
        for: 5m                                # (target)
        labels: {severity: ticket}
        annotations:
          description: "Ruralz Console and GET /api/v1/replicas name the relay: it does not run, or reaches no replica. Remove one that is gone for good"
```

## Debugging tools

Tools use the admin ports ([Data plane](03-data-plane.md#admin-endpoints)) or the CLI. Only `/tap` and running profiles cost the request path; mutex and block profiling run only during a `?seconds=` request.

| Tool | Answers |
|---|---|
| `requestId` lookup | Access log records by trace ID, then the sampled trace |
| `ruralz dev tap` over `/tap` | Live sampled, redacted request metadata |
| `/debug/pprof/` | CPU, heap, goroutine, mutex and block profiles |
| `/debug/snapshots`, `/debug/upstreams` | Pinned snapshots; Endpoint health, breakers and connections to message brokers |
| `/debug/event-sources` | Whether an event source takes messages, and why not; what its messages wait for, and [the one at which it stands still](07-multi-protocol.md#how-a-message-ends); Planned (M4: Event ingress) |
| `ruralz node dump`, `ruralz bundle diff` | The active Revision without secrets; its diff from a Bundle |
| `ruralz bundle render --effective --route` | The resolved Filter Chain and its expected spans |
| `ruralz node list`, `ruralz rollout status` | Digests per Node; batches, NACK codes, lagging Nodes |

Only a sampled `traceparent` forces a trace, within the parent cap. A trace ID response header is OQ-observability-9.

## Control plane observability

Ruralz Control exports signals like a Node, with the same aggregates and limits. Every replica exports replica series (R); only the leader exports leader series (L). L counters restart with a new start time after failover, so nothing extra reaches Raft; `rate()` and `increase()` tolerate that only for label sets that exist at 0 before their first event (see [Alert rules](#alert-rules)); L gauges come from Control Store records or heartbeat aggregates, returning after resync. Nodes send digests and counters on heartbeats ([ADR-0007](../adr/0007-control-stream-protocol.md)); Ruralz Control never scrapes Nodes.

A [regional relay](04-control-plane-and-gitops.md#the-regional-relay), Planned (M4: Multi-region), exports the R series of what it does. It has none of `ruralz_control_leader_info`, the commit time, the REST API and its sign-ins, the conversion webhook and `ruralz_control_feed_relays`, since a 0 there would read as an outage. Where Prometheus scrapes relays and no replica, `RuralzControlNoLeader` has no place: its `absent()` always fires there.

| Metric | Type | Unit | Labels | From | Meaning or values |
|---|---|---|---|---|---|
| `ruralz_control_rollouts_total` | Counter | rollouts | `cluster`, `state` | L | complete, rolled-back, failed |
| `ruralz_control_rollout_state_info` | Gauge | info | `cluster`, `state` | L | The state of the Cluster's active Rollout, else of its newest one |
| `ruralz_control_rollout_duration_seconds` | Histogram, control | seconds | `cluster`, `strategy`, `size_class` | L | all-at-once, canary; le100, le1000, gt1000 Nodes: a `complete` Rollout from its first batch on |
| `ruralz_control_nacks_total` | Counter | nacks | `cluster`, `kind`, `code` | L | deterministic, transient |
| `ruralz_control_drift_nodes` | Gauge | nodes | `cluster`, `kind` | L | laggard, lkg, tampering: [Drift](04-control-plane-and-gitops.md#drift-detection) beyond one ACK timeout, a failed re-hash until it is mended |
| `ruralz_control_quarantined_nodes`, `ruralz_control_cluster_nodes` | Gauge | nodes | `cluster` | L | Quarantined; published `clusterNodeCount`, no series while it is withheld |
| `ruralz_control_git_divergence_seconds` | Gauge | seconds | `cluster` | L | Git divergence age, 0 without one |
| `ruralz_control_schema_skew_nodes` | Gauge | nodes | `cluster` | L | RZ-CFG-024, not Drift |
| `ruralz_control_build_failures_total` | Counter | failures | `environment`, `code` | L | Failed branch heads |
| `ruralz_control_git_fetches_total` | Counter | fetches | `result` | L | Fetches of tracked branches: success, failure |
| `ruralz_control_enrollments_total` | Counter | enrollments | `result` | L | issued, rejected, revoked |
| `ruralz_control_audit_events_total` | Counter | events | `action`, `result` | L | Action registry; success, failure |
| `ruralz_control_audit_export_lag_entries` | Gauge | entries | none | L | Committed, not exported |
| `ruralz_control_revocation_entries` | Gauge | entries | none | L | Revocation entries in force of the Cluster nearest its [entry cap](08-security-and-identity.md#revocation); `GET /api/v1/revocations` shows each Cluster's |
| `ruralz_control_revoked_keys_served` | Gauge | keys | none | L | Revoked IdP keys that a connected Node still sees in their issuer's JWKS, counted once a Cluster |
| `ruralz_control_connected_nodes` | Gauge | nodes | `cluster` | R | Streams to this replica |
| `ruralz_control_stream_reconnects_total` | Counter | reconnects | `result` | R | accepted, shed |
| `ruralz_control_heartbeat_aggregates_dropped_total` | Counter | aggregates | none | R | Dropped before forwarding |
| `ruralz_control_feed_relays` | Gauge | relays | none | R | [Regional relays](04-control-plane-and-gitops.md#the-regional-relay) that take their state from this replica; Planned (M4: Multi-region), as the three below |
| `ruralz_control_feed_states_total` | Counter | states | `reason` | R | On a relay alone, how often it took the [whole state](04-control-plane-and-gitops.md#relay-feed) of its Clusters and not the changes alone. start: it had none; epoch: another `storeEpoch`; sight: it may see something else than before; forgotten: the replica knows the changes no more; lost: the deployment lost a part of its history |
| `ruralz_control_feed_silent_relays` | Gauge | relays | none | L | Relays on record without a status report of the last 15 s (target) |
| `ruralz_control_feed_dropped_total` | Counter | messages | `kind` | L | ack, enroll, renew, report: what a relay said that it may not say, such as of a Node of another Cluster, or did not prove ([What the leader takes from a relay](04-control-plane-and-gitops.md#what-the-leader-takes-from-a-relay)) |
| `ruralz_control_connections` | Gauge | connections | `port` | R | 8090, 8091, 8092, 8093, 9902: the open connections of each [port](04-control-plane-and-gitops.md#port-limits), from before the TLS handshake until they are closed; 0 for one that the process does not open, such as 8092 on a regional relay |
| `ruralz_control_connections_refused_total` | Counter | connections | `port` | R | 8090, 8091, 8092, 9902: closed because the port had as many as it takes, in all, without a certificate or of one Node |
| `ruralz_control_api_requests_total` | Counter | requests | `operation`, `status_class` | R | Operation registry |
| `ruralz_control_auth_failures_total` | Counter | events | none | R | Sign-in failures over the cap |
| `ruralz_control_leader_info` | Gauge | info | none | R | Raft leader or `postgres` lease holder |
| `ruralz_control_leader_contact_age_seconds` | Gauge | seconds | none | R | Staleness: stale above one election timeout ([fencing](04-control-plane-and-gitops.md#fencing-stale-replicas)) |
| `ruralz_control_relay_requests_total` | Counter | requests | `kind`, `result` | R | manifest, blob, referrers; served, refused, failed: Nodes' requests to the [Plugin pull relay](04-control-plane-and-gitops.md#plugin-pull-relay) |
| `ruralz_control_relay_fetches_total` | Counter | fetches | `kind`, `result` | R | fetched, not_found, denied, unavailable, invalid: the relay's registry requests |
| `ruralz_control_relay_cache_bytes` | Gauge | bytes | none | R | The relay's disk cache, s_relay of [Capacity planning](../operations/03-capacity-planning.md) |
| `ruralz_control_crd_conversions_total` | Counter | conversions | `result` | R | converted, refused, busy, failed: the Kubernetes API server's requests to the [conversion webhook](04-control-plane-and-gitops.md#conversion-webhook), each for one object or a list |
| `ruralz_control_crd_conversion_duration_seconds` | Histogram, request | seconds | none | R | From the arrival of each of these requests to its answer |
| `ruralz_control_retired_info` | Gauge | info | none | R | 1 while this replica or relay holds a retirement record naming its own deployment and has stopped serving ([A retired deployment](04-control-plane-and-gitops.md#a-retired-deployment)) |
| `ruralz_control_raft_commit_duration_seconds` | Histogram, request | seconds | none | R | Raft commit time, or with `postgres` that of the transaction that appends entries |
| `ruralz_control_config_reloads_total` | Counter | reloads | `result` | R | applied, refused: [process configuration](04-control-plane-and-gitops.md#process-configuration) reloads, a refused file keeping the previous settings |
| `ruralz_control_config_info` | Gauge | info | `digest` | R | The SHA-256 digest of the process configuration file the replica applies |

The action and operation registries belong to [Control plane and GitOps](04-control-plane-and-gitops.md#drift-detection); these names fill its Drift metric deferral.

A family labeled by `cluster` or `environment` holds the label sets of a Cluster or an Environment from its definition until it is gone, never folding: past the admission limit of its family ([Cardinality budget](#cardinality-budget)) a new label set records nothing and is logged once at `debug`. A `code` a newer Node sends and this release does not register counts as `_unmatched`.

The audit export uses OpenTelemetry logs, with the Control Store's committed audit log as the queue (OQ-control-plane-and-gitops-12). It crosses a trust boundary of its own, TB-14 ([System overview](01-system-overview.md#trust-boundaries)): the Ruralz Control leader exports committed audit entries through its dedicated OTLP log exporter to the audit sink that `audit.otlp.endpoint` and `audit.otlp.caFile` name in its [process configuration](04-control-plane-and-gitops.md#process-configuration), defaulting to the `telemetry.otlp` values when unset; the sink MAY differ from the telemetry Collector, since entries carry sensitive data. The leader exports batches of at most 512 entries (target) keyed by their index in the log of the Control Store, each entry one log record whose body is the entry and whose attributes are `ruralz.audit.seq`, `ruralz.audit.index`, `ruralz.audit.action` and `ruralz.audit.result`, and advances a high-water mark in the Control Store, at most once per second (target), to the highest contiguously acknowledged entry; an OTLP partial success counts as failure, and a failed export retries after 1 s, doubling to 1 minute (target). Without an audit sink nothing is exported. Export retries from the Control Store, so on failure it lags and never drops, unlike TB-12; a new leader resumes from the mark, so delivery is durable and at least once, deduplicated on the index attribute. `/api/v1/audit` stays authoritative.

## Cardinality and overhead budgets

### Overhead per signal

Budgets are per request, defaults minus telemetry off, access-logging every request. Telemetry off sets no `telemetry.otlp`, `traceSampling: 0` and `accessLog.when: "false"`; metric recording has no switch, so the Metrics row counts the recording itself per request. Memory rows are live heap above an idle Node. At the default `GOGC=100` without `GOMEMLIMIT` the heap target is twice the live heap, so RSS above idle is at most twice each row (hypothesis).

| Signal | CPU per request | Allocations per request | Memory per Node |
|---|---|---|---|
| Metrics | 2 µs or less (target) | 0 (target) | 24 MiB or less live heap (target) |
| Tracing, unsampled | 1 µs or less (target) | 2 or fewer (target) | None (target) |
| Tracing, sampled trace of 15 spans | 30 µs or less, export excluded (target) | 90 or fewer: 6 per span, the OpenTelemetry SDK's 4 and at most 2 of Ruralz's (target) | 8,192-span queue, 8 MiB or less (target) |
| Access log, logged request | 2 µs or less at p99, `when` included (target) | 8 or fewer (target) | 8,192 records and a 4 MiB byte budget (target) |
| Process logs at `info` | None (target) | 0 (target) | 1 MiB or less (target) |
| `/tap`, no subscriber | Under 10 ns (target) | 0 (target) | None (target) |
| `/tap`, one subscriber | 2 µs or less per event (target) | 1 per event (target) | 1 MiB each, at most 4 (target) |
| All telemetry at defaults | 5% or less of Node CPU at half saturation (target) | The sum of the rows above (target) | 40 MiB or less live heap, up to 80 MiB RSS, no `/tap` subscriber (target) |

No row counts captured AI content, whose memory is reserved from `limits.maxBufferedBytes` ([Content capture](#content-capture)).

Estimates (hypothesis): 15 metric operations per request on a Route with JWT validation and a local token bucket, and 40 for 10 Filters; 6 allocations per span, 4 of them the SDK's; 8 for the example `when`. Sampled traces average 0.01 × 30 µs = 0.3 µs per request and at most 1,500 × 30 µs, 4.5% of one core, at both caps (target); the span queue then holds 0.36 s (hypothesis), so longer Collector stalls burn SLO-GW-7. Worker encoding and export count toward the 5% row (hypothesis).

The metrics memory estimate assumes 120 bytes per counter or gauge series and 300 per histogram label set, 64 × S and 192 × S more when sharded, and a pooled collection of 120 bytes per counter or gauge point and 300 per histogram point (hypothesis). At the Node limit of 125,000 series, half histogram buckets, aggregates take about 8.3 MiB and the collection about 8.3 MiB (hypothesis). At S = 8 the sharded sets add at most 5.4 MiB: 0.6 MiB listener and enumeration, 0.9 MiB Gateway Policies, 3.9 MiB for 1,000 Routes and 1,000 Upstreams at 2 KiB each (hypothesis); at S = 4 they add half. Four scrape buffers add 0.25 MiB, so Metrics is about 22.2 MiB of live heap and All telemetry about 35.2 MiB (hypothesis).

### Cardinality budget

Under O5 the compiler admits label sets in deterministic order within admission limits (target) of 6,000 per counter or gauge family, 2,000 per histogram family and 100,000 series per Revision; the rest fold into `_overflow`, identically on every Node. Listener and enumeration families are admitted first and never fold; they carry the SLIs of SLO-GW-1 to SLO-GW-3 and SLO-GW-5 to SLO-GW-7. The label sets of resources follow by kind, then `metadata.name` bytes:

1. each `AIModel`: one set or more per `AIProvider` and model that its candidates call, the calls of Policies, whose `aimodel` is empty, before all others;
2. each `AIProvider`, by the models that anything calls, and after them each one whose credentials the Node fetches;
3. each `Plugin`, each `Policy` and each `Route`;
4. what a Route shares with another resource, after every Route's own: the three `ruralz_upstream_mirrors_total` label sets of each mirror, by Route and mirror Upstream, which are never sharded, then the tokens and the cost of each call of an AI Route, by Route, `AIModel`, `AIProvider` and model;
5. each `Upstream`.

A family admits or folds together what belongs to one of them: the label sets of a Route or of a Policy, those of its tools included, the tokens of one call of a Route, its cost in every Tier, or every Provider Fallback of an `AIModel`. The SLIs of SLO-GW-4 (`policy`, `phase`) and SLO-AI-1 (`provider`, `model`) can fold, and their sums stay exact because folding moves only later records. The compiler reserves 16 `ruralz_plugin_guest_events_total` series per Plugin Policy; names bind first come at runtime, may differ between Nodes and never fold further, since the Plugin ABI refuses a 17th; the Policies that fold share one series, its `name` `_overflow` too, whatever names their guests give.

A label set only retired or closing snapshots reference is retiring; with K = 2 retired plus one closing snapshot ([Data plane](03-data-plane.md#configuration-snapshots-and-hot-reload)), streams can pin four disjoint Route name sets for hours. A Node-wide ceiling of 25,000 retiring series (target) caps a Node at 125,000 series: beyond it the oldest retiring sets fold; per-Revision admission ignores retiring sets, so live folding stays identical on every Node. A retiring set is released when its last snapshot is freed; a returning name restarts from 0.

Folding never carries accumulated values. A folded label set's series end: they leave the export, so OTLP and Prometheus staleness close them, and only records that arrive after the fold go to `_overflow`. The same rule applies when a Hot Reload moves a live label set past an admission limit. `rate()`, `increase()` and `sum(rate(...))` over a family therefore never show a jump of events that did not happen in the window. Every family that can fold exports its `_overflow` label set (every resource label `_overflow`) at 0 from its first admission, so its first late record is not lost to `increase()`. A cost that folds keeps its `currency`, since amounts of two currencies have no sum: `ruralz_ai_cost_total` has one such label set per currency.

A CI test of 1,000 Hot Reloads, each renaming every Route, MUST keep `ruralz_telemetry_series{state="retiring"}` within 25,000 (target), fold only retiring sets, never raise an `_overflow` series by a folded set's accumulated value, return to the single-Revision count once old snapshots are freed, and see at most 2 `ruralz_config_revision_info` series. It runs in the `integration` job of the [PR pipeline](../engineering/03-testing-and-quality-strategy.md#pr-pipeline), in `test/integration/telemetry`, on the controllable-clock test build. Its Revisions hold enough Routes that three old Revisions exceed the 25,000 ceiling, so folding happens: at a few points of the run, slow requests pin successive Revisions until two retired Revisions and a closing one hold label sets at once, then end, releasing them. The test awaits each of the 1,000 activations before writing the next Revision, since the loader keeps only the latest pending one.

The table counts the worst case of one Revision (hypothesis):

- 1,000 Routes, 400 with a Response Cache and 600 that each serve one `AIModel`, 100 of those with a Semantic Cache; 300 Upstreams, 50 of them of brokers that the Node signs in to with a token that it fetches;
- 50 `AIModel`s of two candidates with a price, no model twice, at two `AIProvider`s whose tokens the Node fetches, and four Tiers;
- 320 Policy and Phase pairs: 50 `plugin` Policies in one Phase, 25 Policies each of `auth.jwt`, `ratelimit`, `quota`, `ai.token-budget` and `ai.guardrail` in every Phase of their type, and 10 `ai.mcp` Policies of 20 tools each in both of theirs.

It is about 81,300 series per Node (hypothesis):

| Families | Series |
|---|---|
| Route duration histogram; Route status counter | 16,000; 5,000 (hypothesis) |
| Filter, upstream attempt, MCP tool, Plugin and AI histograms | 5,120; 4,800; 3,200; 2,400; 6,400 (hypothesis) |
| AI token and cost counters at their limits; other AI counters | 12,000; 3,919 (hypothesis) |
| Cache counters; Plugin guest events; guest logs | 5,100; 800; 150 (hypothesis) |
| Upstream-scoped; Policy-scoped; listeners, enumerations and `_overflow` sets | 10,600; 2,915; 2,900 (hypothesis) |

With the Route histogram at its limit it is about 97,300 (hypothesis): about 9.7 million series per 100-Node Cluster, at most 12.5 million with every retiring ceiling full (hypothesis). Beyond the limits, traces and logs carry per-Route detail (OQ-observability-10, OQ-observability-12). The table has no Route with [GraphQL sessions](07-multi-protocol.md#operations-of-a-session): each of these adds the 52 series of their operations. Nor has it an [MQTT listener](07-multi-protocol.md#mqtt-listeners): each of these adds 110 series. Nor an [event source](07-multi-protocol.md#topic-ingress): one of MQTT adds 71 series, one of Kafka 72 and one of NATS 73.

## Open questions

| ID | Question | Options | Owner | Blocking? |
|---|---|---|---|---|
| OQ-observability-1 | Which schema default should `traceSampling` have? | (a) 0.01 (proposed); (b) 0.05, the Configuration model example | configuration-model | No |
| OQ-observability-2 | How does OTLP export authenticate to the collector (cleartext itself: OQ-security-and-identity-29, owner system-overview)? | (a) `telemetry.otlp` fields; (b) a Collector sidecar | configuration-model | Yes, for authenticated OTLP export (M5) |
| OQ-observability-3 | Should access log destination, format and sampling be configurable? | (a) No (current); (b) `accessLog` fields | configuration-model | No |
| OQ-observability-4 | Should a Node honor an untrusted client's sampled flag? | (a) Yes, capped (current); (b) trusted proxies only | security-and-identity | No |
| OQ-observability-5 | Are per-Route sampling overrides needed? | (a) No (current); (b) a `Route` field | configuration-model | No |
| OQ-observability-6 | How is the log level changed live? | (a) Restart (current); (b) an admin path | data-plane | No |
| OQ-observability-7 | How is the client address stored in access logs? | (a) Full (current); (b) truncated; (c) keyed hash | security-and-identity | No |
| OQ-observability-9 | Should responses carry the trace ID in a header? | (a) No (current); (b) `traceparent`; (c) a Gateway field | data-plane | No |
| OQ-observability-10 | Should admission limits, trace caps and queues be configurable? | (a) No (current); (b) `telemetry` fields | configuration-model | No |
| OQ-observability-11 | How does Ruralz Control name its OTLP and log settings? | (a) `RURALZ_*` variables; (b) its configuration file | control-plane-and-gitops | No |
| OQ-observability-12 | How are Routes aggregated beyond the admission limit? | (a) `_overflow` (current); (b) by a Route label | observability | No |
| OQ-observability-13 | How does `requestId` tell apart requests sharing a trace ID? | (a) `<trace-id>-<span-id>`; (b) a `spanId` member | data-plane | No |
| OQ-observability-14 | Should heartbeats add latency histograms for Rollout gates, beside the request, 5xx and rejection counters they carry? | (a) No (current); (b) Yes | control-plane-and-gitops | No |
| OQ-observability-15 | May Go runtime metrics keep SDK names outside pack 2? | (a) No, `ruralz_runtime_*` (current); (b) a pack section 2 change | tech-stack-and-libraries | No |
| OQ-observability-18 | How is a State Store failover rollback or lost Cell reported? | (a) State Store monitoring (current); (b) Ruralz Control | scalability-and-distributed-state | No |
| OQ-observability-20 | Should TB-12 allow unreported cleartext OTLP to a loopback address or Unix socket, checked on the resolved address? | (a) Yes (proposed; see OQ-security-and-identity-29); (b) No (current) | system-overview | No |
| OQ-observability-21 | Which cleartext hops should alert, given that Security and identity makes every cleartext hop a degraded state? | (a) Ticket for `state_store`, `telemetry` and `admin`, chart only for `client` and `upstream` (current); (b) no degraded reason for hops the transport table allows | security-and-identity | No |
| OQ-observability-22 | Should the injected `traceparent` keep a valid parent's random flag (`02`) of Trace Context Level 2, a draft? | (a) No: flags `01` or `00`, Level 1 (current); (b) keep `02` from a valid parent, as Level 2 and the OpenTelemetry Go SDK's propagator do | observability | No |
