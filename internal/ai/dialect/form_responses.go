// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// The types that the Responses API has for tools, for items and for the parts of an
// item, which a refusal names. The Node translates those of the client's own functions,
// messages and reasoning, and what else there is needs OpenAI: its tools run there, and
// its items stand for what it has in store
// (https://github.com/openai/openai-python/tree/main/src/openai/types/responses).
const (
	responsesToolTypes = "web_search web_search_2025_08_26 web_search_preview web_search_preview_2025_03_11 file_search " +
		"code_interpreter image_generation mcp computer computer_use computer_use_preview shell local_shell apply_patch " +
		"custom namespace tool_search clock programmatic_tool_calling video_read"
	responsesItemTypes = "item_reference compaction compaction_trigger configuration_update additional_tools " +
		"current_time_reminder reasoning_deadline clock_call clock_call_output tool_search_call tool_search_output " +
		"custom_tool_call custom_tool_call_output web_search_call file_search_call code_interpreter_call " +
		"image_generation_call computer_call computer_call_output shell_call shell_call_output local_shell_call " +
		"local_shell_call_output apply_patch_call apply_patch_call_output mcp_list_tools mcp_call " +
		"mcp_approval_request mcp_approval_response program program_output"
	responsesPartTypes = "input_audio input_video_reference refusal computer_screenshot"
)

// responses reads the members of the body of a Responses request
// (https://developers.openai.com/api/reference/resources/responses/methods/create).
// What the instructions say stands in front of the conversation, wherever the body has
// them.
func (f *form) responses() {
	if v := f.x.Get(0, "instructions"); f.string(v) {
		t := turn{at: v, role: RoleSystem, call: -1}
		f.turn(&t, func() { f.says(piece{at: v, value: v}) })
	}
	for k, v := range f.members(0) {
		if f.present(v) {
			f.responsesField(k, v)
		}
	}
	if !f.logprobs {
		// It says how many of them an answer has that has any.
		f.topLogprobs = nil
	}
}

// responsesField reads the member k of the body with the value v.
func (f *form) responsesField(k, v jsonval.Pos) {
	switch string(f.word(k)) {
	case "instructions", "model", "stream", "max_output_tokens", "prompt_cache_key":
		// The first stands in front already. The decoder has read the others, and the
		// Attempt says what is sent.
	case "input":
		f.input(v)
	case "temperature", "top_p", "parallel_tool_calls", "metadata", "cache_control":
		f.field(k, v)
	case "tools":
		if f.array(v) {
			for _, t := range f.elements(v) {
				switch {
				case !f.object(t):
				case f.x.Is(f.x.Get(t, "type"), "function"):
					f.function(t)
				default:
					f.foreign(t, responsesToolTypes)
				}
			}
		}
	case "tool_choice":
		f.responsesChoice(v)
	case "text":
		if f.object(v) {
			f.responsesText(v)
		}
	case "reasoning":
		if f.object(v) {
			f.responsesReasoning(v)
		}
	case "include":
		if f.array(v) {
			for _, e := range f.elements(v) {
				f.include(e)
			}
		}
	case "top_logprobs":
		f.topLogprobs = f.counted(v)
	case "background":
		if f.bool(v) {
			f.cannot(k)
		}
	case "truncation":
		f.usual(v, "disabled")
	case "context_management":
		if f.array(v) && f.x.Len(v) > 0 {
			f.cannot(k)
		}
	case "stream_options":
		if f.object(v) {
			f.known(v, "include_obfuscation")
		}
	case "image":
		f.usually(v, "context_compression", "auto disabled", "")
	case "access_programs":
		f.usually(v, "cyber", "standard", "")
	case "background_options":
		f.usually(v, "completion_window", "soonest", "continuation_id")
	case "prompt_cache_options":
		f.usually(v, "mode", "implicit explicit", "ttl prewarm")
		if p := f.x.Get(v, "prewarm"); f.bool(p) {
			// It asks for an entry of the Prompt Cache and for no answer.
			f.cannot(p)
		}
	case "max_tool_calls", "prompt_cache_retention", "safety_identifier", "service_tier", "store", "user":
		// None of them changes what the model answers: the first counts the calls of
		// the tools that OpenAI runs, which are refused above.
	default:
		f.cannot(k)
	}
}

