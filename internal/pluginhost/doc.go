// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package pluginhost is the WASM Plugin host of Ruralz Gateway and of
// `ruralz plugin test` (docs/architecture/05-wasm-plugin-system.md;
// ADR-0004, ADR-0005), and the Filter of the plugin Policy type: wazero in
// compiler mode, one runtime and compilation cache per artifact digest,
// compiled code in memory only, each instance's linear memory reserving its
// limits.memoryBytes and recording the grows it refuses; Plugin ABI
// v1 (ruralz.plugin.v1) Host Functions and the WASI shim behind the
// Capability gate; per-call deadlines and Host Function call budgets in
// place of fuel; instance pools a pool manager fills off the request path,
// within the Node Plugin memory cap, which the two processes of an
// in-place upgrade share; fault breakers; and the hot-swap lifecycle that
// warms pools before a snapshot publishes and closes them, with their
// compiled code, when no live snapshot holds them. It is the only importer
// of wazero.
//
// # Memory
//
// A Host Function reads its arguments in guest memory and copies only what
// outlives it. What can be as long as a body is reserved from
// limits.maxBufferedBytes before it is copied, at the size that the copy takes
// (docs/architecture/02-configuration-model.md "Body buffering and limits"): a body
// that request_body_replace or response_body_replace writes, whose reservation
// passes to the message; the body of a response_send, which stays reserved until
// the request ends when the Phase returns RESPOND, and goes back at once otherwise;
// and a header value longer than httpfield.MaxValueBytes, until the request ends.
// Where the budget has no room the guest gets ERR_LIMIT. Everything else that is
// kept has a limit of its own, which is checked before the copy: a header name, a
// State Store key, an event name, the request context of a Policy and a log line.
// What a guest reads of a body goes into its linear memory, which
// limits.maxPluginMemoryBytes bounds.
package pluginhost
