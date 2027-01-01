// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"encoding/base64"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// messagesRequest writes the body of Anthropic Messages
// (https://platform.claude.com/docs/en/api/messages/create,
// https://platform.claude.com/docs/en/api/openai-sdk).
func (f *form) messagesRequest(w *writer) {
	if f.limit == nil {
		f.missing("max_completion_tokens", "is missing, and dialect anthropic answers no request without an output cap")
		return
	}
	w.object(func() {
		w.field("model").string(f.target)
		w.field("max_tokens").int(*f.limit)
		if f.to.Stream {
			w.field("stream").bool(true)
		}
		w.someArray("system", func() {
			f.instructions(w, func(c piece) { f.messagesText(w, c) })
		})
		w.field("messages").array(func() {
			f.speeches(w, false, func(role Role, from, to int) {
				w.object(func() {
					w.field("role").string(role.String())
					w.field("content").array(func() {
						for i := from; f.more(w, i, to); i++ {
							f.messagesTurn(w, &f.turns[i])
						}
					})
				})
			})
		})
		f.sampling(w, "top_p")
		w.someArray("stop_sequences", func() {
			for i := 0; f.more(w, i, len(f.stops)); i++ {
				if f.blank(f.stops[i]) {
					f.refuse(f.stops[i], "is a stop sequence of nothing but space, which dialect anthropic does not take")
				}
				w.raw(f.x.Raw(f.stops[i]))
			}
		})
		f.messagesTools(w)
		w.someObject("output_config", func() {
			f.anthropicEffort(func(effort string) { w.field("effort").string(effort) })
			if f.answer.kind == "json_schema" {
				w.field("format").object(func() {
					w.field("type").string("json_schema")
					w.field("schema")
					f.described(w)
				})
			}
		})
		f.claudeThinking(w)
		f.cacheControl(w, f.marker)
	})
}

// sampling writes the settings that every dialect takes. All of them name the
// temperature alike, and topP is the name of the other one.
func (f *form) sampling(w *writer, topP string) {
	if f.temperature != 0 {
		w.field("temperature").raw(f.x.Raw(f.temperature))
	}
	if f.topP != 0 {
		w.field(topP).raw(f.x.Raw(f.topP))
	}
}

// anthropicEffort calls write with the reasoning_effort as the effort of
// Claude, which has no minimal one, and with nothing for none.
func (f *form) anthropicEffort(write func(string)) {
	word := f.word(f.effort)
	switch effort := pick("none minimal low medium high xhigh max", word); effort {
	case "":
		if len(word) > 0 {
			f.cannot(f.effort)
		}
	case "none":
	case "minimal":
		write("low")
	default:
		write(effort)
	}
}

// claudeThinking writes the member thinking. An effort of none turns it off. A client
// of the Responses API that asks for an effort or for a summary has it turned on, since
// some models have it off without the member, and gets a summary only if it asks for one
// (https://platform.claude.com/docs/en/build-with-claude/thinking/reference/configuration).
func (f *form) claudeThinking(w *writer) {
	switch {
	case f.x.Is(f.effort, "none"):
		w.field("thinking").object(func() { w.field("type").string("disabled") })
	case f.api == APIResponses && (f.effort != 0 || f.summary != 0) && f.adapts():
		w.field("thinking").object(func() {
			w.field("type").string("adaptive")
			if w.field("display"); f.summary != 0 {
				w.string("summarized")
			} else {
				w.string("omitted")
			}
		})
	}
}

// instructions calls write for what the messages of the system and of the
// developer say, blank texts left out. The dialects that keep them apart from
// the conversation have no place for them in it.
func (f *form) instructions(w *writer, write func(c piece)) {
	for i := 0; f.more(w, i, len(f.turns)); i++ {
		t := &f.turns[i]
		if t.role != RoleSystem {
			continue
		}
		pieces := f.piecesOf(t)
		for j := 0; f.more(w, j, len(pieces)); j++ {
			if c := pieces[j]; !f.void(c.value) {
				write(c)
			}
		}
	}
}

// speeches calls write for every message that the conversation makes at a
// provider: what one side says without the other one in between, which are the
// turns [from, to) without those that speaks leaves out. The results of tools
// are said by the user, and with apart by RoleTool in a message of their own.
func (f *form) speeches(w *writer, apart bool, write func(role Role, from, to int)) {
	last, from, to := RoleNone, 0, 0
	for i := 0; f.more(w, i, len(f.turns)); i++ {
		t := &f.turns[i]
		if !f.speaks(t) {
			continue
		}
		role := t.role
		if role == RoleTool && !apart {
			role = RoleUser
		}
		if role != last {
			if last != RoleNone {
				write(last, from, to)
			}
			last, from = role, i
		}
		to = i + 1
	}
	if last == RoleNone {
		f.missing("messages", "has nothing beside instructions, and dialect "+string(f.to.Dialect)+" answers a message")
		return
	}
	write(last, from, to)
}

