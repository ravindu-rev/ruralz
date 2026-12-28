// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package telemetry is the telemetry Node integration suite
// (docs/engineering/03-testing-and-quality-strategy.md "Integration
// tests"): under the integration build tag, in the PR pipeline's
// integration job, it drives the controllable-clock ruralzd of
// internal/testkit/binaries, which serves the whole milestone in progress,
// through the process harness of internal/testkit/topology over real
// sockets, with the in-process collector of internal/testkit/otlpsink. It
// covers a Hot Reload that keeps the counters and the OTLP connection and a
// changed endpoint or telemetry.otlp.tls that swaps it within 5 s, a
// blocked stdout under load, the 1,000-reload test of
// docs/architecture/10-observability.md "Cardinality budget", the
// collector modes, the metric push interval, the scrape bound and the
// cleartext hop.
//
// On AI Routes, whose providers are the mock of internal/testkit/mockai, it
// compares what the providers report with what the access log, the metrics
// and the spans say and with what the built ruralz ai cost makes of that
// log, follows captured text to the collector, and runs the queries of the
// shipped dashboards and alerts on the metrics of a Node
// (docs/architecture/10-observability.md "AI observability"). A release
// build serves no AI Route before their track exits, so these cases skip it.
package telemetry
