// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package discovery produces an Upstream's Endpoint set (see "Service
// discovery" in docs/architecture/09-traffic-management-and-resilience.md):
//
//   - static endpoints: an IP literal is one Endpoint; a host name is one
//     Endpoint whose identity is the configured address and whose IP list is
//     resolved at compile time and every 30 s, keeping the last good
//     answer;
//   - discovery.type dns with a numeric port: A and AAAA lookups of the
//     service, each IP one Endpoint ip:port of weight 1;
//   - discovery.type dns with a named port: SRV _<port>._tcp.<service>, the
//     lowest-priority group only, each target one Endpoint target:port with
//     its SRV weight, resolved to IPs like a static host name;
//   - discovery.type kubernetes: the EndpointSlices of a Service, watched
//     through the Kubernetes API, each serving Pod one Endpoint ip:port of
//     weight 1.
//
// The Upstream layer holds each source as a Provider: a Source for static
// endpoints and dns, a ServiceSource for kubernetes. Activation
// (SetMetrics) and teardown (Close) never wait for a lookup or request in
// flight.
//
// # Static endpoints and DNS
//
// A Source owns one Upstream's lookups. Refresh runs them, publishes an
// immutable Set copy-on-write (Endpoints sorted by identity, so every Node
// given the same answer builds identical balancer structures) and returns
// the delay until the next refresh: 30 s with ±10% jitter after a good
// answer, full-jitter backoff from 1 s to 60 s after a failure. A failure
// keeps the last set and raises the discovery_stale degraded reason on the
// Upstream gauge and on the Node gauge; NXDOMAIN or an empty answer counts
// as a failure until 3 consecutive refreshes repeat it, and only then
// empties the set, which the Upstream layer turns into 503 RZ-UP-008. A
// good answer clears discovery_stale. The accepted empty answer clears it
// too, but its refreshes stay on the failure backoff, so the name is looked
// up again within 1 s to 60 s rather than 30 s while the set is empty; the
// 30 s schedule resumes with the next non-empty answer. An SRV answer from
// which the resolver dropped records with malformed target names is a good
// answer made of the remaining records. When it dropped every record, the
// lookup error stands: an ordinary failure that keeps the last set, unlike
// an answer whose records all name unusable targets (such as "."), which is
// an empty answer. net.DNSError marks malformed records only by its
// message, so the error cannot be told from other permanent failures, and a
// response the resolver cannot read whole more likely means a broken server
// than a withdrawn service.
//
// The refresh period is fixed rather than taken from record TTLs: the
// pure-Go net.Resolver (CGO_ENABLED=0, the Tech stack "Service discovery"
// row) does not expose TTLs, and the design fixes the period at 30 s; the
// only clamps are the jitter window and the 1 s to 60 s backoff bounds.
//
// # Kubernetes Services
//
// Services holds the Node's EndpointSlice watches, one for each namespace
// and Service whatever the number of Upstreams, ports and snapshots that
// use it; a ServiceSource acquires its Service's when it is compiled and
// releases it when it closes, so a Hot Reload that keeps the Service keeps
// the watch, and the last source ends it. The first Refresh lists the
// Service, once for all the sources compiled together, and the watch goes
// on from that list. When the API server leaves a first list unanswered,
// those of the next 5 s fail without a request, so a Node starts in time
// whatever its number of Services.
//
// Each change of the EndpointSlices publishes a new Set
// (serviceEndpoints): the Endpoints that serve and are not terminating, or
// the terminating ones that still serve when no other does; an Endpoint in
// two EndpointSlices at once, or with an address of each family, counted
// once. EndpointSlices without a serving Endpoint so empty the set at
// once. A Service without any EndpointSlice, one that does not exist or
// not yet, is the empty answer of the rule above instead: a failure until
// 3 lists in a row repeat it, on the failure backoff, while the watch
// already shows one that appears. A failed list or watch keeps the last
// set with discovery_stale, and is tried again on the same backoff. Nothing
// of a Service is kept beyond the bounds of package kube; one that has more
// serves the first Endpoints by EndpointSlice name, the same ones on every
// Node, and is listed again at most every 30 s once others may fit.
//
// A Node outside a Kubernetes Pod, or one that cannot read its service
// account, has no API client: its kubernetes sources stay empty and stale,
// with the reason in /debug/upstreams.
//
// # Degraded state
//
// Each Provider holds the Node reason under a source of its own (the
// Upstream name and an instance suffix), so a Provider replaced by a Hot
// Reload and its successor raise and clear it independently while both
// live. The Upstream gauge is one series per Upstream: the activated
// Provider writes it (SetMetrics, then its own transitions), the one it
// replaced stops writing it at that activation, and Close leaves it alone.
//
// # Addresses
//
// The package never filters addresses. Every connection to an Endpoint is
// checked on its actual socket address by the dial function the Upstream
// layer injects (internal/egress: net.Dialer.Control refuses loopback,
// link-local, unspecified and metadata addresses unless RURALZ_FETCH_ALLOW
// lists them), and Dial tries an Endpoint's cached IPs in answer order
// within the single 1 s dial budget, so such a refusal is a connect error
// like any other.
//
// # Goroutines
//
// Refresh resolves host names with at most 8 lookups at a time and joins
// them before it returns; Run is a blocking loop on the caller's goroutine
// that stops when its context ends. A Source's Run waits for the delay the
// last Refresh returned before it looks up again, so the compile-time
// Refresh followed by Run performs no back-to-back lookups; a
// ServiceSource's waits for the watch, which runs on a goroutine of
// Services.Run. Nothing outlives the call that started it. Schedules are
// measured on the Clock's elapsed time (Since), never on the wall clock.
package discovery
