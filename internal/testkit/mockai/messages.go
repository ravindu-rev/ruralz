// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockai

import (
	"strings"

	"github.com/ravindu-rev/ruralz/internal/ai"
)

// The Messages API of anthropic: the events of
// https://platform.claude.com/docs/en/build-with-claude/streaming, the
// message of
// https://github.com/anthropics/anthropic-sdk-python/blob/main/src/anthropic/types/message.py
// and the refusals of
// https://platform.claude.com/docs/en/test-and-evaluate/strengthen-guardrails/handle-streaming-refusals

// signature signs the reasoning of an answer.
const signature = "bW9jay1zaWduYXR1cmU="

// block is one content block of a message.
type block struct {
	kind string
	call ToolCall
}

// blocks returns the content blocks of the answer.
func (e *encoder) blocks() []block {
	var out []block
	if len(e.a.Thinking) > 0 {
		out = append(out, block{kind: "thinking"})
	}
	if len(e.a.Text) > 0 {
		out = append(out, block{kind: "text"})
	}
	for _, c := range e.a.ToolCalls {
		out = append(out, block{kind: "tool_use", call: c})
	}
	return out
}

// container is the container the answer ran in; null for none.
func (e *encoder) container() any {
	if !e.a.Container {
		return nil
	}
	id := e.q.container
	if id == "" {
		id = e.store("container_")
	}
	return object{{"id", id}, {"expires_at", expiresText}, {"skills", nil}}
}

// refusal is what the message says of a refusal; null for any other end.
func (e *encoder) refusal() any {
	return orNull(e.a.Stop == StopRefused, object{
		{"type", "refusal"},
		{"category", "general_harms"},
		{"explanation", "The request was declined by the content policy."},
	})
}

// message is a Message with the content and the end given. In one of bedrock the ID and
// the model have forms of their own.
func (e *encoder) message(content []object, container, reason, details any, usage object) object {
	id, model := "msg_", e.q.model
	if e.q.wire == wireInvoke {
		id, model = "msg_bdrk_", claudeName(model)
	}
	return object{
		{"id", e.mint(id)},
		{"type", "message"},
		{"role", "assistant"},
		{"model", model},
		{"content", content},
		{"stop_reason", reason},
		{"stop_sequence", nil},
		{"stop_details", details},
		{"container", container},
		{"usage", where(e.reported(), usage)},
	}
}

// messagesUsage is a usage in the members of anthropic, whose input_tokens
// are those the Prompt Cache neither gave nor took
// (https://github.com/anthropics/anthropic-sdk-python/blob/main/src/anthropic/types/usage.py).
func messagesUsage(u ai.Usage) object {
	return append(object{
		{"input_tokens", u.Input},
		{"cache_creation_input_tokens", u.CacheWrite + u.ExtendedCacheWrite},
		{"cache_read_input_tokens", u.CacheRead},
		{"cache_creation", object{
			{"ephemeral_5m_input_tokens", u.CacheWrite}, {"ephemeral_1h_input_tokens", u.ExtendedCacheWrite},
		}},
		{"service_tier", "standard"},
	}, messagesOutput(u)...)
}

// messagesDelta is the usage of a message_delta event, whose counts are
// cumulative. It has the output counts alone, or with input those of the
// input too, as after a server tool
// (https://platform.claude.com/docs/en/build-with-claude/streaming).
func messagesDelta(u ai.Usage, input bool) object {
	return append(object{
		{"input_tokens", where(input, u.Input)},
		{"cache_creation_input_tokens", where(input, u.CacheWrite+u.ExtendedCacheWrite)},
		{"cache_read_input_tokens", where(input, u.CacheRead)},
	}, messagesOutput(u)...)
}

