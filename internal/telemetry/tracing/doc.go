// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package tracing implements emit.Tracer and emit.Span for ruralzd on the
// OpenTelemetry trace SDK (docs/architecture/10-observability.md
// "Tracing").
//
// Every request gets exactly one sampling decision (Tracer.Decide): the
// W3C traceparent of the client, when valid, parents the server span and
// its sampled flag decides, within a per-Node parent cap of 500 per
// second; otherwise a new trace starts and the Revision's traceSampling
// ratio decides deterministically on the trace ID, within a per-Node root
// cap of 1,000 per second. Both caps are lock-free GCRA buckets on one
// atomic word each; a decision over its cap becomes unsampled and counts
// in ruralz_telemetry_traces_unsampled_total, and the request is never
// dropped. The trace ID and the server span ID are chosen by Decide on
// crypto/rand even for unsampled requests, because the trace ID is the
// requestId of every problem document and every Upstream leg receives a
// traceparent.
//
// Spans exist only for sampled requests while an OTLP exporter is set
// (Tracer.SetExporter). The server span's IDs are the ones Decide chose:
// the SDK's IDGenerator returns them from the context StartServer builds.
// Unsampled requests start no span and allocate nothing; the no-op spans
// are values that cost a pointer copy. Span names come from the catalog
// and are precomputed at snapshot compile time; attributes follow
// semantic conventions v1.43 minus url.full, url.query and every header
// attribute.
//
// Ruralz Control starts one SERVER span for each RPC of the Control Stream
// (Tracer.StartRPC) and one for each request of its REST API
// (Tracer.StartRequest), by the rules of a Node's requests but for the
// ratio, which is 1.
//
// Ended spans pass a bounded Processor (8,192 spans) that never blocks the
// request goroutine: a full queue drops and counts queue_full; one worker
// exports batches of up to 512 spans or every second and counts failed
// batches as export_error.
//
// An attempt of a message that is a request has a CONSUMER span in the place of the
// server span (Tracer.StartMessage). Whether one of an event source was an attempt at
// all, or a hold that leaves no trace, shows only at its end, and the spans of its
// Policies and legs end before that. They wait until then, 8,192 on a Node at most, and
// go to the Processor with the time at which they ended, or nowhere. The context says
// which spans those are, so the spans of every other request pay nothing for it.
//
// The span of an attempt at an AIProvider takes the text of the call
// (emit.ContentSpan, "Content capture"). It travels beside the SDK's span,
// whose limit for strings would cut it, and becomes a structured attribute
// while it is exported. A span that waits for its text goes to the Processor
// once that is there, with the time at which it ended. A batch goes out in as
// many messages as its texts need, and the memory of a text is given back once
// its span is exported or dropped.
package tracing
