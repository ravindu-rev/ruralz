// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// The fields of an answer of the Gemini API, which a stream gives in chunks
// of the same shape
// (https://github.com/googleapis/googleapis/blob/master/google/ai/generativelanguage/v1beta/generative_service.proto,
// https://ai.google.dev/api/generate-content).
const (
	geminiAnswerFields    = "candidates promptFeedback usageMetadata error modelStatus " + geminiAnswerWords
	geminiAnswerWords     = "modelVersion responseId createTime"
	geminiCandidateFields = "content finishMessage safetyRatings citationMetadata groundingMetadata " +
		"groundingAttributions logprobsResult urlContextMetadata continuationToken " + geminiCandidateWords
	geminiCandidateWords = "index finishReason tokenCount avgLogprobs"
)

// geminiAnswer reads a whole answer of Gemini or one chunk of a stream.
func (a *answer) geminiAnswer() {
	a.outline(0, geminiAnswerFields, geminiAnswerWords)
	a.failed(a.get(0, "error"))
	a.e.delta = !a.whole
	for i, c := range a.elements(a.get(0, "candidates")) {
		a.geminiCandidate(i, c)
	}
	if f := a.get(0, "promptFeedback"); a.object(f) {
		a.outline(f, "blockReason blockReasonMessage safetyRatings", "")
		a.provider(a.get(f, "safetyRatings"))
		a.stop(a.get(f, "blockReason"), geminiBlocked)
	}
	a.usage(a.get(0, "usageMetadata"), a.out.report.geminiUsage)
}

// geminiCandidate reads one entry of candidates.
func (a *answer) geminiCandidate(i int, c jsonval.Pos) {
	a.outline(c, geminiCandidateFields, geminiCandidateWords)
	a.message = a.number(a.get(c, "index"), i, maxIndex)
	in := a.get(c, "content")
	a.outline(in, geminiContentFields, "role")
	for _, p := range a.elements(a.get(in, "parts")) {
		a.e.Commits = !a.whole
		a.geminiOutput(p)
	}
	a.provider(a.get(c, "safetyRatings"))
	a.shape(a.get(c, "citationMetadata"), "citationSources citations title uri", "startIndex endIndex license")
	a.logprobs(a.get(c, "logprobsResult"))
	a.opaque(a.get(c, "continuationToken"))
	a.stop(a.get(c, "finishReason"), a.geminiStop)
}

// geminiOutput reads one part of a candidate.
func (a *answer) geminiOutput(p jsonval.Pos) {
	if !a.object(p) {
		return
	}
	a.outline(p, geminiPartFields, "")
	kind := KindText
	if a.x.Kind(a.get(p, "thought")) == jsonval.KindTrue {
		kind = KindReasoning
	}
	first := len(a.c.Parts)
	if v := a.get(p, "text"); a.present(v) {
		a.geminiBlock(kind, true)
		a.text(kind, "text", v)
	}
	if v := a.get(p, "inlineData"); a.present(v) {
		a.geminiBlock(KindMedia, false)
		a.geminiBlob(v)
	}
	if v := a.get(p, "fileData"); a.present(v) {
		a.geminiBlock(KindReference, false)
		a.geminiFile(v)
	}
	if v := a.get(p, "functionCall"); a.present(v) {
		a.geminiBlock(KindToolCall, a.out.flow.more)
		a.out.flow.more = a.geminiCall(v, Run{Message: a.message, Block: a.block})
		a.out.calls = true
	}
	if v := a.get(p, "executableCode"); a.object(v) {
		a.geminiBlock(KindToolCall, false)
		a.shape(v, "code", "language id")
		a.customCall("executableCode", a.get(v, "id"), jsonval.NoPos, a.get(v, "code"))
	}
	if v := a.get(p, "codeExecutionResult"); a.object(v) {
		a.geminiBlock(KindToolResult, false)
		a.shape(v, "output", "outcome id")
		a.value(KindToolResult, "codeExecutionResult", a.get(v, "output"))
	}
	if v := a.get(p, "toolCall"); a.object(v) {
		a.geminiBlock(KindToolCall, false)
		a.outline(v, "id toolType args", "")
		a.call("toolCall", a.get(v, "id"), a.get(v, "toolType"), a.get(v, "args"))
	}
	if v := a.get(p, "toolResponse"); a.object(v) {
		a.geminiBlock(KindToolResult, false)
		a.outline(v, "id toolType response", "id toolType")
		a.value(KindToolResult, "toolResponse", a.get(v, "response"))
	}
	if v := a.get(p, "thoughtSignature"); a.present(v) {
		a.opaque(v)
		if first < len(a.c.Parts) {
			a.c.Parts[first].signature = a.idSpan(v)
		}
	}
}

// geminiBlock moves on to the block of the next part, which Gemini does not
// number: text goes on in the block of the text before it, a call in that of the
// call before it which has said so, and anything else has a block of its own.
func (a *answer) geminiBlock(kind Kind, joins bool) {
	f := &a.out.flow
	if f.message != a.message {
		*f = flow{message: a.message, block: -1}
	}
	if !joins || f.kind != kind {
		f.block++
		f.open = nil
	}
	f.kind, f.more, a.block = kind, false, f.block
}

// geminiBlocked sorts the blockReason of a prompt.
func geminiBlocked(reason []byte) Stop {
	switch string(reason) {
	case "", "BLOCK_REASON_UNSPECIFIED":
		return StopNone
	default:
		return StopPolicy
	}
}

// geminiStop sorts the finishReason of Gemini, which is STOP for an answer
// that ends in calls of functions too.
func (a *answer) geminiStop(reason []byte) Stop {
	switch string(reason) {
	case "", "FINISH_REASON_UNSPECIFIED":
		return StopNone
	case "STOP":
		if a.out.calls {
			return StopTool
		}
		return StopEnd
	case "MAX_TOKENS":
		return StopLength
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII",
		"IMAGE_SAFETY", "IMAGE_PROHIBITED_CONTENT", "IMAGE_RECITATION":
		return StopPolicy
	case "MALFORMED_FUNCTION_CALL", "UNEXPECTED_TOOL_CALL", "TOO_MANY_TOOL_CALLS",
		"MISSING_THOUGHT_SIGNATURE", "MALFORMED_RESPONSE":
		return StopError
	case "CONTINUATION":
		return StopPause
	default:
		return StopOther
	}
}
