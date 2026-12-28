// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockai

import (
	"strings"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Chat Completions, as openai documents it and as mistral and the /v1/
// surface of ollama answer it:
//
//   - https://github.com/openai/openai-python/blob/main/src/openai/types/chat/chat_completion_chunk.py
//     and chat_completion.py beside it; the usage of a stream comes in a chunk
//     of its own, only with stream_options.include_usage
//     (https://github.com/openai/openai-python/blob/main/src/openai/types/chat/chat_completion_stream_options_param.py)
//   - https://docs.mistral.ai/openapi.yaml, CompletionChunk and
//     ChatCompletionResponse
//   - https://docs.ollama.com/api/openai-compatibility

// created is the time every answer bears, in seconds: no clock is read.
const created = 1767225600

// createdText is created as RFC 3339.
const createdText = "2026-01-01T00:00:00Z"

// expires is when the stored state of an answer ends.
const (
	expires     = created + 3600
	expiresText = "2026-01-01T01:00:00Z"
)

// done ends a stream of Chat Completions.
const done = "data: [DONE]\n\n"

// audioData is the sound of a spoken answer, in base64.
const audioData = "UklGRgAAAABXQVZF"

// delta is the content of one chunk, and whether it is a piece.
type delta struct {
	members object
	piece   bool
}

// chatDeltas returns the content of a, chunk by chunk.
func (e *encoder) chatDeltas() []delta {
	var out []delta
	piece := func(name string, v any) { out = append(out, delta{object{{name, v}}, true}) }
	for _, t := range e.a.Thinking {
		if e.d == v1alpha1.AIDialectOllama {
			piece("reasoning", t)
		} else {
			piece("content", thinkingChunks(t))
		}
	}
	for _, t := range e.a.Text {
		piece("content", t)
	}
	for _, t := range e.a.Refusal {
		piece("refusal", t)
	}
	if len(e.a.Audio) > 0 {
		out = append(out, delta{object{{"audio", object{{"id", e.store("audio_")}}}}, false})
		for _, t := range e.a.Audio {
			piece("audio", object{{"transcript", t}})
		}
		out = append(out, delta{object{{"audio", object{{"data", audioData}}}}, false})
	}
	for i, c := range e.a.ToolCalls {
		if e.wholeCalls() {
			piece("tool_calls", []object{e.chatCall(i, c, true)})
			continue
		}
		out = append(out, delta{object{{"tool_calls", []object{e.chatCall(i, ToolCall{Name: c.Name}, true)}}}, false})
		for _, a := range c.Arguments {
			piece("tool_calls", []object{{{"index", i}, {"function", object{{"arguments", a}}}}})
		}
	}
	return out
}

// chatCall is the call c, the i-th of the answer. Only a chunk numbers it.
func (e *encoder) chatCall(i int, c ToolCall, chunk bool) object {
	id := e.mint("call_")
	if e.d == v1alpha1.AIDialectMistral {
		id = id[len(id)-9:] // mistral takes back only nine characters
	}
	return object{
		{"index", where(chunk || e.d != v1alpha1.AIDialectOpenAI, i)},
		{"id", id},
		{"type", "function"},
		{"function", object{{"name", c.Name}, {"arguments", strings.Join(c.Arguments, "")}}},
	}
}

// thinkingChunks is reasoning as a content of mistral.
func thinkingChunks(text string) []object {
	return []object{{{"type", "thinking"}, {"thinking", []object{{{"type", "text"}, {"text", text}}}}}}
}

// chatID makes the ID of a completion.
func (e *encoder) chatID() string {
	if e.d == v1alpha1.AIDialectMistral {
		return e.mint("cmpl-")
	}
	return e.mint("chatcmpl-")
}

// chatStream encodes a stream of Chat Completions.
func (e *encoder) chatStream() {
	id := e.chatID()
	e.id = id
	openAI, mistral := e.d == v1alpha1.AIDialectOpenAI, e.d == v1alpha1.AIDialectMistral
	reports := e.reported() && (mistral || e.q.usage)
	chunk := func(choices []object, usage any) []byte {
		return e.sse("", object{
			{"id", id},
			{"object", "chat.completion.chunk"},
			{"created", created},
			{"model", e.q.model},
			{"service_tier", where(openAI, "default")},
			{"system_fingerprint", where(!mistral, "fp_mock")},
			{"choices", choices},
			{"usage", usage},
		})
	}
	// A chunk without the usage says so where the stream has one.
	none := where(mistral || openAI && e.q.usage, nil)
	choice := func(d object, finish any) []object {
		return []object{{{"index", 0}, {"delta", d}, {"logprobs", where(openAI, nil)}, {"finish_reason", finish}}}
	}
	reason := e.can.reason(e.a)
	deltas := e.chatDeltas()
	if e.d == v1alpha1.AIDialectOllama && len(deltas) > 0 {
		// The first delta of ollama carries the role.
		deltas[0].members = append(object{{"role", "assistant"}}, deltas[0].members...)
	} else {
		opening := object{{"role", "assistant"}, {"content", ""}, {"refusal", where(openAI, nil)}}
		e.content(chunk(choice(opening, nil), none))
	}
	inFinish := mistral && reports && e.a.UsageAt != UsageAfter
	for i, d := range deltas {
		finish, usage := any(nil), none
		if e.a.Join && i == len(deltas)-1 {
			finish = reason
			if inFinish {
				usage = e.chatUsage(e.use)
			}
		}
		data := chunk(choice(d.members, finish), usage)
		if d.piece {
			e.piece(data)
		} else {
			e.content(data)
		}
		e.events[len(e.events)-1].usage = finish != nil && inFinish
	}
	if len(e.a.Audio) > 0 {
		e.content(chunk([]object{{{"index", 0}, {"delta", object{{"audio", object{{"expires_at", expires}}}}}}}, none))
	}
	last := object{}
	if mistral {
		last = object{{"content", ""}}
	}
	if !e.a.Join {
		usage := none
		if inFinish {
			usage = e.chatUsage(e.use)
		}
		e.ending(chunk(choice(last, reason), usage), inFinish)
	}
	if reports && !inFinish {
		e.ending(chunk([]object{}, e.chatUsage(e.use)), true)
	}
	e.ending([]byte(done), false)
}

// chatDocument encodes an answer of Chat Completions that is no stream.
func (e *encoder) chatDocument() object {
	openAI := e.d == v1alpha1.AIDialectOpenAI
	text := strings.Join(e.a.Text, "")
	var content any = text
	switch {
	case e.d == v1alpha1.AIDialectMistral && len(e.a.Thinking) > 0:
		parts := thinkingChunks(strings.Join(e.a.Thinking, ""))
		if text != "" {
			parts = append(parts, object{{"type", "text"}, {"text", text}})
		}
		content = parts
	case openAI && text == "":
		content = nil
	}
	calls := make([]object, 0, len(e.a.ToolCalls))
	for i, c := range e.a.ToolCalls {
		calls = append(calls, e.chatCall(i, c, false))
	}
	audio := any(omitted{})
	if len(e.a.Audio) > 0 {
		audio = object{
			{"id", e.store("audio_")},
			{"data", audioData},
			{"expires_at", expires},
			{"transcript", strings.Join(e.a.Audio, "")},
		}
	}
	return object{
		{"id", e.chatID()},
		{"object", "chat.completion"},
		{"created", created},
		{"model", e.q.model},
		{"choices", []object{{
			{"index", 0},
			{"message", object{
				{"role", "assistant"},
				{"content", content},
				{"reasoning", where(e.d == v1alpha1.AIDialectOllama && len(e.a.Thinking) > 0, strings.Join(e.a.Thinking, ""))},
				{"refusal", where(openAI, orNull(len(e.a.Refusal) > 0, strings.Join(e.a.Refusal, "")))},
				{"annotations", where(openAI, []object{})},
				{"audio", audio},
				{"tool_calls", where(len(calls) > 0, calls)},
			}},
			{"logprobs", where(openAI, nil)},
			{"finish_reason", e.can.reason(e.a)},
		}}},
		{"usage", where(e.reported(), e.chatUsage(e.use))},
		{"service_tier", where(openAI, "default")},
		{"system_fingerprint", where(e.d != v1alpha1.AIDialectMistral, "fp_mock")},
	}
}

// chatUsage is a usage in the members of Chat Completions, whose
// prompt_tokens count the cached input too
// (https://developers.openai.com/api/docs/guides/prompt-caching).
func (e *encoder) chatUsage(u ai.Usage) object {
	openAI := e.d == v1alpha1.AIDialectOpenAI
	return object{
		{"prompt_tokens", u.AllInput()},
		{"completion_tokens", u.Output},
		{"total_tokens", u.Tokens()},
		{"prompt_tokens_details", where(e.d != v1alpha1.AIDialectOllama || u.CacheRead > 0, object{
			{"cached_tokens", u.CacheRead},
			{"cache_write_tokens", where(openAI, u.CacheWrite+u.ExtendedCacheWrite)},
			{"audio_tokens", where(openAI, 0)},
		})},
		{"completion_tokens_details", where(openAI, object{
			{"reasoning_tokens", u.Reasoning},
			{"audio_tokens", 0},
			{"accepted_prediction_tokens", 0},
			{"rejected_prediction_tokens", 0},
		})},
	}
}
