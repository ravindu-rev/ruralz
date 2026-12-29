// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package guardrail is the ai.guardrail Policy
// (docs/architecture/06-ai-llm-gateway.md "Guardrail hooks"): it reads the
// text of a model call, what the client asks and what the model answers, with
// the detectors of its config, and blocks, redacts or flags what they find.
// Filter is a validation Filter of onRequestBody, onChunk and onResponse, at
// Gateway or Route scope. It reads the call through package modelcall alone,
// and looks for patterns and phrases with package detect.
//
// # Requests
//
// In onRequestBody it refuses input that no detector reads, 400 RZ-AI-002, but
// for the classes of config.allow, and under action flag records it instead
// (docs/architecture/06-ai-llm-gateway.md "Uninspected input"). Then the pattern
// and denyList detectors read every text, and last the moderation ones ask their
// providers. The text parts that stand side by side in a message are one text, so
// nobody can split a phrase over them. The first two kinds of detectors also look at
// each such part by itself, since the text beside it may hide what it shows. What is
// found refuses the request with 400 RZ-AI-010, or gives way to a marker in the body
// before a Policy behind this one, the router or a cache sees it.
//
// A thinking that Anthropic has signed is the exception to the marker, in a request as in
// an answer. That provider refuses it with another text and takes it without one, so it is
// emptied (docs/architecture/06-ai-llm-gateway.md "Guardrail hooks").
//
// # Answers
//
// An answer that the Node has whole is read in onResponse, by all detectors: one
// that is no stream, a completion of the Semantic Cache, and a stream that the
// Route holds because a Policy of its chain has streaming: buffer. A block puts
// 400 RZ-AI-010 in its place. The events of a stream that was held go out behind
// that, and onChunk lets them pass.
//
// Any other stream is read in onChunk, event by event, by the pattern and denyList
// detectors alone. Under redact and block the end of a run of text waits while it may
// still become part of a match, and goes out with the next piece of the run, or in
// front of the event that ends it. A signed thinking waits as a whole under redact, up to
// a quarter of limits.maxChunkBytes: nobody can take back the part that has gone out. A
// block takes the event out at which the match is certain, and ends the stream with
// RZ-AI-010.
//
// # Tool calls
//
// The arguments of a tool call are a JSON text in a string. The detectors read it
// as whoever parses it does, so an escape sequence in it hides nothing, and a
// redaction leaves it JSON. One that is no JSON has a second reading from there on,
// since a client may repair what a model has written: both are read
// (docs/architecture/06-ai-llm-gateway.md "Arguments of tool calls").
//
// # Failures
//
// What a detector has found is decided: under block it ends the request, the answer
// or the stream, whatever keeps the Policy from the rest of the text. Otherwise
// failureMode applies where the Policy cannot decide, with RZ-AI-014 under closed.
// Under open that is so text by text (Filter.lapse): one that the Policy cannot look
// through, or in which it cannot replace what it has found, goes on as it is, and
// every other one with its markers. In a stream it goes on behind the text that the
// Policy holds of its run, so the client misses nothing, and where that cannot be
// the Policy ends the stream itself. The end of the request, and a buffer budget
// without room before anything is sent, are none of the Policy's failures, and keep
// their own codes (docs/architecture/06-ai-llm-gateway.md "Guardrail failures and
// decisions").
//
// # What it tells
//
// A decision says what has become of what was found: block where the message or the
// stream ends, redact where a marker has taken its place or the text is emptied, and flag
// where it goes on.
// Each action counts once for a request, an answer or a stream. All of them go to the
// usage record, the metric, the span and the debug log in one place (Filter.decide).
// All but the metric name the detectors that have found something, and the span and the
// log the classes of input that none has read, but nothing holds a byte of the text.
//
// A stream that the moderation detectors do not read is one more decision, skip, with its
// first event. The usage record, which names them, and the metric alone have it. The calls
// of these detectors have metrics of their own.
//
// # Memory
//
// What it takes beside the message is reserved from the budget of the request
// before it is taken, and is given back when the call returns, or for a stream when
// the request ends (docs/architecture/06-ai-llm-gateway.md "Memory of AI traffic").
package guardrail
