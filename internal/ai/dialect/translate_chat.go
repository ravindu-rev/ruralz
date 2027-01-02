// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// chatRequest writes the body for the surfaces of mistral and ollama in the
// format of Chat Completions. Each knows a part of its fields: mistral
// refuses any other, and ollama leaves it out without a word
// (https://docs.mistral.ai/openapi.yaml,
// https://github.com/ollama/ollama/blob/main/openai/openai.go).
func (f *form) chatRequest(w *writer) {
	mistral := f.to.Dialect == v1alpha1.AIDialectMistral
	w.object(func() {
		w.field("model").string(f.target)
		if f.to.Stream {
			w.field("stream").bool(true)
			if !mistral {
				// Mistral ends every stream with its usage.
				w.field("stream_options").object(func() { w.field("include_usage").bool(true) })
			}
		}
		if f.limit != nil {
			w.field("max_tokens").int(*f.limit)
		}
		f.chatMessages(w)
		f.sampling(w, "top_p")
		if f.presence != 0 {
			w.field("presence_penalty").raw(f.x.Raw(f.presence))
		}
		if f.frequency != 0 {
			w.field("frequency_penalty").raw(f.x.Raw(f.frequency))
		}
		if f.seed != nil {
			name := "seed"
			if mistral {
				name = "random_seed"
			}
			w.field(name).int(*f.seed)
		}
		w.someArray("stop", func() { f.stopSequences(w) })
		if f.logprobs {
			w.field("logprobs").bool(true)
			if f.topLogprobs != nil {
				w.field("top_logprobs").int(*f.topLogprobs)
			}
		}
		if f.effort != 0 {
			w.field("reasoning_effort").raw(f.x.Raw(f.effort))
		}
		f.chatTools(w)
		f.chatFormat(w)
		if mistral {
			if f.cacheKey != "" {
				w.field("prompt_cache_key").string(f.cacheKey)
			}
			if f.metadata != 0 {
				w.field("metadata").raw(f.x.Raw(f.metadata))
			}
		}
	})
}

// stopSequences writes the stop sequences as they are.
func (f *form) stopSequences(w *writer) {
	for i := 0; f.more(w, i, len(f.stops)); i++ {
		w.raw(f.x.Raw(f.stops[i]))
	}
}

// chatMessages writes the messages. One without anything in it is left out.
func (f *form) chatMessages(w *writer) {
	said := false
	w.field("messages").array(func() {
		for i := 0; f.more(w, i, len(f.turns)); {
			t := f.turns[i]
			for i++; f.goesOn(&t, i); i++ {
				t.pieces.to, t.calls.to = f.turns[i].pieces.to, f.turns[i].calls.to
			}
			if n, _ := f.audible(&t); t.role != RoleTool && n == 0 && t.calls.from == t.calls.to {
				continue
			}
			said = true
			w.object(func() { f.chatMessage(w, &t) })
		}
	})
	if !said {
		f.missing("messages", "says nothing")
	}
}

// goesOn reports whether the turn i is a part of the message t in front of it. What the
// model has said in one answer is one message of Chat Completions, with its calls behind
// its text, and several items of a Responses request.
func (f *form) goesOn(t *turn, i int) bool {
	return f.api == APIResponses && t.role == RoleAssistant && i < len(f.turns) && f.turns[i].role == RoleAssistant
}

// audible returns how many pieces of the message t say anything, with the last of them.
func (f *form) audible(t *turn) (n int, last *piece) {
	pieces := f.piecesOf(t)
	for i := range pieces {
		if c := &pieces[i]; !c.kind.silent() {
			n, last = n+1, c
		}
	}
	return n, last
}

// chatMessage writes the members of the message t.
func (f *form) chatMessage(w *writer, t *turn) {
	w.field("role").string(t.role.String())
	switch n, last := f.audible(t); {
	case n == 1 && last.kind == pieceText:
		w.field("content").raw(f.x.Raw(last.value))
	case n > 0:
		w.field("content").array(func() {
			pieces := f.piecesOf(t)
			for i := 0; f.more(w, i, len(pieces)); i++ {
				if !pieces[i].kind.silent() {
					w.object(func() { f.chatPart(w, pieces[i]) })
				}
			}
		})
	case t.role == RoleTool:
		w.field("content").string("")
	}
	calls := f.callsOf(t)
	w.someArray("tool_calls", func() {
		for i := 0; f.more(w, i, len(calls)); i++ {
			c := &calls[i]
			w.object(func() {
				w.field("id")
				f.callID(w, c)
				w.field("type").string("function")
				w.field("function").object(func() {
					w.field("name").raw(f.x.Raw(c.name))
					w.field("arguments")
					f.argumentsOf(w, c, true)
				})
			})
		}
	})
	if t.role == RoleTool {
		w.field("tool_call_id")
		f.callID(w, &f.calls[t.call])
		if t.tool != 0 {
			w.field("name").raw(f.x.Raw(t.tool))
		}
	}
}