// usual refuses the word at v unless it is one of words, with which the answer is what
// it is without the field.
func (f *form) usual(v jsonval.Pos, words string) {
	if !has(words, f.word(v)) {
		f.cannot(v)
	}
}

// usually does what usual does for the member name of the object at v, which may have
// those in others beside it.
func (f *form) usually(v jsonval.Pos, name, words, others string) {
	if !f.object(v) {
		return
	}
	for k, e := range f.members(v) {
		switch word := f.word(k); {
		case !f.present(e), has(others, word):
		case string(word) == name:
			f.usual(e, words)
		default:
			f.cannot(k)
		}
	}
}

// foreign refuses the object at p, a tool, an item or a part, for its type, and names
// that where it is one of types.
func (f *form) foreign(p jsonval.Pos, types string) {
	if f.lenient {
		return
	}
	reason := "has no counterpart in dialect " + string(f.to.Dialect)
	if typ := pick(types, f.word(f.x.Get(p, "type"))); typ != "" {
		reason = "is of type " + typ + ", which " + reason
	}
	f.refuse(p, reason)
}

// responsesChoice reads tool_choice.
func (f *form) responsesChoice(v jsonval.Pos) {
	if f.x.Kind(v) == jsonval.KindString {
		f.choiceWord(v)
		return
	}
	if !f.object(v) {
		return
	}
	switch string(f.word(f.x.Get(v, "type"))) {
	case "function":
		f.known(v, "type name")
		f.choice, f.chosen = choiceNamed, f.x.Get(v, "name")
	case "allowed_tools":
		f.known(v, "type mode tools")
		mode := f.x.Get(v, "mode")
		if f.choiceWord(mode); f.choice == choiceNone {
			f.refuse(mode, "is no choice that OpenAI defines")
		}
		f.limited = true
		for _, t := range f.elements(f.x.Get(v, "tools")) {
			if !f.x.Is(f.x.Get(t, "type"), "function") {
				f.foreign(t, responsesToolTypes)
				continue
			}
			f.known(t, "type name")
			f.allow(t, f.x.Get(t, "name"))
		}
	default:
		f.foreign(v, responsesToolTypes)
	}
}

// responsesText reads text, the form that the answer has to have.
func (f *form) responsesText(v jsonval.Pos) {
	for k, e := range f.members(v) {
		if !f.present(e) {
			continue
		}
		switch string(f.word(k)) {
		case "format":
			switch {
			case !f.object(e):
			case f.x.Is(f.x.Get(e, "type"), "json_schema"):
				f.known(e, "type name description schema strict")
				f.answer.at = e
				f.answerSchema(e, e)
			default:
				f.responseFormat(e)
			}
		case "verbosity":
			f.usual(e, "medium")
		default:
			f.cannot(k)
		}
	}
}

// responsesReasoning reads reasoning.
func (f *form) responsesReasoning(v jsonval.Pos) {
	for k, e := range f.members(v) {
		if !f.present(e) {
			continue
		}
		switch string(f.word(k)) {
		case "effort":
			if f.string(e) {
				f.effort = e
			}
		case "summary", "generate_summary":
			// The providers have one summary, and a client gets that whichever it names.
			f.usual(e, "auto concise detailed")
			f.summary = e
		case "context":
			f.usual(e, "auto")
		case "mode":
			f.usual(e, "standard")
		default:
			f.cannot(k)
		}
	}
}

// include reads one entry of include, which names what an answer has only if it is asked
// for.
func (f *form) include(e jsonval.Pos) {
	const others = "web_search_call.results web_search_call.action.sources file_search_call.results " +
		"code_interpreter_call.outputs computer_call_output.output.image_url message.input_image.image_url"
	switch name := pick("reasoning.encrypted_content message.output_text.logprobs "+others, f.word(e)); name {
	case "reasoning.encrypted_content":
		f.sealed = true
	case "message.output_text.logprobs":
		if f.logprobs = true; !f.can.logprobs {
			f.cannot(e)
		}
	case "":
		f.cannot(e)
	default:
		// It is about what the answer does not have, or about the client's own input.
	}
}

