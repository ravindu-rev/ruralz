// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package genai writes the calls of the AI gateway on its spans, in the names
// of the OpenTelemetry gen_ai conventions (docs/architecture/10-observability.md
// "AI observability"). The names themselves, with the one commit of the
// conventions they are taken from, stand in internal/telemetry/catalog.
//
// # Attributes
//
// The compile of a snapshot makes a Model for each AIModel, and the request
// path calls it at these places:
//
//   - Candidate.Start on the span of an attempt, once its dialect.Call is made.
//     Each candidate that is tried has a span of its own, ruralz.upstream.<name>
//     below the server span, so a fallback shows as spans side by side.
//   - Candidate.End on the same span before its End, with the usage record of
//     the attempt and the Outcome of the reader of its answer.
//   - Request on the server span at the end of the request, which the request
//     handler does from the usage records of the access record.
//
// # Content
//
// The text of the prompt and of the answer goes on one span of a call whose
// AIModel sets captureContent ("Content capture"), through a Recorder. Which
// attempt answers, and what the client gets of that answer, is often known only
// when its span is over, so the span waits for the text:
//
//   - Model.Record as an attempt begins, with the request that the provider gets.
//     Every request without such a model, or that is not sampled, gets a nil
//     Recorder, whose methods do nothing.
//   - Recorder.Follow as another attempt begins with the same request, whose span
//     takes the text over.
//   - Recorder.Sent with what the client got (snapshot.UpstreamResponse.Sent),
//     once all Filters are done with it. What a guardrail blocks never comes
//     there.
//   - Recorder.Attach once the client gets nothing more, for the attempt that
//     answered, or for the last one where none did.
//   - Recorder.Drop for any other attempt.
//
// A Recorder reads the answer with a dialect.Reader of its own, since the one
// that counts the usage reads what the provider sent, which the guardrails have
// not seen. All of its memory is reserved before it is used, from the budget
// that limits.maxBufferedBytes sets: without room for it the request goes on
// and its span has no text. Attach counts such a call, and one whose text is
// longer than an attribute may be, in ruralz_ai_incomplete_captures_total.
package genai
