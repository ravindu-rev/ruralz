// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The fields of Chat Completions that the decoder reads
// (https://github.com/openai/openai-python/tree/main/src/openai/types/chat,
// https://docs.mistral.ai/openapi.yaml).
const (
	chatFields = "model messages stream stream_options max_tokens max_completion_tokens n tools functions " +
		"tool_choice function_call response_format web_search_options prediction audio moderation guardrails " +
		"prompt_cache_key prompt_cache_options cache_control " + chatSettings
	chatSettings = "reasoning_effort verbosity service_tier modalities prompt_cache_retention prompt_mode"

	chatMessageFields = "role content name refusal audio tool_calls function_call tool_call_id"
	chatPartFields    = "type text refusal image_url input_audio file file_id document_url document_name " +
		"thinking signature closed cache_control prompt_cache_breakpoint"
	chatFileFields = "file_data file_id filename"
	chatCallFields = "id type function custom"

	chatFunctionFields = "name description parameters strict"
	chatCustomFields   = "name description format"
	chatSchemaFields   = "name description schema strict"

	chatEmbeddingFields = "model input user " + chatEmbeddingSettings
	// The output_dtype and output_dimension are those of mistral.
	chatEmbeddingSettings = "dimensions encoding_format output_dimension output_dtype"
)

// longCache is the ttl that asks openai for the longer lifetime of the
// Prompt Cache.
const longCache = "12h"

// chat reads a Chat Completions or an embeddings body.
func (d *decoder) chat() {
	if d.r.Operation == OpEmbed {
		d.chatEmbeddings()
		return
	}
	x, r := d.x, d.r
	if r.Dialect == v1alpha1.AIDialectOpenAI {
		r.cap = d.topField("max_completion_tokens")
		r.usage = d.field("stream_options", d.get(0, "stream_options"), "include_usage")
	} else {
		r.cap = d.topField("max_tokens")
	}
	r.cacheKey = d.topField("prompt_cache_key")
	for k, v := range d.members(0) {
		switch name := d.name(k, chatFields); name {
		case "model":
			d.model(v)
		case "messages":
			d.eachMessage(v, d.chatMessage)
		case "stream":
			r.Stream = d.bool(v)
		case "stream_options":
			if d.object(v) {
				d.fields(v, "include_usage")
				r.IncludeUsage = d.bool(d.get(v, "include_usage"))
			}
		case "max_tokens", "max_completion_tokens":
			d.outputCap(0, k, v, false, false)
		case "n":
			d.choices(v)
		case "tools":
			if d.array(v) {
				for _, t := range d.elements(v) {
					d.chatTool(t)
				}
			}
		case "functions":
			if d.array(v) {
				for _, f := range d.elements(v) {
					if d.object(f) {
						d.outline(f, chatFunctionFields, "")
						d.function(f, d.get(f, "name"))
					}
				}
			}
		case "tool_choice", "function_call":
			// What is left of it are names of tools.
			d.setting(v)
			d.shape(v, "function custom name allowed_tools tools", "type mode")
		case "web_search_options":
			if d.present(v) {
				d.serverTool(v, name)
			}
		case "response_format":
			if d.object(v) {
				d.typeOf(v)
				s := d.get(v, "json_schema")
				d.outline(s, chatSchemaFields, "")
				d.schema("json_schema", s)
			}
		case "prediction":
			if d.object(v) {
				d.typeOf(v)
				d.content(d.get(v, "content"), d.chatPart)
			}
		case "audio":
			d.shape(v, "", "format voice")
			// A voice that is no word is one the account has made.
			if id := d.get(v, "voice", "id"); d.present(id) {
				d.stored("voice", id, id, false)
			}
		case "moderation":
			d.moderation(v)
		case "guardrails":
			d.chatGuardrails(v)
		case "prompt_cache_key":
			d.promptCacheKey(v)
		case "prompt_cache_options":
			if d.object(v) {
				d.shape(v, "", "mode ttl")
				r.ExtendedCache = r.ExtendedCache || x.Is(d.get(v, "ttl"), longCache)
			}
		case "cache_control":
			if r.Facade {
				d.foreignMarker(0)
			}
		default:
			if has(chatSettings, name) {
				d.setting(v)
			}
		}
	}
}