// toolMember reads the member k of a function that Chat Completions does not have, and
// reports whether the dialects can do without it.
func (f *form) toolMember(k, v jsonval.Pos) bool {
	switch string(f.word(k)) {
	case "type":
		return true
	case "allowed_callers":
		// The model calls it, or only a program that OpenAI runs.
		for _, c := range f.elements(v) {
			if f.x.Is(c, "direct") {
				return true
			}
		}
		return false
	case "defer_loading", "async":
		return !f.bool(v)
	default:
		return false
	}
}

// input reads the input: what the user says, or a list of items.
func (f *form) input(v jsonval.Pos) {
	if f.x.Kind(v) == jsonval.KindString {
		t := turn{at: v, role: RoleUser, call: -1}
		f.turn(&t, func() { f.says(piece{at: v, value: v}) })
		return
	}
	if !f.array(v) {
		return
	}
	for _, p := range f.elements(v) {
		if f.object(p) {
			f.item(p)
		}
	}
}

// item reads one input item, which makes a turn of its own. Those of the model that
// follow each other are one message at every provider.
func (f *form) item(p jsonval.Pos) {
	typ := f.x.Get(p, "type")
	switch name := pick("message function_call function_call_output reasoning", f.word(typ)); {
	case name == "message", !f.present(typ) && f.present(f.x.Get(p, "role")):
		f.itemMessage(p)
	case name == "function_call":
		f.itemCall(p)
	case name == "function_call_output":
		f.itemResult(p)
	case name == "reasoning":
		f.itemThought(p)
	case !f.present(typ) && f.present(f.x.Get(p, "id")):
		// The type of a reference is optional.
		f.refuse(p, "is an item_reference, which has no counterpart in dialect "+string(f.to.Dialect))
	default:
		f.foreign(p, responsesItemTypes)
	}
}

// itemMessage reads a message. The ID, the status and the phase say something about it
// to OpenAI alone.
func (f *form) itemMessage(p jsonval.Pos) {
	t := turn{at: p, role: chatRole(f.word(f.x.Get(p, "role"))), call: -1}
	if t.role == RoleNone || t.role == RoleTool {
		f.refuse(p, "has no role that OpenAI defines")
		return
	}
	f.turn(&t, func() {
		for k, v := range f.members(p) {
			if !f.present(v) {
				continue
			}
			switch string(f.word(k)) {
			case "type", "id", "role", "status", "phase":
			case "content":
				f.content(v, t.role)
			default:
				f.cannot(k)
			}
		}
	})
}

// itemCall reads the call of a function.
func (f *form) itemCall(p jsonval.Pos) {
	t := turn{at: p, role: RoleAssistant, call: -1}
	f.turn(&t, func() {
		c := toolCall{at: p}
		for k, v := range f.members(p) {
			if !f.present(v) {
				continue
			}
			switch string(f.word(k)) {
			case "type", "id", "status", "name", "arguments":
			case "call_id":
				if f.string(v) {
					c.id = v
				}
			case "caller":
				f.usually(v, "type", "direct", "")
			case "async":
				if f.bool(v) {
					f.cannot(k)
				}
			default:
				f.cannot(k)
			}
		}
		if c.id == 0 {
			f.refuse(p, "is a call without a call_id")
			return
		}
		f.call(c, p)
	})
}

// itemResult reads what a function has returned.
func (f *form) itemResult(p jsonval.Pos) {
	t := turn{at: p, role: RoleTool, call: -1}
	f.turn(&t, func() {
		answers := jsonval.Pos(0)
		for k, v := range f.members(p) {
			if !f.present(v) {
				continue
			}
			switch string(f.word(k)) {
			case "type", "id", "status":
			case "call_id":
				if f.string(v) {
					answers = v
				}
			case "name":
				if f.string(v) {
					t.tool = v
				}
			case "output":
				f.content(v, t.role)
			case "caller":
				f.usually(v, "type", "direct", "")
			default:
				f.cannot(k)
			}
		}
		switch {
		case answers == 0:
			f.refuse(p, "is a result without a call_id")
		case !f.counting:
			t.call = f.answered(p, answers)
		}
	})
}