// messagesOutput are the counts of the output and of the server tools.
func messagesOutput(u ai.Usage) object {
	return object{
		{"output_tokens", u.Output},
		{"output_tokens_details", where(u.Reasoning > 0, object{{"thinking_tokens", u.Reasoning}})},
		{"server_tool_use", where(u.WebSearches+u.WebFetches > 0, object{
			{"web_search_requests", u.WebSearches}, {"web_fetch_requests", u.WebFetches},
		})},
	}
}

// messagesStream encodes a stream of Messages, of anthropic or of bedrock.
func (e *encoder) messagesStream() {
	event := func(kind string, members ...member) []byte {
		return e.messagesEvent(kind, append(object{{"type", kind}}, members...))
	}
	container := e.container()
	// message_start has the whole input and the first output token.
	begun := e.use
	begun.Output, begun.Reasoning, begun.WebSearches, begun.WebFetches = min(1, e.use.Output), 0, 0, 0
	e.opening(event("message_start", member{"message", e.message([]object{}, container, nil, nil, messagesUsage(begun))}))
	pings := e.a.Preamble
	if e.q.wire == wireMessages {
		pings++
	}
	ping := func() {
		for ; pings > 0; pings-- {
			e.opening(event("ping"))
		}
	}
	for i, b := range e.blocks() {
		index := member{"index", i}
		start := object{{"type", "text"}, {"text", ""}}
		switch b.kind {
		case "thinking":
			start = object{{"type", "thinking"}, {"thinking", ""}, {"signature", ""}}
		case "tool_use":
			start = object{{"type", "tool_use"}, {"id", e.mint("toolu_")}, {"name", b.call.Name}, {"input", object{}}}
		}
		e.opening(event("content_block_start", index, member{"content_block", start}))
		ping()
		change := func(kind, name, text string) []byte {
			return event("content_block_delta", index, member{"delta", object{{"type", kind}, {name, text}}})
		}
		switch b.kind {
		case "thinking":
			for _, t := range e.a.Thinking {
				e.piece(change("thinking_delta", "thinking", t))
			}
			e.content(change("signature_delta", "signature", signature))
		case "tool_use":
			for _, a := range b.call.Arguments {
				e.piece(change("input_json_delta", "partial_json", a))
			}
		default:
			for _, t := range e.a.Text {
				e.piece(change("text_delta", "text", t))
			}
		}
		e.opening(event("content_block_stop", index))
	}
	ping()
	end := func(reason, details any, u ai.Usage) []byte {
		return event("message_delta",
			member{"delta", object{
				{"stop_reason", reason},
				{"stop_sequence", nil},
				{"stop_details", where(details != nil, details)},
				{"container", where(container != nil, container)},
			}},
			member{"usage", where(e.reported(), messagesDelta(u, e.a.UsageAt == UsageEvery || u.WebSearches+u.WebFetches > 0))})
	}
	if e.a.UsageAt == UsageEvery {
		steps := max(e.total, 2)
		for k := 1; k < steps; k++ {
			e.opening(end(nil, nil, e.grown(k, steps)))
		}
	}
	e.ending(end(e.can.reason(e.a), e.refusal(), e.use), true)
	e.ending(event("message_stop"), false)
}

// messagesDocument encodes a message that is no stream.
func (e *encoder) messagesDocument() object {
	content := []object{}
	for _, b := range e.blocks() {
		switch b.kind {
		case "thinking":
			content = append(content, object{{"type", "thinking"}, {"thinking", strings.Join(e.a.Thinking, "")}, {"signature", signature}})
		case "tool_use":
			input, err := arguments(b.call.Arguments)
			if err != nil {
				e.fail(err)
			}
			content = append(content, object{{"type", "tool_use"}, {"id", e.mint("toolu_")}, {"name", b.call.Name}, {"input", input}})
		default:
			content = append(content, object{{"type", "text"}, {"text", strings.Join(e.a.Text, "")}, {"citations", nil}})
		}
	}
	return append(e.message(content, e.container(), e.can.reason(e.a), e.refusal(), messagesUsage(e.use)), e.guarded(true)...)
}
