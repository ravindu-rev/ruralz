// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// The fields of the native API of Ollama that the decoder reads
// (https://docs.ollama.com/api/chat, https://docs.ollama.com/api/embed,
// https://github.com/ollama/ollama/blob/main/api/types.go). Its parser
// matches names in any case, so one that differs in case only is refused at
// every level.
const (
	ollamaFields        = "model messages stream format keep_alive tools options think truncate shift logprobs top_logprobs"
	ollamaEmbedFields   = "model input truncate dimensions options keep_alive"
	ollamaMessageFields = "role content thinking images tool_calls tool_name tool_call_id"
	ollamaCallFields    = "index name description arguments"
	ollamaRoles         = "system developer user assistant tool function"
)

// ollama reads the body of /api/chat or /api/embed.
func (d *decoder) ollama() {
	x, r := d.x, d.r
	embed := r.Operation == OpEmbed
	fields := ollamaFields
	if embed {
		fields = ollamaEmbedFields
	} else {
		// The API streams unless it is told not to.
		r.Stream = true
		r.cap = d.field("options", d.get(0, "options"), "num_predict")
	}
	for k, v := range d.members(0) {
		switch name := d.name(k, fields); {
		case name == "model":
			d.model(v)
		case name == "keep_alive":
			d.setting(v)
		case embed:
			if name == "input" {
				d.embeddingInput(v)
			}
		case name == "messages":
			d.eachMessage(v, d.ollamaMessage)
		case name == "stream":
			if d.present(v) {
				r.Stream = d.bool(v)
			}
		case name == "think":
			d.setting(v)
		case name == "options":
			if at := v; d.object(at) {
				for k, v := range d.members(at) {
					if d.name(k, "num_predict") == "num_predict" {
						// Below zero there is no cap.
						d.outputCap(at, k, v, false, true)
					}
				}
			}
		case name == "format":
			if d.setting(v); x.Kind(v) == jsonval.KindObjectStart {
				d.schema(name, v)
			}
		case name == "tools":
			if d.array(v) {
				for _, t := range d.elements(v) {
					d.ollamaTool(t)
				}
			}
		}
	}
}

// ollamaMessage reads one message.
func (d *decoder) ollamaMessage(m jsonval.Pos) {
	d.fields(m, ollamaMessageFields)
	if role := d.get(m, "role"); d.string(role) {
		// Its server lower-cases the role. One it does not know goes into the
		// template of the model, so it is text.
		if d.role = chatRole(pickFold(ollamaRoles, d.word(role))); d.role != RoleNone {
			d.mark(role)
		}
	}
	first := len(d.c.Parts)
	d.text(KindText, "content", d.get(m, "content"))
	d.text(KindReasoning, "thinking", d.get(m, "thinking"))
	if images := d.get(m, "images"); d.array(images) {
		for _, e := range d.elements(images) {
			d.uninspected(KindMedia, "images", e)
		}
	}
	if calls := d.get(m, "tool_calls"); d.array(calls) {
		for _, t := range d.elements(calls) {
			d.ollamaCall(t)
		}
	}
	if d.role == RoleTool {
		d.result("tool", first, d.get(m, "tool_call_id"), d.get(m, "tool_name"))
	}
}

// ollamaCall reads one entry of tool_calls.
func (d *decoder) ollamaCall(t jsonval.Pos) {
	if !d.object(t) {
		return
	}
	d.fields(t, "id type function")
	d.typeOf(t)
	if f := d.get(t, "function"); d.object(f) {
		d.fields(f, ollamaCallFields)
		d.call("function", d.get(t, "id"), d.get(f, "name"), d.get(f, "arguments"))
	}
}

// ollamaTool reads one entry of tools.
func (d *decoder) ollamaTool(t jsonval.Pos) {
	if !d.object(t) {
		return
	}
	d.fields(t, "type function items")
	typ := d.typeOf(t)
	if f := d.get(t, "function"); d.x.Kind(f) == jsonval.KindObjectStart {
		d.outline(f, "name description parameters", "")
		d.function(t, d.get(f, "name"))
	} else {
		d.serverTool(t, typ)
	}
}
