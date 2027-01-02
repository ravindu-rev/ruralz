// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"strings"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// The fields of the Responses API that the decoder reads
// (https://github.com/openai/openai-python/tree/main/src/openai/types/responses).
const (
	responsesFields = "model input instructions max_output_tokens n stream background tools tool_choice text reasoning " +
		"previous_response_id conversation prompt prompt_cache_key prompt_cache_options moderation " +
		"storage_routing context_management access_programs background_options stream_options image " + responsesSettings
	responsesSettings = "service_tier truncation include prompt_cache_retention"

	responsesItemFields = "type id role content status phase arguments input name call_id caller output summary " +
		"encrypted_content tools"
	responsesPartFields = "type text refusal image_url input_audio audio_url file_url file_data file_id filename " +
		"detail annotations logprobs prompt_cache_breakpoint"
	responsesFormatFields = "type name description schema strict"
	responsesToolFields   = "type name description parameters strict format defer_loading allowed_callers"

	// The façade takes one field more, on the request and on each part.
	facadeField = " cache_control"
)

// Names of IDs of stored state in the Responses API. The Node returns, and
// so tags, the first two; it never saw the others in an answer.
const (
	responsesReturned = "container_id approval_request_id"
	responsesForeign  = "file_id file_ids vector_store_ids tunnel_id skill_id"
)

// responses reads the body of a Responses request.
func (d *decoder) responses() {
	x, r, known := d.x, d.r, responsesFields
	if r.Facade {
		known = responsesFields + facadeField
	}
	r.cap = d.topField("max_output_tokens")
	r.cacheKey = d.topField("prompt_cache_key")
	for k, v := range d.members(0) {
		switch name := d.name(k, known); name {
		case "model":
			d.model(v)
		case "instructions":
			d.role = RoleSystem
			d.text(KindText, name, v)
			d.role = RoleNone
		case "input":
			d.responsesInput(v)
		case "max_output_tokens":
			d.outputCap(0, k, v, false, false)
		case "n":
			d.choices(v)
		case "stream":
			r.Stream = d.bool(v)
		case "background":
			if d.bool(v) {
				d.forbid(v, "asks for an answer that comes later, whose usage could not be settled")
			}
		case "tools":
			d.responsesTools(v)
		case "tool_choice":
			// What is left of it are names of tools and of MCP servers.
			d.setting(v)
			d.shape(v, "name server_label tools", "type mode")
		case "text":
			if d.object(v) {
				d.fields(v, "format verbosity")
				d.setting(d.get(v, "verbosity"))
				if f := d.get(v, "format"); d.typeOf(f) == "json_schema" {
					d.outline(f, responsesFormatFields, "")
					d.schema("json_schema", f)
				}
			}
		case "reasoning":
			d.shape(v, "experimental persistent", "effort summary generate_summary context mode deadline")
		case "moderation":
			d.moderation(v)
		case "storage_routing":
			// The key says whose storage takes the safety records of the request.
			if d.object(v) {
				d.fields(v, "routing_key")
				d.storedID(d.get(v, "routing_key"), false)
			}
		case "context_management":
			d.shape(v, "", "type compact_threshold")
		case "access_programs", "background_options", "stream_options", "image":
			d.shape(v, "", "cyber completion_window include_obfuscation context_compression")
		case "cache_control":
			d.foreignMarker(0)
		case "previous_response_id":
			d.unkept(v)
			d.stored(name, v, v, true)
		case "conversation":
			id := v
			if x.Kind(v) == jsonval.KindObjectStart {
				id = d.get(v, "id")
			}
			d.stored(name, v, id, false)
		case "prompt":
			if d.object(v) {
				d.responsesPrompt(v)
			}
		case "prompt_cache_key":
			d.promptCacheKey(v)
		case "prompt_cache_options":
			if d.object(v) {
				d.shape(v, "", "mode ttl")
				r.ExtendedCache = r.ExtendedCache || x.Is(d.get(v, "ttl"), longCache)
				id := d.get(v, "comparison_response_id")
				d.unkept(id)
				d.stored("comparison_response_id", id, id, true)
			}
		default:
			if has(responsesSettings, name) {
				d.setting(v)
			}
		}
	}
}

