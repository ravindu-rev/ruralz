// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"strings"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// The fields of a Response, of the events of a stream and of output items
// (https://github.com/openai/openai-python/tree/main/src/openai/types/responses).
const (
	responsesAnswerFields = "id output usage tool_usage error incomplete_details previous_response_id " +
		"input_transformations tools " + responsesAnswerWords
	responsesAnswerWords = "object status created_at completed_at model service_tier background " +
		"parallel_tool_calls max_output_tokens max_tool_calls prompt_cache_retention"
	// responsesEchoes are fields of the request that a Response repeats.
	responsesEchoes = "instructions metadata prompt prompt_cache_key prompt_cache_options reasoning " +
		"safety_identifier text tool_choice tools truncation user"
	responsesEventFields = "response item part annotation delta item_id text refusal name arguments input code " +
		"command output logprobs message param error partial_image_b64 " + responsesEventWords
	responsesEventWords = "type sequence_number output_index content_index summary_index command_index " +
		"annotation_index partial_image_index obfuscation status size quality background output_format"
	responsesOutputFields = "id type role status phase content summary encrypted_content call_id name arguments " +
		"input output caller namespace server_label action actions queries results code container_id outputs " +
		"result revised_prompt operation environment approval_request_id error size quality background " +
		"output_format execution"
	responsesOutputWords = "type role status phase size quality background output_format execution"
)

// Blocks of an answer of Responses: each output item has room for
// itemBlocks of them, those of its content first and those of a reasoning
// summary from summaryBlock on.
const (
	itemBlocks   = 1 << 10
	summaryBlock = 1 << 9
)

// responsesAnswer reads a whole answer of Responses or one event of a
// stream.
func (a *answer) responsesAnswer() {
	if a.message = 0; a.whole {
		a.response(0)
		a.responsesEnd(0)
		return
	}
	a.outline(0, responsesEventFields, responsesEventWords)
	if n, ok := a.x.Int(a.get(0, "sequence_number")); ok {
		a.out.sequence = n
	}
	a.minted(a.get(0, "item_id"))
	number := a.number(a.get(0, "output_index"), 0, maxIndex)
	item := number * itemBlocks
	a.block = item + a.partIndex()
	summary := item + summaryBlock + a.number(a.get(0, "summary_index"), 0, summaryBlock)
	typ := a.event()
	switch typ {
	case "response.created", "response.queued", "response.in_progress":
		a.response(a.get(0, "response"))
	case "response.completed", "response.incomplete", "response.failed":
		r := a.get(0, "response")
		a.response(r)
		a.responsesEnd(r)
		a.out.Ended, a.last = true, true
	case "error":
		a.failed(0)
	case "response.output_item.added", "response.output_item.done":
		a.responsesOutput(item, a.get(0, "item"))
	case "response.reasoning_summary_part.added", "response.reasoning_summary_part.done":
		a.block = summary
		a.responsesPart(a.get(0, "part"))
	case "response.content_part.added", "response.content_part.done":
		a.responsesPart(a.get(0, "part"))
	case "response.output_text.annotation.added":
		a.annotation(a.get(0, "annotation"))
	case "response.image_generation_call.partial_image":
		a.uninspected(KindMedia, "image_generation_call", a.get(0, "partial_image_b64"))
	case "response.reasoning_summary_text.delta", "response.reasoning_summary_text.done":
		a.block = summary
		a.responsesText(typ)
	default:
		a.responsesText(typ)
	}
	a.repeats()
	if typ == "response.output_item.done" {
		a.ends(number)
		a.aside(endedBytes)
		a.out.ended.add(number)
		if len(a.out.ended.ahead) > maxEntries {
			a.tooMany()
		}
	}
}

// partIndex returns the number that an event gives to what it adds to in an output item:
// a part of the content, or in the item of a shell a command or the output of one.
func (a *answer) partIndex() int {
	part := a.number(a.get(0, "content_index"), 0, summaryBlock)
	return a.number(a.get(0, "command_index"), part, summaryBlock)
}

// response reads the Response object at p. Beside the answer it repeats the
// request, all of which is text like any other but for the IDs that the
// request had at these very places.
func (a *answer) response(p jsonval.Pos) {
	if !a.object(p) {
		return
	}
	a.outline(p, responsesAnswerFields, responsesAnswerWords)
	a.minted(a.get(p, "id"))
	a.repeated(a.get(p, "previous_response_id"))
	a.repeated(a.get(p, "prompt_cache_options", "comparison_response_id"))
	for i, item := range a.elements(a.get(p, "output")) {
		a.responsesOutput(min(i, maxIndex-1)*itemBlocks, item)
		a.sweep(item)
	}
	for _, t := range a.elements(a.get(p, "input_transformations")) {
		a.outline(t, "id type action reason", "type action reason")
		// The ID is that of a reasoning item in the input.
		a.repeated(a.get(t, "id"))
	}
	for _, t := range a.elements(a.get(p, "tools")) {
		a.repeated(a.get(t, "container"))
		a.repeated(a.get(t, "environment", "container_id"))
	}
	for k, v := range a.members(p) {
		if name := pick(responsesEchoes, a.word(k)); name != "" {
			a.mark(k)
			a.echo(name, v)
		}
	}
}