// moderation reads the moderation that openai runs beside the model, by a model of its own.
func (d *decoder) moderation(v jsonval.Pos) {
	d.fields(v, "model policy")
	d.forbid(d.get(v, "model"), otherModel)
	d.shape(v, "policy input output", "mode")
}

// chatGuardrails reads the guardrails of mistral. Each entry has them by the version of the
// model that moderates, and may name another one.
func (d *decoder) chatGuardrails(v jsonval.Pos) {
	for _, g := range d.elements(v) {
		for _, m := range d.members(g) {
			d.fields(m, "model_name")
			d.forbid(d.get(m, "model_name"), otherModel)
		}
	}
	d.shape(v, "moderation_llm_v1 moderation_llm_v2 custom_category_thresholds", "action")
}

// promptCacheKey reads the client's own prompt_cache_key.
func (d *decoder) promptCacheKey(v jsonval.Pos) {
	if d.string(v) {
		d.r.PromptCacheKey, d.r.HasCacheKey = d.copied(v), true
	}
}

// foreignMarker records the cache_control of the object at p, which the
// façade takes and openai does not define.
func (d *decoder) foreignMarker(p jsonval.Pos) {
	if s, _, ok := d.memberMarker(p, "cache_control"); ok {
		d.r.foreign = push(&d.walker, d.r.foreign, s, slotSize)
		d.r.foreignMarkers++
	}
}

// eachMessage calls read for every message in the array v, and then takes
// up what read has left of it.
func (d *decoder) eachMessage(v jsonval.Pos, read func(jsonval.Pos)) {
	if !d.array(v) {
		return
	}
	for i, m := range d.elements(v) {
		if d.object(m) {
			d.message, d.block, d.role = i, 0, RoleNone
			read(m)
			d.sweep(m)
		}
	}
	d.message, d.role = -1, RoleNone
}

// chatRole maps the roles of Chat Completions, which has those of every
// API but Gemini.
func chatRole[T string | []byte](name T) Role {
	switch string(name) {
	case "system", "developer":
		return RoleSystem
	case "user":
		return RoleUser
	case "assistant":
		return RoleAssistant
	case "tool", "function":
		return RoleTool
	default:
		return RoleNone
	}
}

// chatMessage reads one message.
func (d *decoder) chatMessage(m jsonval.Pos) {
	d.fields(m, chatMessageFields)
	d.speaker(d.get(m, "role"))
	first := len(d.c.Parts)
	d.content(d.get(m, "content"), d.chatPart)
	d.text(KindRefusal, "refusal", d.get(m, "refusal"))
	if audio := d.get(m, "audio"); d.object(audio) {
		d.stored("audio", audio, d.get(audio, "id"), true)
	}
	if calls := d.get(m, "tool_calls"); d.array(calls) {
		for _, t := range d.elements(calls) {
			d.chatToolCall(t)
		}
	}
	if f := d.get(m, "function_call"); d.object(f) {
		d.fields(f, "name arguments")
		d.call("function_call", jsonval.NoPos, d.get(f, "name"), d.get(f, "arguments"))
	}
	name, id := d.get(m, "name"), d.get(m, "tool_call_id")
	if d.role == RoleTool {
		d.result("tool", first, id, name)
	}
}

// content reads a field that is a string or a list of parts.
func (d *decoder) content(v jsonval.Pos, part func(jsonval.Pos)) {
	d.inRow(func() { d.contentList(v, KindText, "text", part) })
}