// responsesPrompt reads the reference to a prompt stored with the provider
// and the values that go into it, whose names are left to sweep.
func (d *decoder) responsesPrompt(v jsonval.Pos) {
	id := d.get(v, "id")
	d.stored("prompt", id, id, false)
	variables := d.get(v, "variables")
	if !d.object(variables) {
		return
	}
	for _, e := range d.members(variables) {
		if d.x.Kind(e) == jsonval.KindObjectStart {
			d.inRow(func() { d.responsesPart(e) })
		} else {
			d.text(KindText, "variable", e)
		}
	}
}

// responsesInput reads input, a string or a list of items.
func (d *decoder) responsesInput(v jsonval.Pos) {
	if d.x.Kind(v) == jsonval.KindString {
		d.message, d.block, d.role = 0, 0, RoleUser
		d.text(KindText, "input", v)
		d.message, d.role = -1, RoleNone
		return
	}
	d.eachMessage(v, func(p jsonval.Pos) { d.responsesItem(v, p) })
}

// responsesItem reads one item of the input at list. Messages and the calls of
// function and custom tools, with their results, are inline; any other item stands
// for state or work of the provider. The ID of an item that is inline
// names nothing that the item does not hold.
func (d *decoder) responsesItem(list, p jsonval.Pos) {
	d.fields(p, responsesItemFields)
	typ := d.typeOf(p)
	if typ == "" && d.get(p, "role") != jsonval.NoPos {
		typ = "message"
	}
	d.itemID(list, p, typ)
	d.setting(d.get(p, "status"))
	call, name := d.get(p, "call_id"), d.get(p, "name")
	d.shape(d.get(p, "caller"), "caller_id", "type")
	switch typ {
	case "message":
		d.speaker(d.get(p, "role"))
		d.setting(d.get(p, "phase"))
		d.content(d.get(p, "content"), d.responsesPart)
	case "function_call":
		d.role = RoleAssistant
		d.call(typ, call, name, d.get(p, "arguments"))
	case "custom_tool_call":
		d.role = RoleAssistant
		d.customCall(typ, call, name, d.get(p, "input"))
	case "function_call_output", "custom_tool_call_output":
		d.role = RoleTool
		first := len(d.c.Parts)
		d.content(d.get(p, "output"), d.responsesPart)
		d.result(typ, first, call, name)
	case "reasoning":
		// The summary and the text of a reasoning item are readable, the
		// reasoning itself is encrypted or kept by the provider.
		d.role = RoleAssistant
		d.add(KindReference, typ, p)
		for _, list := range []string{"summary", "content"} {
			d.inRow(func() {
				d.contentList(d.get(p, list), KindReasoning, typ, func(e jsonval.Pos) {
					d.typeOf(e)
					d.piece(KindReasoning, typ, d.get(e, "text"))
				})
			})
		}
		d.opaque(d.get(p, "encrypted_content"))
	default:
		if typ == "" {
			typ = "item_reference"
		}
		d.responsesState(typ, p)
	}
}

// responsesState reads an item that stands for state or work of the
// provider. Some of them add tools in the middle of a conversation, which
// are tools like those of the request; the list of an MCP server only
// repeats what the server offers.
func (d *decoder) responsesState(typ string, p jsonval.Pos) {
	tools := jsonval.NoPos
	if typ != "mcp_list_tools" {
		tools = d.get(p, "tools")
	}
	d.state(p, tools, responsesReturned, responsesForeign)
	d.add(KindReference, typ, p)
	for k, v := range d.members(p) {
		d.mark(k)
		if v != tools {
			d.claim(v)
		}
	}
	if d.x.Kind(tools) != jsonval.KindObjectStart {
		d.responsesTools(tools)
		return
	}
	// An update defines tools or selects them by name.
	d.shape(tools, "replace add remove definition reference", "")
	for _, list := range []string{"replace", "add"} {
		for _, e := range d.elements(d.get(tools, list)) {
			d.responsesTool(d.get(e, "definition"))
		}
	}
}