// chatPart writes the members of the content part c.
func (f *form) chatPart(w *writer, c piece) {
	mistral := f.to.Dialect == v1alpha1.AIDialectMistral
	switch c.kind {
	case pieceText:
		w.field("type").string("text")
		w.field("text").raw(f.x.Raw(c.value))
	case pieceImage:
		m, inline := f.image(c)
		switch {
		case mistral:
		case !inline:
			// It reads nothing from the web.
			f.refuse(c.value, "is no data URL, and dialect ollama takes no other")
		case !has("image/jpeg image/jpg image/png image/webp", m.typ):
			f.refuse(c.value, "is an image of a format that dialect ollama does not take")
		}
		w.field("type").string("image_url")
		w.field("image_url").object(func() {
			if w.field("url"); inline {
				m.url(w)
			} else {
				w.raw(f.x.Raw(c.value))
			}
			if mistral && has("low auto high", f.word(c.note)) {
				w.field("detail").raw(f.x.Raw(c.note))
			}
		})
	case pieceAudio, pieceClip:
		format, data := f.sound(c, "")
		w.field("type").string("input_audio")
		if mistral {
			w.field("input_audio").base64(data)
			return
		}
		w.field("input_audio").object(func() {
			switch w.field("data").base64(data); {
			case format != "":
				w.field("format").string(format)
			case c.note != 0:
				w.field("format").raw(f.x.Raw(c.note))
			}
		})
	case pieceFile, pieceLink:
		if !mistral {
			f.cannot(c.at)
			return
		}
		w.field("type").string("document_url")
		if w.field("document_url"); c.kind == pieceLink {
			f.link(c)
			w.raw(f.x.Raw(c.value))
		} else {
			f.file(c).url(w)
		}
		if c.note != 0 {
			w.field("document_name").raw(f.x.Raw(c.note))
		}
	default:
		f.cannot(c.at)
	}
}

// chatTools writes the tools and the choice among them.
func (f *form) chatTools(w *writer) {
	mistral := f.to.Dialect == v1alpha1.AIDialectMistral
	if !mistral && f.choice == choiceNone {
		// Without tools the model calls none.
		return
	}
	w.someArray("tools", func() {
		for i := 0; f.more(w, i, len(f.tools)); i++ {
			d := &f.tools[i]
			if !f.mayCall(d) {
				continue
			}
			w.object(func() {
				w.field("type").string("function")
				w.field("function").object(func() {
					w.field("name").raw(f.x.Raw(d.name))
					if d.description != 0 {
						w.field("description").raw(f.x.Raw(d.description))
					}
					w.field("parameters")
					f.schema(w, d.parameters)
					if d.strict {
						w.field("strict").bool(true)
					}
				})
			})
		}
	})
	if !mistral || len(f.tools) == 0 {
		return
	}
	switch f.choice {
	case choiceNone:
		w.field("tool_choice").string("none")
	case choiceRequired:
		w.field("tool_choice").string("required")
	case choiceNamed:
		w.field("tool_choice").object(func() {
			w.field("type").string("function")
			w.field("function").object(func() { w.field("name").raw(f.x.Raw(f.chosen)) })
		})
	case choiceAuto:
	}
	if f.serial {
		w.field("parallel_tool_calls").bool(false)
	}
}

// chatFormat writes the response_format.
func (f *form) chatFormat(w *writer) {
	a := &f.answer
	if a.kind == "" {
		return
	}
	w.field("response_format").object(func() {
		w.field("type").string(a.kind)
		if a.schema == 0 {
			return
		}
		w.field("json_schema").object(func() {
			w.field("name").raw(f.x.Raw(a.name))
			if a.description != 0 {
				w.field("description").raw(f.x.Raw(a.description))
			}
			w.field("schema").raw(f.x.Raw(a.schema))
			if a.strict {
				w.field("strict").bool(true)
			}
		})
	})
}