// responsesEnd reads how the answer in the Response at p ended, and what it
// used.
func (a *answer) responsesEnd(p jsonval.Pos) {
	searches := int64(0)
	for _, item := range a.elements(a.get(p, "output")) {
		// A call of the web search tool costs if it searches. Opening a page
		// that it has found does not
		// (https://developers.openai.com/api/docs/guides/tools-web-search).
		if a.starts(a.get(item, "type"), "web_search") && a.x.Is(a.get(item, "action", "type"), "search") {
			searches++
		}
	}
	if a.whole {
		// A Scanner reads the items of an answer one by one.
		searches += a.out.searches
	}
	a.out.searches = searches
	switch string(a.word(a.get(p, "status"))) {
	case "completed":
		a.out.Stop, a.out.Reason = StopEnd, "completed"
		if a.out.calls {
			a.out.Stop = StopTool
		}
	case "incomplete":
		a.out.Stop, a.out.Reason = StopOther, "incomplete"
		a.stop(a.get(p, "incomplete_details", "reason"), responsesStop)
	case "cancelled": //nolint:misspell // the word of the API.
		a.out.Stop, a.out.Reason = StopOther, "cancelled" //nolint:misspell // the word of the API.
	case "failed":
		w := new(errorWords)
		w.read(a.x, a.get(p, "error"), 0)
		a.out.fail(a.e, w)
	default:
		// A background response that has not ended.
		a.failed(a.get(p, "error"))
	}
	a.usage(a.get(p, "usage"), a.out.report.responsesUsage)
	if u := a.get(p, "tool_usage"); a.present(u) {
		a.out.report.responsesTools(a.x, u)
		a.provider(u)
	}
}

// responsesStop sorts the reason of an incomplete Response.
func responsesStop(reason []byte) Stop {
	switch string(reason) {
	case "":
		return StopNone
	case "max_output_tokens":
		return StopLength
	case "content_filter":
		return StopPolicy
	default:
		return StopOther
	}
}

// responsesOutput reads the output item p, whose blocks start at first.
func (a *answer) responsesOutput(first int, p jsonval.Pos) {
	if !a.object(p) {
		return
	}
	a.outline(p, responsesOutputFields, responsesOutputWords)
	a.block = first
	typ := a.typeOf(p)
	a.responsesIDs(typ, p)
	a.shape(a.get(p, "caller"), "", "type caller_id")
	a.shape(a.get(p, "environment"), "", "type")
	a.opaque(a.get(p, "encrypted_content"))
	switch typ {
	case "message":
		for i, c := range a.elements(a.get(p, "content")) {
			a.block = first + min(i, summaryBlock-1)
			a.responsesPart(c)
		}
		return
	case "reasoning":
		for i, c := range a.elements(a.get(p, "content")) {
			a.block = first + min(i, summaryBlock-1)
			a.responsesPart(c)
		}
		for i, c := range a.elements(a.get(p, "summary")) {
			a.block = first + summaryBlock + min(i, summaryBlock-1)
			a.responsesPart(c)
		}
		return
	case "image_generation_call":
		a.setting(a.get(p, "action"))
		a.uninspected(KindMedia, typ, a.get(p, "result"))
		return
	default:
	}
	call, name := a.get(p, "call_id"), a.get(p, "name")
	input, output := responsesCall(typ)
	switch input {
	case "":
		a.setting(call)
	case "input", "code":
		a.customCall(typ, call, name, a.get(p, input))
	case "arguments":
		a.call(typ, call, name, a.get(p, input))
	default:
		// The tool is one that the API defines, and so are these names.
		a.plain(a.get(p, input))
		a.call(typ, call, name, a.get(p, input))
	}
	if output != "" {
		a.block = first
		a.plain(a.get(p, output))
		a.value(KindToolResult, typ, a.get(p, output))
	}
	switch typ {
	case "function_call", "custom_tool_call", "computer_call", "local_shell_call", "apply_patch_call",
		"mcp_approval_request":
		// The client runs these, and the answer waits for it.
		a.out.calls = true
	}
}

