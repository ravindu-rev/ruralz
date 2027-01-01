// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"math"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// converseRequest writes the body of Bedrock Converse
// (https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Converse.html).
func (f *form) converseRequest(w *writer) {
	documents := 0
	last := f.lastSpeaker()
	w.object(func() {
		w.someArray("system", func() {
			f.instructions(w, func(c piece) {
				w.object(func() { w.field("text").raw(f.x.Raw(c.value)) })
				f.cachePoint(w, c.marker)
			})
		})
		w.field("messages").array(func() {
			f.speeches(w, false, func(role Role, from, to int) {
				w.object(func() {
					w.field("role").string(role.String())
					w.field("content").array(func() {
						f.converseContent(w, f.turns[from:to], &documents)
						if to == last+1 {
							// A marker of the request itself goes behind all of it.
							f.cachePoint(w, f.marker)
						}
					})
				})
			})
		})
		w.someObject("inferenceConfig", func() {
			if f.limit != nil {
				w.field("maxTokens").int(min(*f.limit, math.MaxInt32))
			}
			f.sampling(w, "topP")
			w.someArray("stopSequences", func() { f.stopSequences(w) })
		})
		f.converseTools(w)
		w.someObject("outputConfig", func() {
			f.converseFormat(w)
			f.anthropicEffort(func(effort string) { w.field("effort").string(effort) })
		})
		// Converse has no word for thinking, and Claude takes that of its own API
		// (https://docs.aws.amazon.com/bedrock/latest/userguide/claude-messages-extended-thinking.html).
		if f.x.Is(f.effort, "none") && !f.claude() {
			f.cannot(f.effort)
		}
		f.converseGuardrail(w)
		w.someObject("additionalModelRequestFields", func() { f.claudeThinking(w) })
	})
}

// claude reports whether the model is one of Anthropic, which the ID of a
// model or of an inference profile across Regions says.
func (f *form) claude() bool { return strings.Contains(f.target, claude) }

// lastSpeaker returns the position of the last turn that says anything, and -1
// if none does.
func (f *form) lastSpeaker() int {
	last := len(f.turns) - 1
	for last >= 0 && !f.speaks(&f.turns[last]) {
		last--
	}
	return last
}

// converseContent writes the content blocks of one message, which the turns
// have, and counts the documents in it.
func (f *form) converseContent(w *writer, turns []turn, documents *int) {
	text, document := false, jsonval.Pos(0)
	for i := 0; f.more(w, i, len(turns)); i++ {
		t := &turns[i]
		switch t.role {
		case RoleSystem:
			continue
		case RoleTool:
			f.converseResult(w, t, documents)
			continue
		default:
		}
		pieces := f.piecesOf(t)
		for i := 0; f.more(w, i, len(pieces)); i++ {
			c := pieces[i]
			switch {
			case c.kind == pieceFile:
				document = c.at
				*documents++
			case c.kind == pieceText && f.void(c.value), c.kind.silent():
				continue
			}
			text = text || c.kind == pieceText
			w.object(func() { f.conversePiece(w, c, *documents) })
			f.cachePoint(w, c.marker)
		}
		f.converseCalls(w, t)
	}
	if document != 0 && !text {
		f.refuse(document, "is a document without text beside it, which dialect bedrock does not take")
	}
}

// cachePoint writes the marker at p as a block of its own behind what it is
// about, for the models that have explicit markers
// (https://docs.aws.amazon.com/bedrock/latest/userguide/prompt-caching.html).
func (f *form) cachePoint(w *writer, p jsonval.Pos) {
	if !f.claude() || !f.sent(p) {
		return
	}
	w.object(func() {
		w.field("cachePoint").object(func() {
			w.field("type").string("default")
			if ttl := f.x.Get(p, "ttl"); f.string(ttl) {
				w.field("ttl").raw(f.x.Raw(ttl))
			}
		})
	})
}

// conversePiece writes the member of a content block that c is. A document is
// the one with the number n.
func (f *form) conversePiece(w *writer, c piece, n int) {
	switch c.kind {
	case pieceText:
		w.field("text").raw(f.x.Raw(c.value))
	case pieceImage:
		f.converseImage(w, c)
	case pieceAudio, pieceClip:
		format, data := f.sound(c, converseSounds)
		w.field("audio").object(func() {
			w.field("format").string(format)
			w.field("source").object(func() { w.field("bytes").base64(data) })
		})
	case pieceFile:
		f.converseDocument(w, c, n)
	case pieceThought:
		f.converseThought(w, c)
	case pieceLink:
		f.refuse(c.value, "names a file elsewhere, and dialect bedrock takes none")
	default:
		f.cannot(c.at)
	}
}

// converseSounds are the formats of sounds that Converse takes
// (https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_AudioBlock.html).
const converseSounds = "wav mp3 opus aac flac mp4 ogg mkv mka x-aac m4a mpeg mpga pcm webm"

// converseThought writes a block of reasoning, with the text that it was signed with
// (https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ReasoningContentBlock.html).
func (f *form) converseThought(w *writer, c piece) {
	s, _ := unseal(f.inside(c.value))
	w.field("reasoningContent").object(func() {
		if s.kind == sealRedacted {
			w.field("redactedContent")
			f.signed(w, c.value)
			return
		}
		w.field("reasoningText").object(func() {
			if w.field("text"); c.note != 0 {
				w.raw(f.x.Raw(c.note))
			} else {
				w.string("")
			}
			w.field("signature")
			f.signed(w, c.value)
		})
	})
}

