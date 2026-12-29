// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// The fields of an answer of Anthropic Messages and of the events of a
// stream
// (https://github.com/anthropics/anthropic-sdk-python/tree/main/src/anthropic/types,
// https://platform.claude.com/docs/en/build-with-claude/streaming).
const (
	messagesAnswerFields = "content container usage error stop_details stop_sequence diagnostics request_id " +
		messagesAnswerWords
	messagesAnswerWords = "id type role model stop_reason"
	messagesEventFields = "type index message content_block delta usage error context_management request_id"

	messagesOutputFields = "type text citations thinking signature data id name input caller tool_use_id " +
		"server_name toolset_name content is_error"
	messagesDeltaFields = "type text partial_json citation thinking signature encrypted_content " +
		"stop_reason stop_sequence stop_details container"
)

// messagesAnswer reads a whole answer of Anthropic Messages or one event of
// a stream. Events and blocks of other types are for the client to know, and
// text for a detector.
func (a *answer) messagesAnswer() {
	if a.message = 0; a.whole {
		a.messagesMessageAnswer(0)
		a.failed(a.get(0, "error"))
		return
	}
	a.outline(0, messagesEventFields, "type index request_id")
	switch a.event() {
	case "message_start":
		a.messagesMessageAnswer(a.get(0, "message"))
	case "content_block_start":
		a.block = a.number(a.get(0, "index"), 0, maxIndex)
		a.e.delta = true
		a.messagesOutput(a.get(0, "content_block"))
	case "content_block_delta":
		a.block = a.number(a.get(0, "index"), 0, maxIndex)
		a.e.Commits = true
		a.messagesDelta(a.get(0, "delta"))
	case "content_block_stop":
		a.ends(a.number(a.get(0, "index"), 0, maxIndex))
	case "message_delta":
		d := a.get(0, "delta")
		a.outline(d, messagesDeltaFields, "")
		a.messagesEnd(d)
		a.usage(a.get(0, "usage"), a.out.report.messagesUsage)
	case "message_stop":
		a.out.Ended = true
	case "error":
		a.failed(0)
	default:
	}
}

// messagesMessageAnswer reads a message: the whole answer, or the empty one
// that a stream starts with.
func (a *answer) messagesMessageAnswer(m jsonval.Pos) {
	a.outline(m, messagesAnswerFields, messagesAnswerWords)
	a.minted(a.get(m, "id"))
	for i, b := range a.elements(a.get(m, "content")) {
		a.block = i
		a.messagesOutput(b)
	}
	a.messagesEnd(m)
	a.usage(a.get(m, "usage"), a.out.report.messagesUsage)
}

// messagesEnd reads what a message or its last delta says about its end,
// and the container it ran code in.
func (a *answer) messagesEnd(m jsonval.Pos) {
	a.stop(a.get(m, "stop_reason"), messagesStop)
	a.shape(a.get(m, "stop_details"), "explanation", "type category")
	if c := a.get(m, "container"); a.x.Kind(c) == jsonval.KindObjectStart {
		a.outline(c, "id expires_at skills", "expires_at")
		a.minted(a.get(c, "id"))
		a.shape(a.get(c, "skills"), "", "type skill_id version")
	}
}

// messagesOutput reads one content block, or the start of one in a stream,
// whose text follows.
func (a *answer) messagesOutput(b jsonval.Pos) {
	if !a.object(b) {
		return
	}
	a.outline(b, messagesOutputFields, "")
	switch typ := a.typeOf(b); {
	case typ == "text":
		a.text(KindText, typ, a.get(b, "text"))
		a.citations(a.get(b, "citations"))
	case typ == "thinking":
		a.text(KindReasoning, typ, a.get(b, "thinking"))
		a.opaque(a.get(b, "signature"))
	case typ == "redacted_thinking":
		data := a.get(b, "data")
		a.uninspected(KindReference, typ, data)
		a.opaque(data)
	case typ == "tool_use", typ == "server_tool_use", typ == "mcp_tool_use":
		input := a.get(b, "input")
		if !a.whole && a.x.Kind(input) == jsonval.KindObjectStart && a.x.Len(input) == 0 {
			// The arguments follow, in pieces.
			input = jsonval.NoPos
		}
		a.call(typ, a.get(b, "id"), a.get(b, "name"), input)
		a.shape(a.get(b, "caller"), "", "type tool_id")
		a.setting(a.get(b, "server_name"))
		a.setting(a.get(b, "toolset_name"))
		a.out.calls = a.out.calls || typ == "tool_use"
	case strings.HasSuffix(typ, "_tool_result"):
		a.shape(a.get(b, "caller"), "", "type tool_id")
		a.messagesResult(typ, a.get(b, "tool_use_id"), a.get(b, "content"))
	default:
	}
}

// messagesResult reads what a tool that Anthropic ran has answered: text
// but for what only the provider can read.
func (a *answer) messagesResult(typ string, id, v jsonval.Pos) {
	at := a.block
	a.plain(v)
	for q := range a.all(v) {
		if a.x.Kind(q) != jsonval.KindName {
			continue
		}
		switch name := a.word(q); {
		case bytes.HasPrefix(name, []byte("encrypted_")) && a.marked(q):
			a.opaque(q + 1)
		case has("type media_type page_age retrieved_at return_code error_code file_type file_id tool_name", name):
			a.setting(q + 1)
		case string(name) == "source" && a.x.Is(a.x.Get(q+1, "type"), "base64"):
			a.block = at
			a.uninspected(KindMedia, typ, a.x.Get(q+1, "data"))
		}
	}
	a.block = at
	p := a.add(KindToolResult, typ, v)
	p.ID = a.idSpan(id)
	a.callID(id)
	a.scalars(v)
}

// messagesDelta reads what an event adds to a content block.
func (a *answer) messagesDelta(d jsonval.Pos) {
	if !a.object(d) {
		return
	}
	a.outline(d, messagesDeltaFields, "")
	a.e.delta = true
	switch typ := a.typeOf(d); typ {
	case "text_delta":
		a.text(KindText, typ, a.get(d, "text"))
	case "input_json_delta":
		a.call(typ, jsonval.NoPos, jsonval.NoPos, a.get(d, "partial_json"))
	case "thinking_delta":
		a.text(KindReasoning, typ, a.get(d, "thinking"))
	case "signature_delta":
		a.signed = a.block + 1
		a.opaque(a.get(d, "signature"))
	case "citations_delta":
		a.citation(a.get(d, "citation"))
	case "compaction_delta":
		a.opaque(a.get(d, "encrypted_content"))
	default:
	}
}

// messagesStop sorts the stop_reason of Anthropic Messages
// (https://platform.claude.com/docs/en/build-with-claude/handling-stop-reasons).
func messagesStop(reason []byte) Stop {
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
	case "pause_turn", "server_timeout":
		return StopPause
	case "refusal":
		return StopPolicy
	case "schema_enforcement_failed":
		// The output does not follow the schema and is to be thrown away.
		return StopError
	default:
		return StopOther
	}
}