// contentList is content for a field inside of a part, whose texts go on in those of the
// parts beside that. A string there is of the kind k and the type typ.
func (d *decoder) contentList(v jsonval.Pos, k Kind, typ string, part func(jsonval.Pos)) {
	switch d.x.Kind(v) {
	case jsonval.KindInvalid, jsonval.KindNull:
	case jsonval.KindString:
		d.piece(k, typ, v)
	case jsonval.KindArrayStart:
		for _, p := range d.elements(v) {
			if d.object(p) {
				part(p)
			}
		}
	default:
		d.refuse(v, "is neither a string nor an array")
	}
}

// chatPart reads one content part. What it holds follows from its type; a
// type the API did not have when this release was built is by reference.
func (d *decoder) chatPart(p jsonval.Pos) {
	d.fields(p, chatPartFields)
	switch typ := d.typeOf(p); typ {
	case "text":
		d.piece(KindText, typ, d.get(p, "text"))
	case "refusal":
		d.piece(KindRefusal, typ, d.get(p, "refusal"))
	case "image_url", "document_url":
		url := d.get(p, typ)
		if d.x.Kind(url) == jsonval.KindObjectStart {
			d.shape(url, "", "detail")
			url = d.get(url, "url")
		}
		d.media(typ, url, false)
	case "input_audio":
		audio := d.get(p, typ)
		if d.x.Kind(audio) == jsonval.KindObjectStart {
			d.shape(audio, "", "format")
			audio = d.get(audio, "data")
		}
		d.media(typ, audio, true)
	case "file":
		// OpenAI's part holds the file, or its ID, in an object of its own,
		// Mistral's an ID.
		if f := d.get(p, "file"); d.object(f) {
			d.fields(f, chatFileFields)
			d.file(typ, f)
		}
		d.file(typ, p)
	case "thinking":
		d.contentList(d.get(p, typ), KindReasoning, typ, func(t jsonval.Pos) {
			switch inner := d.typeOf(t); inner {
			case "text":
				d.piece(KindReasoning, typ, d.get(t, "text"))
			case "reference":
				d.between(func() { d.uninspected(KindReference, inner, t) })
			default:
				d.uninspected(KindReference, inner, t)
			}
		})
		d.opaque(d.get(p, "signature"))
	case "reference":
		// Mistral cuts a text where it cites something, and names that in between.
		d.between(func() { d.uninspected(KindReference, typ, p) })
	default:
		d.state(p, jsonval.NoPos, "", "file_id")
		d.uninspected(KindReference, typ, p)
	}
	if d.r.Facade {
		d.foreignMarker(p)
	}
	d.breakpoint(p)
}

// breakpoint records a prompt_cache_breakpoint, the explicit marker of
// openai.
func (d *decoder) breakpoint(p jsonval.Pos) {
	if _, v, ok := d.memberMarker(p, "prompt_cache_breakpoint"); ok && d.x.Is(d.get(v, "ttl"), longCache) {
		d.r.ExtendedCache = true
	}
}

// file reads the fields of f that hold a file or its ID. A file_data that is a
// URL holds none: a provider may fetch what it names.
func (d *decoder) file(typ string, f jsonval.Pos) {
	d.media(typ, d.get(f, "file_data"), true)
	if id := d.get(f, "file_id"); d.present(id) {
		d.stored(typ, id, id, false)
	}
}

// media adds input that the string v holds, as a data URL or, with bare, as
// base64. Any other string only names its input, whether it is a URL or not
// (docs/architecture/06-ai-llm-gateway.md "Uninspected input").
func (d *decoder) media(typ string, v jsonval.Pos, bare bool) {
	if !d.string(v) {
		return
	}
	kind := KindReference
	if d.scheme(v) == "data" || bare && base64Text(d.inside(v), base64Loose) {
		kind = KindMedia
	}
	d.uninspected(kind, typ, v)
}

