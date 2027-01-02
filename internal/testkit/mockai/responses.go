// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockai

import (
	"strings"

	"github.com/ravindu-rev/ruralz/internal/ai"
)

// Responses, as openai documents it: the object
// https://github.com/openai/openai-python/blob/main/src/openai/types/responses/response.py
// and the events
// https://github.com/openai/openai-python/blob/main/src/openai/types/responses/response_stream_event.py

// code is the program of a code interpreter call.
const code = "print(6 * 7)"

// item is one output item of a Response: its kind, the ID of its stored
// state and what it holds.
type item struct {
	kind string
	id   string
	// call is the call of a function_call item, container the container of a
	// code_interpreter_call.
	call      ToolCall
	callID    string
	container string
}

// items returns the output items of the answer.
func (e *encoder) items() []item {
	var out []item
	if len(e.a.Thinking) > 0 {
		out = append(out, item{kind: "reasoning", id: e.store("rs_")})
	}
	if e.a.Container {
		container := e.q.container
		if container == "" {
			container = e.store("cntr_")
		}
		out = append(out, item{kind: "code_interpreter_call", id: e.store("ci_"), container: container})
	}
	if len(e.a.Text) > 0 || len(e.a.Refusal) > 0 {
		out = append(out, item{kind: "message", id: e.store("msg_")})
	}
	for _, c := range e.a.ToolCalls {
		out = append(out, item{kind: "function_call", id: e.store("fc_"), call: c, callID: e.mint("call_")})
	}
	return out
}

// outputText and outputRefusal are the parts of a message.
func outputText(text string) object {
	return object{{"type", "output_text"}, {"text", text}, {"annotations", []object{}}}
}

func outputRefusal(text string) object { return object{{"type", "refusal"}, {"refusal", text}} }

// whole is the item with everything it holds, or, when begun is set, as it
// is announced.
func (e *encoder) whole(i item, begun bool) object {
	status := "completed"
	join := func(pieces []string) string { return strings.Join(pieces, "") }
	if begun {
		status = "in_progress"
		join = func([]string) string { return "" }
	}
	switch i.kind {
	case "reasoning":
		summary := []object{}
		if !begun {
			summary = append(summary, object{{"type", "summary_text"}, {"text", join(e.a.Thinking)}})
		}
		return object{{"id", i.id}, {"type", i.kind}, {"summary", summary}, {"encrypted_content", where(e.q.sealed && !begun, e.signature())}}
	case "code_interpreter_call":
		return object{
			{"id", i.id},
			{"type", i.kind},
			{"status", status},
			{"container_id", i.container},
			{"code", join([]string{code})},
			{"outputs", nil},
		}
	case "function_call":
		return object{
			{"id", i.id},
			{"type", i.kind},
			{"status", status},
			{"arguments", join(i.call.Arguments)},
			{"call_id", i.callID},
			{"name", i.call.Name},
		}
	default:
		content := []object{}
		if !begun && len(e.a.Text) > 0 {
			content = append(content, outputText(join(e.a.Text)))
		}
		if !begun && len(e.a.Refusal) > 0 {
			content = append(content, outputRefusal(join(e.a.Refusal)))
		}
		return object{{"id", i.id}, {"type", i.kind}, {"status", status}, {"role", "assistant"}, {"content", content}}
	}
}

// outcome is the status of the Response as the answer ends.
func (e *encoder) outcome() string {
	switch {
	case e.a.Stop == StopFailed:
		return "failed"
	case e.a.Stop != StopEnd || e.a.Reason != "":
		return "incomplete"
	default:
		return "completed"
	}
}

// response is the Response object: in progress while begun is set, else as
// the answer ended.
func (e *encoder) response(id string, items []item, begun bool) object {
	status, output := "in_progress", []object{}
	var failure, incomplete, usage any
	if !begun {
		status = e.outcome()
		switch status {
		case "failed":
			failure = object{{"code", e.can.reason(e.a)}, {"message", "The model failed to generate a response."}}
		case "incomplete":
			incomplete = object{{"reason", e.can.reason(e.a)}}
		}
		for _, i := range items {
			output = append(output, e.whole(i, false))
		}
		usage = orNull(e.reported(), responsesUsage(e.use))
	}
	searches := e.use.WebSearches
	return object{
		{"id", id},
		{"object", "response"},
		{"created_at", created},
		{"status", status},
		{"error", failure},
		{"incomplete_details", incomplete},
		{"instructions", nil},
		{"model", e.q.model},
		{"output", output},
		{"parallel_tool_calls", true},
		{"previous_response_id", orNull(e.q.previous != "", e.q.previous)},
		{"tool_choice", "auto"},
		{"tools", []object{}},
		{"usage", usage},
		{"tool_usage", where(!begun && e.reported() && searches > 0, object{
			{"image_gen", object{
				{"input_tokens", 0},
				{"input_tokens_details", object{{"image_tokens", 0}, {"text_tokens", 0}}},
				{"output_tokens", 0},
				{"total_tokens", 0},
			}},
			{"web_search", object{{"num_requests", searches}}},
		})},
	}
}

