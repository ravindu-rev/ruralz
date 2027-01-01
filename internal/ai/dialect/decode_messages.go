// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// The fields of Anthropic Messages that the decoder reads
// (https://github.com/anthropics/anthropic-sdk-python/tree/main/src/anthropic/types,
// https://platform.claude.com/docs/en/api/messages/create).
const (
	messagesFields = "model fallbacks max_tokens messages system tools tool_choice stream n thinking " +
		"cache_control container output_config output_format mcp_servers diagnostics thread resumption " +
		"context_management compaction user_profile_id billing_policy inference_geo " + messagesSettings
	messagesSettings = "service_tier speed"

	messagesBlockFields = "type text citations thinking signature source title context content id name input " +
		"caller tool_use_id file_id tool cache_control"
	messagesSourceFields = "type media_type data url file_id content"
	messagesToolFields   = "type name description input_schema cache_control strict input_examples " +
		"allowed_callers defer_loading eager_input_streaming"
)

// messages reads the body of an Anthropic Messages request.
func (d *decoder) messages() {
	d.r.cap = d.topField("max_tokens")
	for k, v := range d.members(0) {
		d.messagesField(d.name(k, messagesFields), k, v)
	}
}

// messagesField reads the member of the body with the name at k and the value v, which is
// the field name of the API, or none that it has.
func (d *decoder) messagesField(name string, k, v jsonval.Pos) {
	r := d.r
	switch name {
	case "model":
		d.model(v)
	case "fallbacks":
		d.forbid(v, otherModels)
	case "max_tokens":
		d.outputCap(0, k, v, false, false)
	case "messages":
		d.eachMessage(v, d.messagesMessage)
	case "system":
		d.role = RoleSystem
		d.content(v, d.messagesBlock)
		d.sweep(v)
		d.role = RoleNone
	case "tools":
		d.messagesTools(v)
	case "tool_choice":
		// What is left of it is the name of a tool.
		d.shape(v, "name", "type")
	case "mcp_servers":
		if d.array(v) {
			for _, s := range d.elements(v) {
				d.mcpServer(name, s)
			}
		}
	case "stream":
		r.Stream = d.bool(v)
	case "n":
		d.choices(v)
	case "thinking":
		d.shape(v, "", "type display")
	case "cache_control":
		d.memberMarker(0, name)
	case "container":
		d.messagesContainer(v)
	case "output_config":
		if d.object(v) {
			d.fields(v, "effort format task_budget")
			d.setting(d.get(v, "effort"))
			d.shape(d.get(v, "task_budget"), "", "type")
			d.messagesFormat(d.get(v, "format"))
		}
	case "output_format":
		d.messagesFormat(v)
	case "context_management", "compaction":
		// What is left are names of tools and instructions for a summary.
		d.shape(v, "edits trigger clear_at_least exclude_tools clear_tool_inputs instructions", "type value keep")
	case "diagnostics":
		if d.object(v) {
			id := d.get(v, "previous_message_id")
			d.stored(name, id, id, true)
		}
	case "thread":
		// A thread that goes on holds the messages before this one, under
		// the ID of the last answer.
		if d.object(v) {
			d.typeOf(v)
			id := d.get(v, "previous_message_id")
			d.stored(name, id, id, true)
		}
	case "resumption":
		// The token of a turn that paused stands for what it had written.
		if d.object(v) {
			d.typeOf(v)
			d.uninspected(KindReference, name, d.get(v, "token"))
		}
	case "user_profile_id":
		d.stored(name, v, v, false)
	case "billing_policy":
		d.billing(v)
	case "inference_geo":
		d.geo(v)
	default:
		if has(messagesSettings, name) {
			d.setting(v)
		}
	}
}

// billing reads billing_policy, with which a request may name a customer of the operator
// as the one who pays.
func (d *decoder) billing(v jsonval.Pos) {
	if !d.object(v) {
		return
	}
	d.fields(v, "type bill_to")
	d.typeOf(v)
	to := d.get(v, "bill_to")
	if d.x.Is(to, "self") {
		d.setting(to)
		return
	}
	d.forbid(to, "names another payer, which is up to the operator")
}

// geo reads inference_geo, the place where the provider runs the model. Whether a request
// may choose that is up to the AIModel.
func (d *decoder) geo(v jsonval.Pos) {
	if d.present(v) {
		d.r.InferenceGeo = d.span(v)
		d.setting(v)
	}
}

// mcpServer reads the entry at s of mcp_servers. One behind a tunnel is a private server of
// the account
// (https://platform.claude.com/docs/en/agents-and-tools/mcp-tunnels/claude-platform/overview).
func (d *decoder) mcpServer(name string, s jsonval.Pos) {
	d.fields(s, "url")
	if url := d.get(s, "url"); d.x.Kind(url) == jsonval.KindString && !openWeb(d.inside(url), tunnelHost) {
		d.storedID(url, false)
	}
	d.serverTool(s, name)
}

// messagesFormat reads the JSON Schema the answer has to follow.
func (d *decoder) messagesFormat(v jsonval.Pos) {
	if d.object(v) {
		d.typeOf(v)
		d.schema("json_schema", d.get(v, "schema"))
	}
}