// responsesIDs reads the IDs of stored state that an output item of type typ
// has: its own, that of the container it ran in, and that of the request for
// approval that the client has answered. What else is in an item is of the
// model, of a tool or of an MCP server.
func (a *answer) responsesIDs(typ string, p jsonval.Pos) {
	a.minted(a.get(p, "id"))
	switch typ {
	case "code_interpreter_call":
		a.minted(a.get(p, "container_id"))
	case "shell_call":
		a.minted(a.get(p, "environment", "container_id"))
	case "mcp_call", "mcp_approval_response":
		a.repeated(a.get(p, "approval_request_id"))
	}
}

// responsesCall returns the members of an output item of type typ that hold
// what the model calls a tool with and what the tool answers, "" for none.
// Whatever else an item has is text beside the content.
func responsesCall(typ string) (input, output string) {
	switch typ {
	case "function_call", "tool_search_call", "mcp_approval_request":
		return "arguments", ""
	case "mcp_call":
		return "arguments", "output"
	case "custom_tool_call":
		return "input", ""
	case "web_search_call":
		return "action", "results"
	case "file_search_call":
		return "queries", "results"
	case "code_interpreter_call":
		return "code", "outputs"
	case "computer_call", "local_shell_call", "shell_call":
		return "action", ""
	case "apply_patch_call":
		return "operation", ""
	case "program":
		return "code", ""
	case "program_output":
		return "", "result"
	default:
		if strings.HasSuffix(typ, "_output") {
			return "", "output"
		}
		return "", ""
	}
}

// responsesText reads an event that adds to a text, response.<text>.delta,
// or one that has it whole: response.<text>.added at its start, and
// response.<text>.done at its end.
func (a *answer) responsesText(typ string) {
	name, ok := strings.CutPrefix(typ, "response.")
	if !ok {
		return
	}
	text, delta := strings.CutSuffix(name, ".delta")
	kind, field := responsesField(text)
	if delta {
		// Any delta commits, also one of an event this release does not know,
		// which counts as text of the answer.
		a.e.Commits, a.e.delta, field = true, true, "delta"
		if kind == 0 {
			kind = KindText
		}
	} else if text, ok = strings.CutSuffix(name, ".done"); ok {
		kind, field = responsesField(text)
	} else if text, ok = strings.CutSuffix(name, ".added"); ok {
		kind, field = responsesField(text)
	}
	v := a.get(0, field)
	if kind == 0 || !a.present(v) {
		return
	}
	switch {
	case kind == KindMedia:
		a.uninspected(kind, text, v)
	case kind == KindToolCall && strings.HasSuffix(text, "_arguments"):
		a.call(text, jsonval.NoPos, a.get(0, "name"), v)
	default:
		first := len(a.c.Texts)
		a.plain(v)
		if a.value(kind, text, v); !delta || kind != KindToolResult {
			break
		}
		// What a command has written since the event before
		// (https://github.com/openai/openai-python/blob/main/src/openai/types/responses/response_shell_call_output_content_delta_event.py).
		for k, e := range a.members(v) {
			switch {
			case a.x.Is(k, "stdout"):
				a.strandAt(strandStdout, first, e)
			case a.x.Is(k, "stderr"):
				a.strandAt(strandStderr, first, e)
			}
		}
	}
	a.logprobs(a.get(0, "logprobs"))
}

// responsesField returns the kind of a text that events give piece by
// piece, and the member of the last event that has it whole.
func responsesField(text string) (kind Kind, done string) {
	switch text {
	case "output_text":
		return KindText, "text"
	case "refusal":
		return KindRefusal, "refusal"
	case "reasoning_text", "reasoning_summary_text":
		return KindReasoning, "text"
	case "function_call_arguments", "mcp_call_arguments":
		return KindToolCall, "arguments"
	case "custom_tool_call_input":
		return KindToolCall, "input"
	case "code_interpreter_call_code":
		return KindToolCall, "code"
	case "shell_call_command":
		return KindToolCall, "command"
	case "shell_call_output_content":
		return KindToolResult, "output"
	case "audio.transcript":
		return KindText, ""
	case "audio":
		return KindMedia, ""
	default:
		return 0, ""
	}
}

// repeats marks what earlier events of the stream have given: those that end
// a part, an item and the answer say it all again. What no delta has given
// is new in them.
func (a *answer) repeats() {
	r := a.out
	for i := range a.c.Parts {
		p := &a.c.Parts[i]
		if p.Kind == KindOther || p.Value.End-p.Value.Start <= len(`""`) {
			continue
		}
		item, at := a.place(p)
		text, given := givenText{at, p.Kind}, r.ended.has(item)
		if o := r.open[item]; o != nil && !given {
			_, given = o.given[text]
		}
		p.Repeat = !a.e.delta && given
		if given || a.last {
			// Nothing follows the last event that could repeat it.
			continue
		}
		o := a.remember(item)
		if o == nil {
			return
		}
		o.give(text)
	}
}