// speaks reports whether the turn t is one of the conversation and has anything
// for a model.
func (f *form) speaks(t *turn) bool {
	switch {
	case t.role == RoleSystem:
		return false
	case t.role == RoleTool, t.calls.to > t.calls.from:
		return true
	}
	for _, c := range f.piecesOf(t) {
		if !c.kind.silent() && (c.kind != pieceText || !f.void(c.value)) {
			return true
		}
	}
	return false
}

// messagesTurn writes the content blocks of the turn t.
func (f *form) messagesTurn(w *writer, t *turn) {
	switch t.role {
	case RoleSystem:
		return
	case RoleTool:
		f.messagesResultOf(w, t)
		return
	default:
	}
	pieces := f.piecesOf(t)
	for i := 0; f.more(w, i, len(pieces)); i++ {
		f.messagesPiece(w, pieces[i])
	}
	calls := f.callsOf(t)
	for i := 0; f.more(w, i, len(calls)); i++ {
		c := &calls[i]
		w.object(func() {
			w.field("type").string("tool_use")
			w.field("id")
			f.callID(w, c)
			w.field("name").raw(f.x.Raw(c.name))
			w.field("input")
			f.argumentsOf(w, c, false)
		})
	}
}

// messagesPiece writes the content block that the piece c is, if it is any.
func (f *form) messagesPiece(w *writer, c piece) {
	switch c.kind {
	case pieceText:
		if !f.void(c.value) {
			f.messagesText(w, c)
		}
	case pieceImage:
		f.messagesImage(w, c)
	case pieceFile:
		f.messagesFile(w, c)
	case pieceLink:
		f.messagesLink(w, c)
	case pieceThought:
		f.messagesThought(w, c)
	case pieceKept, pieceForeign, pieceChanged, pieceCut:
	default:
		f.cannot(c.at)
	}
}

// messagesThought writes a block of reasoning, which has all of it in the signature: the
// text is for a reader, and a block without one is as good
// (https://platform.claude.com/docs/en/build-with-claude/thinking/reference/blocks).
func (f *form) messagesThought(w *writer, c piece) {
	s, _ := unseal(f.inside(c.value))
	w.object(func() {
		if s.kind == sealRedacted {
			w.field("type").string("redacted_thinking")
			w.field("data")
		} else {
			w.field("type").string("thinking")
			w.field("thinking").string("")
			w.field("signature")
		}
		f.signed(w, c.value)
	})
}

// messagesText writes a text block.
func (f *form) messagesText(w *writer, c piece) {
	w.object(func() {
		w.field("type").string("text")
		w.field("text").raw(f.x.Raw(c.value))
		f.cacheControl(w, c.marker)
	})
}

// cacheControl writes the marker at p, if there is one.
func (f *form) cacheControl(w *writer, p jsonval.Pos) {
	if f.sent(p) {
		w.field("cache_control").raw(f.x.Raw(p))
	}
}

// messagesResultOf writes the result of a tool, which may show an image or a document
// (https://platform.claude.com/docs/en/agents-and-tools/tool-use/handle-tool-calls). One
// marker behind it is as good as several inside of it.
func (f *form) messagesResultOf(w *writer, t *turn) {
	pieces := f.piecesOf(t)
	said, text, marker := 0, jsonval.Pos(0), jsonval.Pos(0)
	for i := 0; f.more(w, i, len(pieces)); i++ {
		switch c := &pieces[i]; {
		case c.kind != pieceText:
			said, text = said+1, 0
		case !f.void(c.value):
			said, text = said+1, c.value
		}
		if m := pieces[i].marker; m != 0 {
			marker = m
		}
	}
	w.object(func() {
		w.field("type").string("tool_result")
		w.field("tool_use_id")
		f.callID(w, &f.calls[t.call])
		if said == 1 && text != 0 {
			w.field("content").raw(f.x.Raw(text))
		} else {
			w.someArray("content", func() {
				for i := 0; f.more(w, i, len(pieces)); i++ {
					c := pieces[i]
					c.marker = 0
					f.messagesPiece(w, c)
				}
			})
		}
		f.cacheControl(w, marker)
	})
}