// converseCalls writes a content block for every call in the turn t.
func (f *form) converseCalls(w *writer, t *turn) {
	calls := f.callsOf(t)
	for i := 0; f.more(w, i, len(calls)); i++ {
		c := &calls[i]
		w.object(func() {
			w.field("toolUse").object(func() {
				w.field("toolUseId")
				f.callID(w, c)
				w.field("name").raw(f.x.Raw(c.name))
				w.field("input")
				f.argumentsOf(w, c, false)
			})
		})
	}
}

// converseResult writes the result of a tool, which may show an image or a document but
// has no block for a sound, with one marker behind it for those inside of it
// (https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ToolResultContentBlock.html).
func (f *form) converseResult(w *writer, t *turn, documents *int) {
	marker := jsonval.Pos(0)
	w.object(func() {
		w.field("toolResult").object(func() {
			w.field("toolUseId")
			f.callID(w, &f.calls[t.call])
			w.field("content").array(func() {
				pieces := f.piecesOf(t)
				for i := 0; f.more(w, i, len(pieces)); i++ {
					c := pieces[i]
					if c.marker != 0 {
						marker = c.marker
					}
					switch c.kind {
					case pieceText:
						if f.void(c.value) {
							continue
						}
					case pieceFile:
						*documents++
					case pieceAudio, pieceClip:
						f.cannot(c.at)
					default:
					}
					w.object(func() { f.conversePiece(w, c, *documents) })
				}
			})
		})
	})
	f.cachePoint(w, marker)
}

// converseImage writes an image, whose data has to be in the body.
func (f *form) converseImage(w *writer, c piece) {
	m, inline := f.image(c)
	typ := imageType("image/png image/jpeg image/gif image/webp", m.typ)
	if !inline {
		f.refuse(c.value, "is no data URL, and dialect bedrock takes no other")
	} else if typ == "" {
		f.refuse(c.value, "is an image of a format that dialect bedrock does not take")
	}
	w.field("image").object(func() {
		w.field("format").string(strings.TrimPrefix(typ, "image/"))
		w.field("source").object(func() { w.field("bytes").base64(m.data) })
	})
}

// converseDocument writes the document with the number n. Its name is a
// neutral one, since the model reads it and could take it for an instruction
// (https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_DocumentBlock.html).
func (f *form) converseDocument(w *writer, c piece, n int) {
	m := f.file(c)
	format := documentFormat(m.typ)
	if format == "" {
		f.refuse(c.value, "is a document of a format that dialect bedrock does not take")
	}
	w.field("document").object(func() {
		w.field("format").string(format)
		w.field("name").text(func() {
			var number [20]byte
			put(w, "document-")
			put(w, strconv.AppendInt(number[:0], int64(n), 10))
		})
		w.field("source").object(func() { w.field("bytes").base64(m.data) })
	})
}

// documentFormat returns what Converse calls a document of the media type typ,
// and "" for one that it does not take.
func documentFormat(typ []byte) string {
	switch string(typ) {
	case "application/pdf":
		return "pdf"
	case "text/csv":
		return "csv"
	case "application/msword":
		return "doc"
	case "application/vnd.openxmlformats-officedocument.wordprocessingml.document":
		return "docx"
	case "application/vnd.ms-excel":
		return "xls"
	case "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":
		return "xlsx"
	case "text/html":
		return "html"
	case "text/plain":
		return "txt"
	case "text/markdown":
		return "md"
	default:
		return ""
	}
}

// converseTools writes the tools and the choice among them. Converse has no
// choice of none, and wants the definition of the tools beside every call and
// result in the conversation.
func (f *form) converseTools(w *writer) {
	used := len(f.calls) > 0
	if len(f.tools) == 0 || f.choice == choiceNone {
		switch {
		case !used:
		case f.choice == choiceNone:
			f.missing(f.choiceField(), "is none in a conversation with tool calls, which has no counterpart in dialect bedrock")
		default:
			f.missing("tools", "is missing in a conversation with tool calls, which has no counterpart in dialect bedrock")
		}
		return
	}
	w.field("toolConfig").object(func() {
		w.field("tools").array(func() {
			for i := 0; f.more(w, i, len(f.tools)); i++ {
				d := &f.tools[i]
				if !f.mayCall(d) {
					continue
				}
				w.object(func() {
					w.field("toolSpec").object(func() {
						w.field("name").raw(f.x.Raw(d.name))
						if !f.blank(d.description) {
							w.field("description").raw(f.x.Raw(d.description))
						}
						w.field("inputSchema").object(func() {
							w.field("json")
							f.schema(w, d.parameters)
						})
						if d.strict {
							w.field("strict").bool(true)
						}
					})
				})
			}
		})
		switch f.choice {
		case choiceRequired:
			w.field("toolChoice").object(func() { w.field("any").object(func() {}) })
		case choiceNamed:
			w.field("toolChoice").object(func() {
				w.field("tool").object(func() { w.field("name").raw(f.x.Raw(f.chosen)) })
			})
		case choiceAuto, choiceNone:
		}
	})
}

// converseFormat writes the schema that the answer has to follow, which
// Converse takes as a string.
func (f *form) converseFormat(w *writer) {
	a := &f.answer
	if a.schema == 0 {
		return
	}
	w.field("textFormat").object(func() {
		w.field("type").string("json_schema")
		w.field("structure").object(func() {
			w.field("jsonSchema").object(func() {
				w.field("schema").inner(f.x.Raw(a.schema))
				w.field("name").raw(f.x.Raw(a.name))
				if a.description != 0 {
					w.field("description").raw(f.x.Raw(a.description))
				}
			})
		})
	})
}
