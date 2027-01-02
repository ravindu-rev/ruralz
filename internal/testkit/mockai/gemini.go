// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockai

import (
	"github.com/ravindu-rev/ruralz/internal/ai"
)

// The API of gemini, which is a protobuf service in its JSON form:
// GenerateContentResponse of
// https://ai.google.dev/api/generate-content and
// https://github.com/googleapis/googleapis/blob/master/google/ai/generativelanguage/v1beta/generative_service.proto

// geminiParts returns the content of the answer, a part each piece.
func (e *encoder) geminiParts() []object {
	var out []object
	for _, t := range e.a.Thinking {
		out = append(out, object{{"text", t}, {"thought", true}})
	}
	// The first part behind the reasoning is signed, and by the newer models the first
	// call, or without any the last text.
	at := len(out)
	if signsCalls(e.q.model) {
		at += len(e.a.Text)
		if len(e.a.ToolCalls) == 0 {
			at--
		}
	}
	sign := func(o object) object {
		if len(e.a.Thinking) > 0 && len(out) == at {
			o = append(o, member{"thoughtSignature", e.signature()})
		}
		return o
	}
	for _, t := range e.a.Text {
		out = append(out, sign(object{{"text", t}}))
	}
	for _, c := range e.a.ToolCalls {
		args, err := arguments(c.Arguments)
		if err != nil {
			e.fail(err)
		}
		call := object{{"id", e.mint("call_")}, {"name", c.Name}, {"args", args}}
		out = append(out, sign(object{{"functionCall", call}}))
	}
	return out
}

// geminiUsage is a usage in the members of usageMetadata: promptTokenCount
// counts the cached input too, and the counts of tool use and of thoughts
// stand apart from it and from candidatesTokenCount.
func (e *encoder) geminiUsage(u ai.Usage) object {
	prompt := u.Input - e.a.ToolUsePrompt + u.CacheRead
	return object{
		{"promptTokenCount", prompt},
		{"cachedContentTokenCount", where(u.CacheRead > 0, u.CacheRead)},
		{"candidatesTokenCount", u.Output - u.Reasoning},
		{"toolUsePromptTokenCount", where(e.a.ToolUsePrompt > 0, e.a.ToolUsePrompt)},
		{"thoughtsTokenCount", where(u.Reasoning > 0, u.Reasoning)},
		{"totalTokenCount", u.Tokens()},
	}
}

// geminiResponse is one GenerateContentResponse: parts, the reason it ended
// with, "" for a chunk that ends nothing, and the usage, or omitted values.
func (e *encoder) geminiResponse(id string, parts []object, reason string, usage any) object {
	o := object{}
	switch {
	case reason != "" && e.a.Stop == StopBlocked:
		o = append(o, member{"promptFeedback", object{{"blockReason", reason}, {"safetyRatings", []object{}}}})
	case reason != "" || len(parts) > 0:
		o = append(o, member{"candidates", []object{{
			{"content", where(len(parts) > 0, object{{"parts", parts}, {"role", "model"}})},
			{"finishReason", where(reason != "", reason)},
			{"index", 0},
		}}})
	}
	return append(o, member{"usageMetadata", usage}, member{"modelVersion", e.q.model}, member{"responseId", id})
}

// geminiStream encodes a stream: Server-Sent Events with alt=sse, whose
// lines end in CRLF as the format allows
// (https://html.spec.whatwg.org/multipage/server-sent-events.html#parsing-an-event-stream),
// else one JSON array.
func (e *encoder) geminiStream() {
	first := true
	frame := func(o object) []byte {
		data := e.json(o)
		if !e.q.array {
			return append(append([]byte("data: "), data...), "\r\n\r\n"...)
		}
		open := ",\r\n"
		if first {
			open, first = "[", false
		}
		return append([]byte(open), data...)
	}
	id, parts := e.mint("mock-"), e.geminiParts()
	every := e.a.UsageAt == UsageEvery
	last := where(e.reported(), e.geminiUsage(e.use))
	for range e.a.Preamble {
		e.opening(frame(e.geminiResponse(id, nil, "", e.geminiUsage(e.grown(0, 1)))))
	}
	if e.a.Stop == StopBlocked && len(parts) > 0 {
		e.fail(errBlocked)
	}
	reason := e.can.reason(e.a)
	for i, p := range parts {
		if e.a.Join && i == len(parts)-1 {
			e.piece(frame(e.geminiResponse(id, []object{p}, reason, last)))
			e.events[len(e.events)-1].usage = e.reported()
			break
		}
		usage := where(every, e.geminiUsage(e.grown(i+1, len(parts)+1)))
		e.piece(frame(e.geminiResponse(id, []object{p}, "", usage)))
	}
	if !e.a.Join {
		e.ending(frame(e.geminiResponse(id, nil, reason, last)), e.reported())
	}
	if e.q.array {
		e.ending([]byte("]"), false)
	}
}

// geminiDocument encodes an answer that is no stream.
func (e *encoder) geminiDocument() object {
	parts := e.geminiParts()
	if e.a.Stop == StopBlocked && len(parts) > 0 {
		e.fail(errBlocked)
	}
	return e.geminiResponse(e.mint("mock-"), parts, e.can.reason(e.a), where(e.reported(), e.geminiUsage(e.use)))
}