// chatToolCall reads one entry of tool_calls.
func (d *decoder) chatToolCall(t jsonval.Pos) {
	if !d.object(t) {
		return
	}
	d.fields(t, chatCallFields)
	typ, id := d.typeOf(t), d.get(t, "id")
	if f := d.get(t, "function"); d.object(f) {
		d.fields(f, "name arguments")
		d.call("function", id, d.get(f, "name"), d.get(f, "arguments"))
	}
	// Only the first event of a call that a stream gives in pieces has the
	// type.
	if c := d.get(t, "custom"); d.object(c) && (typ == "custom" || d.lenient) {
		d.fields(c, "name input")
		d.customCall("custom", id, d.get(c, "name"), d.get(c, "input"))
	}
	// Google's own compatible API carries the signature of a call in it, and
	// so does the façade
	// (https://docs.cloud.google.com/gemini/platform/models/capabilities/thinking/thought-signatures).
	if extra := d.get(t, "extra_content"); d.present(extra) {
		d.opaque(d.get(extra, "google", "thought_signature"))
		if d.r.Facade {
			d.r.foreign = push(&d.walker, d.r.foreign, d.member(t, extra-1, extra), slotSize)
		}
	}
}

// chatTool reads one entry of tools. Mistral takes an entry without a type
// for a function.
func (d *decoder) chatTool(t jsonval.Pos) {
	if !d.object(t) {
		return
	}
	d.fields(t, "type function custom")
	typ := d.typeOf(t)
	f, c := d.get(t, "function"), d.get(t, "custom")
	switch {
	case (typ == "function" || typ == "") && d.x.Kind(f) == jsonval.KindObjectStart:
		d.outline(f, chatFunctionFields, "")
		d.function(t, d.get(f, "name"))
	case typ == "custom" && d.r.Dialect == v1alpha1.AIDialectOpenAI && d.x.Kind(c) == jsonval.KindObjectStart:
		d.outline(c, chatCustomFields, "")
		d.grammar(d.get(c, "format"))
		d.function(t, d.get(c, "name"))
	default:
		d.state(t, jsonval.NoPos, "", "file_id file_ids vector_store_ids library_ids connector_id")
		d.serverTool(t, typ)
	}
}

// grammar accounts for the names in the format of a custom tool, whose
// definition is text.
func (d *decoder) grammar(p jsonval.Pos) {
	d.shape(p, "grammar definition", "type syntax")
}

// chatEmbeddings reads an embeddings body.
func (d *decoder) chatEmbeddings() {
	for k, v := range d.members(0) {
		switch name := d.name(k, chatEmbeddingFields); name {
		case "model":
			d.model(v)
		case "input":
			d.embeddingInput(v)
		default:
			if has(chatEmbeddingSettings, name) {
				d.setting(v)
			}
		}
	}
}

// embeddingInput reads input to embed: a string, an array of strings, and
// for openai one or several arrays of token IDs.
func (d *decoder) embeddingInput(v jsonval.Pos) {
	x := d.x
	switch x.Kind(v) {
	case jsonval.KindInvalid, jsonval.KindNull:
	case jsonval.KindString:
		d.text(KindText, "input", v)
	case jsonval.KindArrayStart:
		tokens := int64(0)
		for _, e := range d.elements(v) {
			switch x.Kind(e) {
			case jsonval.KindString:
				d.text(KindText, "input", e)
			case jsonval.KindNumber:
				tokens++
			case jsonval.KindArrayStart:
				n := int64(0)
				for _, t := range d.elements(e) {
					if x.Kind(t) != jsonval.KindNumber {
						d.refuse(t, "is no token")
					}
					n++
				}
				d.add(KindTokens, "input", e).Tokens = n
			default:
				d.refuse(e, "is neither text nor tokens")
			}
		}
		if tokens > 0 {
			d.add(KindTokens, "input", v).Tokens = tokens
		}
	default:
		d.refuse(v, "is neither a string nor an array")
	}
}