// responsesPart reads one content part of an item.
func (d *decoder) responsesPart(p jsonval.Pos) {
	if d.r.Facade {
		d.fields(p, responsesPartFields+facadeField)
		d.foreignMarker(p)
	} else {
		d.fields(p, responsesPartFields)
	}
	switch typ := d.typeOf(p); typ {
	case "input_text", "output_text", "text":
		d.piece(KindText, typ, d.get(p, "text"))
		d.between(func() {
			d.annotations(d.get(p, "annotations"))
			d.logprobs(d.get(p, "logprobs"))
		})
	case "reasoning_text", "summary_text":
		d.piece(KindReasoning, typ, d.get(p, "text"))
	case "refusal":
		d.piece(KindRefusal, typ, d.get(p, "refusal"))
	case "input_image":
		d.setting(d.get(p, "detail"))
		d.media(typ, d.get(p, "image_url"), false)
		d.file(typ, p)
	case "input_file":
		d.setting(d.get(p, "detail"))
		d.file(typ, p)
		d.uninspected(KindReference, typ, d.get(p, "file_url"))
	case "input_audio":
		audio := d.get(p, "input_audio")
		d.shape(audio, "", "format")
		d.media(typ, d.get(audio, "data"), true)
		d.media(typ, d.get(p, "audio_url"), false)
		d.file(typ, p)
	default:
		d.state(p, jsonval.NoPos, responsesReturned, responsesForeign)
		d.uninspected(KindReference, typ, p)
	}
	d.breakpoint(p)
}

// annotations reads the citations beside output text, in an answer or in
// what a client sends back of one.
func (d *decoder) annotations(v jsonval.Pos) {
	if d.array(v) {
		for _, a := range d.elements(v) {
			d.annotation(a)
		}
	}
}

// annotation reads one citation. It may name a file, and a container that
// has it. In an answer these get no tag, since a citation stands in the text
// of the model.
func (d *decoder) annotation(a jsonval.Pos) {
	if !d.object(a) {
		return
	}
	d.shape(a, "url title filename", "type index start_index end_index")
	container, file := d.get(a, "container_id"), d.get(a, "file_id")
	if d.lenient {
		d.setting(container)
		d.setting(file)
		return
	}
	if d.present(container) {
		d.stored("container_id", container, container, true)
	}
	if d.present(file) {
		d.stored("file_id", file, file, false)
	}
}

// responsesTools reads a list of tools.
func (d *decoder) responsesTools(v jsonval.Pos) {
	if d.array(v) {
		for _, t := range d.elements(v) {
			d.responsesTool(t)
		}
	}
}

// responsesTool reads one tool.
func (d *decoder) responsesTool(t jsonval.Pos) {
	if !d.object(t) {
		return
	}
	typ := d.typeOf(t)
	if typ == "function" || typ == "custom" {
		d.outline(t, responsesToolFields, "allowed_callers")
		d.grammar(d.get(t, "format"))
		d.function(t, d.get(t, "name"))
		return
	}
	// A tool that makes images has one model for them, and one more for an SVG.
	d.fields(t, "model svg")
	d.forbid(d.get(t, "model"), otherModel)
	d.fields(d.get(t, "svg"), "model")
	d.forbid(d.get(t, "svg", "model"), otherModel)
	d.state(t, jsonval.NoPos, responsesReturned, responsesForeign)
	// The container of a code interpreter is an object that describes a new
	// one, or the ID of one that exists.
	if c := d.get(t, "container"); strings.HasPrefix(typ, "code_interpreter") && d.x.Kind(c) == jsonval.KindString {
		d.storedID(c, true)
	}
	d.serverTool(t, typ)
}
