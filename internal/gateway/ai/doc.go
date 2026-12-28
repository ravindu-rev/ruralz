// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package ai serves the Routes whose Upstream has the protocol ai: it decodes the
// requests of the clients of a model, calls the model providers, and gives their
// answers back in the API that the client speaks
// (docs/architecture/06-ai-llm-gateway.md).
//
// A Route is the Decoder and the Forwarder of such a rule, and says what the errors
// of the Node look like there. What a request asks for and what became of it is in
// the modelcall.Calls of its exchange, which the Policies read. Between the two run
// the request Phases, so the Forwarder takes the request as they have left it.
//
// # Attempts
//
// A run is one model call. It asks a modelcall.Router for one candidate after the
// other, each of which has an upstream.Upstream of its own, and is the
// upstream.Caller of all their legs: the upstream layer times the attempts, retries
// them, counts them for the circuit breaker and runs the Policies of the Upstream,
// which see the request and the answer in the API of the client, while the run makes
// what goes out and reads what comes back. The legs share one snapshot.LegRun, since
// they are one leg to the Policies.
//
// An attempt ends once (run.settle), whatever ends it: with the usage that the
// provider has reported, or with why there is none. It is settled before the onLog
// Policies run, for they charge what it has used.
//
// # Steps
//
// Steps are those steps of a composition that call ai Upstreams, each with a run of its
// own. The request of a step is not there before the step runs, so the Decoder of such a
// Route has nothing to read yet, and the run does it: it drafts the request, has the
// Policies of the Upstream change that, and gives what they leave to the surface decoder
// before it asks a candidate. A refusal is the answer of the step. The decoded request
// belongs to the run and not to the exchange, which the steps of an aggregate share, and
// goes with the answer, which the composition engine reads whole.
//
// # Answers
//
// Nothing of an answer goes to the client before its first content event, so that
// until then another candidate can answer. How it goes on depends on what has to see
// it:
//
//   - events is a stream, and a stream.Source: each event passes the guard, the
//     hidden ones stay behind, and the onChunk Policies get the others.
//   - scanned is a document in the API of the provider, which passes as it comes.
//   - document is an answer that the Node holds: one that it has translated, one
//     that a Policy reads whole in onResponse, and a stream under a Policy that
//     buffers it.
//
// A flow makes events of the bytes of a provider, for all three framings of a stream
// and for the answers that come as one document where the client has asked for a
// stream.
//
// What the client gets of an answer, as the Policies have left it, comes back to the
// run (snapshot.UpstreamResponse.Sent), which passes it on to the copy that the
// Semantic Cache keeps (modelcall.Calls.Sent) and to the text on the span.
//
// # Telemetry
//
// A run tells what becomes of its call (watch). The span of an attempt gets its
// attributes as the attempt begins and as it ends. The metrics count an attempt from its
// usage record, once, when nothing changes that any more: as the next one begins, and
// the last one before the first onLog Policy. Where the AIModel has captureContent, a
// genai.Recorder follows the call from attempt to attempt and hears what the client
// gets, so the text is on the span of the attempt that has answered, or of the last one
// where none has. Its exporter waits for that until the run is done
// (docs/architecture/10-observability.md "AI observability").
//
// # Memory
//
// Whatever a call takes is reserved before, in the account of the run or, once the
// stream goes out, on its side of the stream, and given back with the part that it
// was for. Between two events of a stream nothing refers to the last one any more, so
// a stream that waits holds what it has reserved and no more
// (docs/architecture/06-ai-llm-gateway.md "Memory of AI traffic").
package ai