// messagesImage writes an image block.
func (f *form) messagesImage(w *writer, c piece) {
	m, inline := f.image(c)
	typ := imageType("image/jpeg image/png image/gif image/webp", m.typ)
	if inline && typ == "" {
		f.refuse(c.value, "is an image of a format that dialect anthropic does not take")
	}
	w.object(func() {
		w.field("type").string("image")
		w.field("source").object(func() {
			if !inline {
				w.field("type").string("url")
				w.field("url").raw(f.x.Raw(c.value))
				return
			}
			w.field("type").string("base64")
			w.field("media_type").string(typ)
			w.field("data").base64(m.data)
		})
		f.cacheControl(w, c.marker)
	})
}

// messagesFile writes a document block: a PDF, or plain text as a string.
func (f *form) messagesFile(w *writer, c piece) {
	m := f.file(c)
	typ := pick("application/pdf text/plain", m.typ)
	if typ == "" {
		f.refuse(c.value, "is a document of a format that dialect anthropic does not take")
		return
	}
	w.object(func() {
		w.field("type").string("document")
		w.field("source").object(func() {
			if typ != "text/plain" {
				w.field("type").string("base64")
				w.field("media_type").string(typ)
				w.field("data").base64(m.data)
				return
			}
			w.field("type").string("text")
			w.field("media_type").string(typ)
			w.field("data").text(func() {
				if !w.decoded(m.data) {
					f.refuse(c.value, "is no text in UTF-8")
				}
			})
		})
		if !f.blank(c.note) {
			w.field("title").raw(f.x.Raw(c.note))
		}
		f.cacheControl(w, c.marker)
	})
}

// messagesLink writes a document block for a file that Anthropic gets from the web
// (https://platform.claude.com/docs/en/build-with-claude/pdf-support).
func (f *form) messagesLink(w *writer, c piece) {
	f.link(c)
	w.object(func() {
		w.field("type").string("document")
		w.field("source").object(func() {
			w.field("type").string("url")
			w.field("url").raw(f.x.Raw(c.value))
		})
		if !f.blank(c.note) {
			w.field("title").raw(f.x.Raw(c.note))
		}
		f.cacheControl(w, c.marker)
	})
}

// decoded puts the text that raw holds, the text of a JSON string in base64,
// into the string at hand. It reads one piece of it after the other, so it takes
// no memory for any of them, and stops with false at the first one that is no
// base64 or no UTF-8.
func (w *writer) decoded(raw []byte) bool {
	const chars = 1 << 10
	var (
		in  [chars]byte
		out [chars/4*3 + utf8.UTFMax]byte
		// n is the number of characters in in, left that of the bytes in out
		// that a character starts with and that the next piece goes on with.
		n, left int
		// ended follows the padding, which nothing comes after.
		ended bool
	)
	piece := func() bool {
		size, err := base64.StdEncoding.Decode(out[left:], in[:n])
		if err != nil || ended {
			return false
		}
		text := out[:left+size]
		whole := len(text)
		for whole > 0 && len(text)-whole < utf8.UTFMax && !utf8.RuneStart(text[whole-1]) {
			whole--
		}
		if whole--; whole < 0 || utf8.FullRune(text[whole:]) {
			whole = len(text)
		}
		if !utf8.Valid(text[:whole]) {
			return false
		}
		w.escaped(text[:whole])
		ended, left, n = in[n-1] == '=', copy(out[:], text[whole:]), 0
		return true
	}
	u := jsonval.Unescaper{Raw: raw}
	for text := u.Next(); text != nil; text = u.Next() {
		for len(text) > 0 {
			size := copy(in[n:], text)
			if n, text = n+size, text[size:]; n == len(in) && !piece() {
				return false
			}
		}
	}
	return (n == 0 || piece()) && left == 0
}

// messagesTools writes the tools and the choice among them.
func (f *form) messagesTools(w *writer) {
	w.someArray("tools", func() {
		for i := 0; f.more(w, i, len(f.tools)); i++ {
			d := &f.tools[i]
			if !f.mayCall(d) {
				continue
			}
			w.object(func() {
				w.field("name").raw(f.x.Raw(d.name))
				if !f.blank(d.description) {
					w.field("description").raw(f.x.Raw(d.description))
				}
				w.field("input_schema")
				f.schema(w, d.parameters)
				if d.strict {
					w.field("strict").bool(true)
				}
			})
		}
	})
	if len(f.tools) == 0 || f.choice == choiceAuto && !f.serial {
		return
	}
	w.field("tool_choice").object(func() {
		switch f.choice {
		case choiceNone:
			w.field("type").string("none")
			return
		case choiceRequired:
			w.field("type").string("any")
		case choiceNamed:
			w.field("type").string("tool")
			w.field("name").raw(f.x.Raw(f.chosen))
		default:
			w.field("type").string("auto")
		}
		if f.serial {
			w.field("disable_parallel_tool_use").bool(true)
		}
	})
}
