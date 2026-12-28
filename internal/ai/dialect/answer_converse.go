// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// The fields of an answer of Bedrock Converse and of the events of a stream
// (https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Converse.html,
// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ConverseStream.html).
const (
	converseAnswerFields = "output stopReason usage metrics trace additionalModelResponseFields " +
		"performanceConfig serviceTier"
	// A payload has p for padding, which hides its length.
	converseEventFields = "start delta usage metrics trace additionalModelResponseFields performanceConfig " +
		"serviceTier " + converseEventWords
	converseEventWords  = "contentBlockIndex role stopReason p"
	converseDeltaFields = "text toolUse toolResult reasoningContent citation image"
)

// converseAnswer reads a whole answer of Converse or one event of
// ConverseStream, whose name is in the headers of its message.
func (a *answer) converseAnswer() {
	if a.message = 0; a.whole {
		a.outline(0, converseAnswerFields, "")
		m := a.get(0, "output", "message")
		a.outline(m, "role content", "role")
		for i, b := range a.elements(a.get(m, "content")) {
			// A citationsContent has its text in a list, and is one block for all that.
			first := len(a.c.Parts)
			if typ, v := a.union(b, converseBlockFields); typ != "" {
				a.converseBlock(typ, v, true)
			}
			a.inBlock(first, i)
		}
		a.stop(a.get(0, "stopReason"), converseStop)
		a.converseMetadata()
		return
	}
	a.outline(0, converseEventFields, converseEventWords)
	a.block = a.number(a.get(0, "contentBlockIndex"), 0, maxIndex)
	switch a.e.framed.name {
	case "contentBlockStart":
		a.converseStart(a.get(0, "start"))
	case "contentBlockDelta":
		a.e.Commits, a.e.delta = true, true
		a.converseDelta(a.get(0, "delta"))
	case "contentBlockStop":
		a.ends(a.block)
	case "messageStop":
		a.stop(a.get(0, "stopReason"), converseStop)
	case "metadata":
		a.converseMetadata()
		a.out.Ended, a.last = true, true
	default:
	}
}

// converseMetadata reads the usage. What a guardrail reports in trace is
// text, since it may quote what it found.
func (a *answer) converseMetadata() {
	a.usage(a.get(0, "usage"), a.out.report.converseUsage)
	a.provider(a.get(0, "metrics"))
	a.provider(a.get(0, "performanceConfig"))
	a.provider(a.get(0, "serviceTier"))
	a.provider(a.get(0, "trace", "promptRouter"))
}

// converseStart reads the start of a content block, which only the block of
// a tool and that of an image have.
func (a *answer) converseStart(s jsonval.Pos) {
	switch typ, v := a.union(s, "toolUse toolResult image"); typ {
	case "toolUse":
		a.outline(v, "toolUseId name type", "type")
		if t := a.typeOf(v); t != "" {
			typ = t
		}
		a.call(typ, a.get(v, "toolUseId"), a.get(v, "name"), jsonval.NoPos)
	case "toolResult":
		a.outline(v, "toolUseId type status", "type status")
		a.setting(a.get(v, "toolUseId"))
	case "image":
		a.outline(v, "format", "format")
	default:
	}
}

// converseDelta reads what an event adds to a content block.
func (a *answer) converseDelta(d jsonval.Pos) {
	switch typ, v := a.union(d, converseDeltaFields); typ {
	case "text":
		a.text(KindText, typ, v)
	case "toolUse":
		a.outline(v, "input", "")
		a.call(typ, jsonval.NoPos, jsonval.NoPos, a.get(v, "input"))
	case "toolResult":
		// A list of pieces, each with a text or a json
		// (https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ToolResultBlockDelta.html).
		first := len(a.c.Texts)
		a.value(KindToolResult, typ, v)
		for _, b := range a.elements(v) {
			for k, e := range a.members(b) {
				if a.x.Is(k, "text") {
					a.strandAt(strandText, first, e)
				}
			}
		}
	case "reasoningContent":
		switch name, e := a.union(v, "text signature redactedContent"); name {
		case "text":
			a.text(KindReasoning, typ, e)
		case "signature":
			a.opaque(e)
		case "redactedContent":
			a.uninspected(KindReference, name, e)
			a.opaque(e)
		default:
		}
	case "citation":
		a.shape(v, converseCitationNames, "")
	case "image":
		a.outline(v, "source error", "")
		a.converseSource(typ, a.get(v, "source"))
	default:
	}
}

// converseStop sorts the stopReason of Converse.
func converseStop(reason []byte) Stop {
	switch string(reason) {
	case "":
		return StopNone
	case "end_turn":
		return StopEnd
	case "stop_sequence":
		return StopSequence
	case "max_tokens", "model_context_window_exceeded":
		return StopLength
	case "tool_use":
		return StopTool
	case "content_filtered":
		return StopPolicy
	case "guardrail_intervened":
		return StopGuardrail
	case "malformed_model_output", "malformed_tool_use":
		return StopError
	default:
		return StopOther
	}
}