// messagesContainer reads container, the ID of a container or an object
// with its ID and the skills to load into it.
func (d *decoder) messagesContainer(v jsonval.Pos) {
	if d.x.Kind(v) == jsonval.KindString {
		d.stored("container", v, v, true)
		return
	}
	if !d.object(v) {
		return
	}
	d.storedID(d.get(v, "id"), true)
	if skills := d.get(v, "skills"); d.array(skills) {
		for _, s := range d.elements(skills) {
			// A skill of type anthropic is one every account has.
			if d.object(s) && !d.x.Is(d.get(s, "type"), "anthropic") {
				d.storedID(d.get(s, "skill_id"), false)
			}
		}
	}
	d.uninspected(KindReference, "container", v)
}

// messagesMessage reads one message.
func (d *decoder) messagesMessage(m jsonval.Pos) {
	d.fields(m, "role content output_config clear_at")
	d.speaker(d.get(m, "role"))
	d.shape(d.get(m, "output_config"), "", "effort")
	d.setting(d.get(m, "clear_at"))
	d.content(d.get(m, "content"), d.messagesBlock)
}

// messagesBlock reads one content block. A block of a type outside the
// table of "Uninspected input" is by reference.
func (d *decoder) messagesBlock(p jsonval.Pos) {
	d.fields(p, messagesBlockFields)
	switch typ := d.typeOf(p); typ {
	case "text":
		d.piece(KindText, typ, d.get(p, "text"))
		d.citations(d.get(p, "citations"))
	case "thinking":
		d.piece(KindReasoning, typ, d.get(p, "thinking"))
		d.opaque(d.get(p, "signature"))
	case "image", "document":
		d.sources(func() {
			d.text(KindText, "title", d.get(p, "title"))
			d.text(KindText, "context", d.get(p, "context"))
			d.messagesSource(typ, d.get(p, "source"))
		})
	case "search_result":
		d.sources(func() {
			d.text(KindText, "source", d.get(p, "source"))
			d.text(KindText, "title", d.get(p, "title"))
			d.content(d.get(p, "content"), d.messagesBlock)
		})
	case "tool_use":
		d.call(typ, d.get(p, "id"), d.get(p, "name"), d.get(p, "input"))
		d.shape(d.get(p, "caller"), "tool_id", "type")
	case "tool_result":
		first := len(d.c.Parts)
		d.content(d.get(p, "content"), d.messagesBlock)
		d.result(typ, first, d.get(p, "tool_use_id"), jsonval.NoPos)
	case "tool_addition":
		// It defines a tool in mid-conversation, or names one defined before.
		if def := d.get(p, "tool", "definition"); d.object(def) {
			d.typeOf(d.get(p, "tool"))
			d.messagesTool(def)
			break
		}
		d.uninspected(KindReference, typ, p)
	default:
		if typ == "container_upload" {
			d.storedID(d.get(p, "file_id"), false)
		}
		d.uninspected(KindReference, typ, p)
	}
	d.memberMarker(p, "cache_control")
}

// messagesSource reads the source of an image or a document.
func (d *decoder) messagesSource(typ string, s jsonval.Pos) {
	if !d.object(s) {
		return
	}
	d.fields(s, messagesSourceFields)
	d.setting(d.get(s, "media_type"))
	switch kind := d.typeOf(s); kind {
	case "base64":
		d.uninspected(KindMedia, typ, d.get(s, "data"))
	case "text":
		d.text(KindText, typ, d.get(s, "data"))
	case "content":
		d.content(d.get(s, "content"), d.messagesBlock)
	default:
		if kind == "file" {
			d.storedID(d.get(s, "file_id"), false)
		}
		d.uninspected(KindReference, typ, s)
	}
}

// citations reads the citations of a text, in an answer or in what the
// client sends back of one.
func (d *decoder) citations(v jsonval.Pos) {
	if d.array(v) {
		for _, c := range d.elements(v) {
			d.citation(c)
		}
	}
}

// citation reads one citation: what it quotes is text, and its opaque index
// is not.
func (d *decoder) citation(c jsonval.Pos) {
	d.shape(c, "cited_text document_title source title url", "type")
	d.opaque(d.get(c, "encrypted_index"))
}

// messagesTools reads a list of tools.
func (d *decoder) messagesTools(v jsonval.Pos) {
	if d.array(v) {
		for _, t := range d.elements(v) {
			d.messagesTool(t)
		}
	}
}

// messagesTool reads one tool. One with a type other than custom is defined
// by Anthropic.
func (d *decoder) messagesTool(t jsonval.Pos) {
	if !d.object(t) {
		return
	}
	d.outline(t, messagesToolFields, "allowed_callers")
	typ := d.typeOf(t)
	d.memberMarker(t, "cache_control")
	if typ == "" || typ == "custom" {
		d.function(t, d.get(t, "name"))
		return
	}
	// The advisor is a model of its own.
	d.fields(t, "model")
	d.forbid(d.get(t, "model"), otherModel)
	d.serverTool(t, typ)
}
