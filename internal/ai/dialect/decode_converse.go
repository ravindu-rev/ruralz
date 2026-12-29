// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"math"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// The fields of Bedrock Converse that the decoder reads
// (https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Converse.html).
const (
	converseFields = "messages system inferenceConfig toolConfig guardrailConfig additionalModelRequestFields " +
		"additionalModelResponseFieldPaths promptVariables outputConfig performanceConfig serviceTier " +
		"projectIdentifier"
	converseBlockFields = "text image document video audio toolUse toolResult guardContent cachePoint " +
		"reasoningContent citationsContent searchResult json"
	converseDocumentFields = "format name source context citations"
	converseResultFields   = "source title content citations"
)

// The fields of additionalModelRequestFields that say what a field of the
// Node's concern says too. Bedrock hands them to the model as parameters of
// its own API, each model having names of its own
// (https://docs.aws.amazon.com/bedrock/latest/userguide/model-parameters.html).
const (
	extraCaps = "max_tokens max_completion_tokens max_output_tokens max_tokens_to_sample max_gen_len " +
		"max_new_tokens maxTokens maxTokenCount maxOutputTokens"
	extraChoices = "n num_generations numResults candidateCount"
	// extraConfigs are the objects that hold them in some of those APIs.
	extraConfigs = "inferenceConfig textGenerationConfig generationConfig"
	extraFields  = "anthropic_beta cache_control tools fallbacks billing_policy inference_geo"
)

// converse reads the body of a Converse or ConverseStream request.
func (d *decoder) converse() {
	r := d.r
	r.cap = d.field("inferenceConfig", d.get(0, "inferenceConfig"), "maxTokens")
	for k, v := range d.members(0) {
		switch d.name(k, converseFields) {
		case "messages":
			d.eachMessage(v, d.converseMessage)
		case "system":
			d.role = RoleSystem
			d.converseBlocks(v, false)
			d.sweep(v)
			d.role = RoleNone
		case "inferenceConfig":
			if at := v; d.object(at) {
				for k, v := range d.members(at) {
					if d.name(k, "maxTokens temperature topP stopSequences") == "maxTokens" {
						d.outputCap(at, k, v, false, false)
					}
				}
			}
		case "toolConfig":
			if d.object(v) {
				d.fields(v, "tools toolChoice")
				d.converseTools(d.get(v, "tools"))
				// What is left of the choice is the name of a tool.
				d.shape(d.get(v, "toolChoice"), "auto any tool name", "")
			}
		case "guardrailConfig":
			d.converseGuardrail(v)
		case "additionalModelRequestFields":
			if d.object(v) {
				d.converseExtra(v)
			}
		case "additionalModelResponseFieldPaths":
			d.setting(v)
		case "promptVariables":
			// The values that go into a prompt stored with Bedrock, whose names
			// are left to sweep.
			if d.object(v) {
				for _, e := range d.members(v) {
					d.shape(e, "text", "")
					d.value(KindText, "promptVariables", e)
				}
			}
		case "outputConfig":
			d.shape(v, "textFormat structure jsonSchema", "type effort")
			d.converseFormat(d.get(v, "textFormat", "structure", "jsonSchema"))
		case "performanceConfig", "serviceTier":
			d.shape(v, "", "latency type")
		case "projectIdentifier":
			d.forbid(v, "names a project, which is up to the operator")
		default:
		}
	}
}

// converseGuardrail reads guardrailConfig. An ID, which is letters and digits, names a
// guardrail of the operator's account, and an ARN may name one of another account.
func (d *decoder) converseGuardrail(v jsonval.Pos) {
	const fields = "guardrailIdentifier guardrailVersion trace streamProcessingMode"
	d.fields(v, fields)
	id := d.get(v, "guardrailIdentifier")
	if d.x.Kind(id) == jsonval.KindString && !madeOf(d.inside(id), alphanumeric, 0, math.MaxInt) {
		d.forbid(id, otherAccount)
	}
	d.shape(v, "", fields)
}

// converseFormat reads the JSON Schema of the answer, which is a string.
func (d *decoder) converseFormat(v jsonval.Pos) {
	d.outline(v, "schema name description", "")
	first := len(d.c.Texts)
	d.schema("jsonSchema", v)
	if s := d.get(v, "schema"); d.x.Kind(s) == jsonval.KindString {
		for i := first; i < len(d.c.Texts); i++ {
			if d.c.Texts[i].Span == d.span(s) {
				d.c.Texts[i].Form = FormJSON
			}
		}
	}
}