// responsesUsage is a usage in the members of Responses, whose input_tokens
// count the cached input too
// (https://github.com/openai/openai-python/blob/main/src/openai/types/responses/response_usage.py).
func responsesUsage(u ai.Usage) object {
	return object{
		{"input_tokens", u.AllInput()},
		{"input_tokens_details", object{
			{"cached_tokens", u.CacheRead},
			{"cache_write_tokens", u.CacheWrite + u.ExtendedCacheWrite},
			{"cache_write_tokens_details", object{{"ttl_30m_tokens", u.CacheWrite}, {"ttl_12h_tokens", u.ExtendedCacheWrite}}},
		}},
		{"output_tokens", u.Output},
		{"output_tokens_details", object{{"reasoning_tokens", u.Reasoning}}},
		{"total_tokens", u.Tokens()},
	}
}

// responsesStream encodes a stream of Responses: typed events, numbered, and
// no [DONE].
func (e *encoder) responsesStream() {
	n := 0
	frame := func(kind string, members ...member) []byte {
		data := e.sse(kind, append(append(object{{"type", kind}}, members...), member{"sequence_number", n}))
		n++
		return data
	}
	id, items := e.store("resp_"), e.items()
	for _, kind := range []string{"response.created", "response.in_progress"} {
		e.opening(frame(kind, member{"response", e.response(id, nil, true)}))
	}
	for at, i := range items {
		index := member{"output_index", at}
		of := []member{{"item_id", i.id}, index}
		with := func(m ...member) []member { return append(append([]member{}, of...), m...) }
		e.opening(frame("response.output_item.added", index, member{"item", e.whole(i, true)}))
		switch i.kind {
		case "reasoning":
			part := func(text string) object { return object{{"type", "summary_text"}, {"text", text}} }
			all := strings.Join(e.a.Thinking, "")
			zero := member{"summary_index", 0}
			e.opening(frame("response.reasoning_summary_part.added", with(zero, member{"part", part("")})...))
			for _, t := range e.a.Thinking {
				e.piece(frame("response.reasoning_summary_text.delta", with(zero, member{"delta", t})...))
			}
			e.opening(frame("response.reasoning_summary_text.done", with(zero, member{"text", all})...))
			e.opening(frame("response.reasoning_summary_part.done", with(zero, member{"part", part(all)})...))
		case "code_interpreter_call":
			e.opening(frame("response.code_interpreter_call.in_progress", of...))
			e.piece(frame("response.code_interpreter_call_code.delta", with(member{"delta", code})...))
			e.opening(frame("response.code_interpreter_call_code.done", with(member{"code", code})...))
			e.opening(frame("response.code_interpreter_call.interpreting", of...))
			e.opening(frame("response.code_interpreter_call.completed", of...))
		case "function_call":
			for _, a := range i.call.Arguments {
				e.piece(frame("response.function_call_arguments.delta", with(member{"delta", a})...))
			}
			e.opening(frame("response.function_call_arguments.done", with(member{"arguments", strings.Join(i.call.Arguments, "")})...))
		default:
			at := 0
			if len(e.a.Text) > 0 {
				part, all := member{"content_index", at}, strings.Join(e.a.Text, "")
				logprobs := member{"logprobs", []object{}}
				e.opening(frame("response.content_part.added", with(part, member{"part", outputText("")})...))
				for _, t := range e.a.Text {
					e.piece(frame("response.output_text.delta", with(part, member{"delta", t}, logprobs)...))
				}
				e.opening(frame("response.output_text.done", with(part, member{"text", all}, logprobs)...))
				e.opening(frame("response.content_part.done", with(part, member{"part", outputText(all)})...))
				at++
			}
			if len(e.a.Refusal) > 0 {
				part, all := member{"content_index", at}, strings.Join(e.a.Refusal, "")
				e.opening(frame("response.content_part.added", with(part, member{"part", outputRefusal("")})...))
				for _, t := range e.a.Refusal {
					e.piece(frame("response.refusal.delta", with(part, member{"delta", t})...))
				}
				e.opening(frame("response.refusal.done", with(part, member{"refusal", all})...))
				e.opening(frame("response.content_part.done", with(part, member{"part", outputRefusal(all)})...))
			}
		}
		e.opening(frame("response.output_item.done", index, member{"item", e.whole(i, false)}))
	}
	e.ending(frame("response."+e.outcome(), member{"response", e.response(id, items, false)}), e.reported())
}