// itemThought reads a reasoning item. What a model reads of it is what its provider has
// signed or encrypted, so one without that says nothing to any model. The text of the
// reasoning itself is what OpenAI gives of an open model.
func (f *form) itemThought(p jsonval.Pos) {
	t := turn{at: p, role: RoleAssistant, call: -1}
	f.turn(&t, func() {
		c := piece{kind: pieceForeign, at: p}
		for k, v := range f.members(p) {
			if !f.present(v) {
				continue
			}
			switch string(f.word(k)) {
			case "type", "id", "status", "content":
			case "encrypted_content":
				if f.string(v) {
					c.value = v
				}
			case "summary":
				if f.array(v) {
					for _, s := range f.elements(v) {
						if text := f.x.Get(s, "text"); f.string(text) {
							c.note = text
						}
					}
				}
			default:
				f.cannot(k)
			}
		}
		if c.value != 0 {
			f.says(c)
		}
	})
}

// itemPart reads one content part of an item. A user can show the model something, and
// so can the result of a function.
func (f *form) itemPart(p jsonval.Pos, role Role) {
	c, shows := piece{at: p}, role == RoleUser || role == RoleTool
	typ := pick("input_text output_text refusal input_image input_file input_audio", f.word(f.x.Get(p, "type")))
	known := ""
	switch {
	case typ == "input_text", typ == "output_text":
		known = "text"
	case typ == "refusal" && role == RoleAssistant:
		known = "refusal"
	case typ == "input_image" && shows:
		c.kind, known = pieceImage, "image_url detail"
	case typ == "input_file" && shows:
		c.kind, known = pieceFile, "file_data file_url filename detail"
	case typ == "input_audio" && shows && f.can.audio:
		c.kind, known = pieceClip, "input_audio audio_url format"
	default:
		f.foreign(p, responsesPartTypes)
		return
	}
	for k, v := range f.members(p) {
		if f.present(v) {
			f.partMember(&c, known, k, v)
		}
	}
	if c.value != 0 {
		f.says(c)
	} else if c.kind != pieceText {
		f.refuse(p, "holds nothing")
	}
}

// partMember reads the member k of the part c, whose own members are those in known. A
// file_id is none of them: it names what OpenAI has in store.
func (f *form) partMember(c *piece, known string, k, v jsonval.Pos) {
	name := f.word(k)
	switch string(name) {
	case "type":
		return
	case "annotations", "logprobs":
		// They are what an answer of OpenAI says about its own text.
		if c.kind == pieceText {
			return
		}
	case "cache_control":
		if f.object(v) {
			c.marker = v
			f.marked++
		}
		return
	case "prompt_cache_breakpoint":
		f.marked++
		return
	}
	switch field := pick(known, name); field {
	case "":
		f.cannot(k)
	case "filename":
		if f.string(v) {
			c.note = v
		}
	case "detail":
		// That of a file says how OpenAI draws its pages.
		if c.kind == pieceImage && f.string(v) {
			c.note = v
		}
	case "format":
		if f.object(v) {
			f.known(v, "type")
			if typ := f.x.Get(v, "type"); f.string(typ) {
				c.note = typ
			}
		}
	case "input_audio":
		if f.object(v) {
			f.known(v, "data format")
			f.holds(c, pieceAudio, f.x.Get(v, "data"))
			if format := f.x.Get(v, "format"); f.string(format) {
				c.note = format
			}
		}
	case "file_url":
		f.holds(c, pieceLink, v)
	default:
		f.holds(c, c.kind, v)
	}
}

// holds sets the string at v as what the part c holds, which makes it one of the kind.
// A part has one source only.
func (f *form) holds(c *piece, kind pieceKind, v jsonval.Pos) {
	if !f.string(v) {
		return
	}
	if c.value != 0 {
		f.refuse(v, "is a second source of the same part")
		return
	}
	c.kind, c.value = kind, v
}