// converseMessage reads one message.
func (d *decoder) converseMessage(m jsonval.Pos) {
	d.fields(m, "role content")
	d.speaker(d.get(m, "role"))
	d.converseBlocks(d.get(m, "content"), false)
}

// converseBlocks reads a list of content blocks: of a message, of the
// system prompt or of the result of a tool. A block holds one thing, so the
// one with a cache marker holds nothing else, and taking out the marker
// takes out no content. With pieces the texts of the list are the pieces of one.
func (d *decoder) converseBlocks(blocks jsonval.Pos, pieces bool) {
	d.inRow(func() { d.converseList(blocks, pieces) })
}

// converseList is converseBlocks for a list inside of a block, whose texts go on in those
// of the blocks beside that.
func (d *decoder) converseList(blocks jsonval.Pos, pieces bool) {
	if !d.array(blocks) {
		return
	}
	for _, b := range d.elements(blocks) {
		if !d.object(b) {
			continue
		}
		switch typ, v := d.union(b, converseBlockFields); typ {
		case "":
		case "cachePoint":
			d.marker(d.element(blocks, b), v)
		default:
			first := len(d.c.Texts)
			if d.converseBlock(typ, v, false); pieces && typ == "text" {
				d.strandAt(strandText, first, v)
			}
		}
	}
}

// converseBlock reads the content block that has the member typ with the
// value v. A block of a type the API did not have when this release was
// built is by reference. own is set for the blocks of an answer itself, in which
// a list has one text in pieces. The blocks further in have texts of their own.
func (d *decoder) converseBlock(typ string, v jsonval.Pos, own bool) {
	switch typ {
	case "text":
		d.piece(KindText, typ, v)
	case "json":
		d.value(KindToolResult, typ, v)
	case "image", "video", "audio":
		if d.object(v) {
			d.fields(v, "format source error")
			d.setting(d.get(v, "format"))
			d.converseSource(typ, d.get(v, "source"))
		}
	case "document":
		if d.object(v) {
			d.fields(v, converseDocumentFields)
			d.setting(d.get(v, "format"))
			d.sources(func() {
				d.text(KindOther, "name", d.get(v, "name"))
				d.text(KindText, "context", d.get(v, "context"))
				d.converseSource(typ, d.get(v, "source"))
			})
		}
	case "searchResult":
		if d.object(v) {
			d.fields(v, converseResultFields)
			d.sources(func() {
				d.text(KindText, "source", d.get(v, "source"))
				d.text(KindText, "title", d.get(v, "title"))
				d.converseBlocks(d.get(v, "content"), false)
			})
		}
	case "toolUse":
		if d.object(v) {
			d.fields(v, "toolUseId name input type")
			if t := d.typeOf(v); t != "" {
				// The call of a tool that Bedrock runs says so.
				typ = t
			}
			d.call(typ, d.get(v, "toolUseId"), d.get(v, "name"), d.get(v, "input"))
		}
	case "toolResult":
		if d.object(v) {
			d.fields(v, "toolUseId content status type")
			d.typeOf(v)
			d.setting(d.get(v, "status"))
			first := len(d.c.Parts)
			d.converseBlocks(d.get(v, "content"), own)
			d.result(typ, first, d.get(v, "toolUseId"), jsonval.NoPos)
		}
	case "guardContent":
		if d.object(v) {
			d.converseGuarded(v)
		}
	case "reasoningContent":
		if d.object(v) {
			d.converseReasoning(v)
		}
	case "citationsContent":
		if d.object(v) {
			d.fields(v, "content citations")
			d.converseList(d.get(v, "content"), own)
			d.shape(d.get(v, "citations"), converseCitationNames, "")
		}
	default:
		d.mark(v - 1)
		d.uninspected(KindReference, typ, v)
	}
}

// converseCitationNames are the fields of a citation: what it quotes and
// where that is from, which is text.
const converseCitationNames = "title source sourceContent text location web url domain documentChar " +
	"documentPage documentChunk searchResultLocation"

// converseGuarded reads guardContent, which is content that a guardrail of
// Bedrock looks at.
func (d *decoder) converseGuarded(v jsonval.Pos) {
	const typ = "guardContent"
	switch name, e := d.union(v, "text image"); name {
	case "":
	case "text":
		if d.object(e) {
			d.fields(e, "text qualifiers")
			// A qualifier says where the text is what the answer has to go by.
			qualifiers, grounds := d.get(e, "qualifiers"), false
			for _, q := range d.elements(qualifiers) {
				grounds = grounds || d.x.Is(q, "grounding_source")
			}
			add := func() { d.piece(KindText, typ, d.get(e, "text")) }
			if grounds {
				d.sources(add)
			} else {
				add()
			}
			d.setting(qualifiers)
		}
	case "image":
		d.converseBlock(name, e, false)
	default:
		d.mark(e - 1)
		d.uninspected(KindReference, typ, e)
	}
}

