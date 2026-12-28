// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockai

import (
	"strings"
)

// The /api/ surface of ollama: https://docs.ollama.com/api/chat, streamed as
// https://docs.ollama.com/api/streaming says: one JSON object a line, the
// last one with done set and the counts.

// duration is every duration an answer reports, in nanoseconds: no clock is
// read.
const duration = 1000000

// ollamaCalls returns the tool calls of the answer, which ollama sends
// whole.
func (e *encoder) ollamaCalls() []object {
	var out []object
	for i, c := range e.a.ToolCalls {
		args, err := arguments(c.Arguments)
		if err != nil {
			e.fail(err)
		}
		out = append(out, object{{"id", e.mint("call_")}, {"function", object{{"index", i}, {"name", c.Name}, {"arguments", args}}}})
	}
	return out
}

// ollamaResponse is one ChatResponse: a message and, once done, the reason
// and the counts.
func (e *encoder) ollamaResponse(members object, finished bool) object {
	has := func(name string) bool {
		for _, m := range members {
			if m.name == name {
				return true
			}
		}
		return false
	}
	message := object{{"role", "assistant"}, {"content", where(!has("content"), "")}}
	o := object{
		{"model", e.q.model},
		{"created_at", createdText},
		{"message", append(message, members...)},
		{"done", finished},
	}
	if !finished {
		return o
	}
	u, counts := e.use, e.reported()
	return append(o, object{
		{"done_reason", e.can.reason(e.a)},
		{"total_duration", 3 * duration},
		{"load_duration", duration},
		{"prompt_eval_count", where(counts, u.Input+u.CacheRead)},
		{"prompt_eval_cached_count", where(counts && u.CacheRead > 0, u.CacheRead)},
		{"prompt_eval_duration", duration},
		{"eval_count", where(counts, u.Output)},
		{"eval_duration", duration},
	}...)
}

// ollamaStream encodes a stream of JSON lines.
func (e *encoder) ollamaStream() {
	var parts []object
	for _, t := range e.a.Thinking {
		parts = append(parts, object{{"thinking", t}})
	}
	for _, t := range e.a.Text {
		parts = append(parts, object{{"content", t}})
	}
	for _, c := range e.ollamaCalls() {
		parts = append(parts, object{{"tool_calls", []object{c}}})
	}
	line := func(members object, finished bool) []byte {
		return append(e.json(e.ollamaResponse(members, finished)), '\n')
	}
	for i, p := range parts {
		if e.a.Join && i == len(parts)-1 {
			e.piece(line(p, true))
			e.events[len(e.events)-1].usage = e.reported()
			return
		}
		e.piece(line(p, false))
	}
	e.ending(line(nil, true), e.reported())
}

// ollamaDocument encodes an answer that is no stream.
func (e *encoder) ollamaDocument() object {
	calls := e.ollamaCalls()
	return e.ollamaResponse(object{
		{"content", strings.Join(e.a.Text, "")},
		{"thinking", where(len(e.a.Thinking) > 0, strings.Join(e.a.Thinking, ""))},
		{"tool_calls", where(len(calls) > 0, calls)},
	}, true)
}