// converseReasoning reads reasoningContent.
func (d *decoder) converseReasoning(v jsonval.Pos) {
	const typ = "reasoningContent"
	switch name, e := d.union(v, "reasoningText redactedContent"); name {
	case "":
	case "reasoningText":
		if d.object(e) {
			d.fields(e, "text signature")
			d.piece(KindReasoning, typ, d.get(e, "text"))
			d.opaque(d.get(e, "signature"))
		}
	default:
		d.mark(e - 1)
		d.uninspected(KindReference, name, e)
		d.opaque(e)
	}
}

// converseSource reads the source of an image, a document, a video or a
// sound.
func (d *decoder) converseSource(typ string, s jsonval.Pos) {
	if !d.object(s) {
		return
	}
	switch name, v := d.union(s, "bytes s3Location text content"); name {
	case "":
	case "bytes":
		d.uninspected(KindMedia, typ, v)
	case "text":
		d.text(KindText, typ, v)
	case "content":
		d.converseBlocks(v, false)
	default:
		if name == "s3Location" && d.object(v) {
			d.fields(v, "uri bucketOwner")
			d.forbid(d.get(v, "bucketOwner"), otherAccount)
			d.storedID(d.get(v, "uri"), false)
		}
		d.mark(v - 1)
		d.uninspected(KindReference, typ, v)
	}
}

// converseTools reads toolConfig.tools. An entry is one tool or a cache
// marker, never both.
func (d *decoder) converseTools(tools jsonval.Pos) {
	if !d.array(tools) {
		return
	}
	for _, t := range d.elements(tools) {
		if !d.object(t) {
			continue
		}
		switch name, v := d.union(t, "toolSpec systemTool cachePoint"); name {
		case "":
		case "toolSpec":
			d.outline(v, "name description inputSchema strict", "")
			d.get(v, "inputSchema", "json")
			d.function(v, d.get(v, "name"))
		case "cachePoint":
			d.marker(d.element(tools, t), v)
		default:
			// A systemTool says which one it is, any other entry does not.
			tool := name
			if name == "systemTool" {
				if n := d.label(d.get(v, "name")); n != "" {
					tool = n
				}
			}
			d.mark(v - 1)
			d.serverTool(v, tool)
		}
	}
}

// converseExtra reads additionalModelRequestFields, which Bedrock adds to
// the request the model gets. A cap, a choice count, a beta, a tool, a cache
// marker, or a field that is up to the operator counts there as it does in its
// own place, and every other text in it is input.
func (d *decoder) converseExtra(p jsonval.Pos) {
	d.converseLimits(p)
	for k, v := range d.members(p) {
		switch name := d.name(k, extraConfigs+" "+extraFields); {
		case has(extraConfigs, name):
			d.converseLimits(v)
		case name == "anthropic_beta":
			d.converseBetas(d.member(p, k, v), v)
		case name == "cache_control":
			d.memberMarker(p, name)
		case name == "fallbacks":
			d.forbid(v, otherModels)
		case name == "billing_policy":
			d.billing(v)
		case name == "inference_geo":
			d.geo(v)
		case name == "tools" && d.x.Kind(v) == jsonval.KindArrayStart:
			d.messagesTools(v)
		}
	}
}

// converseBetas reads the betas of Anthropic that a body asks for, one or a
// list of them. Those the operator has not listed never reach the provider.
func (d *decoder) converseBetas(s slot, v jsonval.Pos) {
	d.r.betaSlot = s
	if d.x.Kind(v) == jsonval.KindString {
		d.converseBeta(s, v)
		return
	}
	if d.array(v) {
		for _, b := range d.elements(v) {
			d.converseBeta(d.element(v, b), b)
		}
	}
}

func (d *decoder) converseBeta(s slot, b jsonval.Pos) {
	d.r.betas = push(&d.walker, d.r.betas, beta{s, d.span(b)}, betaSize)
	d.claim(b)
}

// converseLimits reads the caps and the choice counts among the members of
// the object at p.
func (d *decoder) converseLimits(p jsonval.Pos) {
	for k, v := range d.members(p) {
		switch name := d.name(k, extraCaps+" "+extraChoices); {
		case has(extraCaps, name):
			d.outputCap(p, k, v, false, false)
		case has(extraChoices, name):
			d.choices(v)
		}
	}
}
