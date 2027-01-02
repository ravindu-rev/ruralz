// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"cmp"
	"math"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// geminiRequest writes the body of generateContent, which its stream takes as
// well
// (https://ai.google.dev/api/generate-content,
// https://aistudio.google.com/docs/openai).
func (f *form) geminiRequest(w *writer) {
	// A step of the conversation belongs to the turn at hand from the last
	// message of the user on.
	last := jsonval.Pos(0)
	for i := range f.turns {
		if t := &f.turns[i]; t.role == RoleUser && f.speaks(t) {
			last = t.at
		}
	}
	w.object(func() {
		w.someObject("systemInstruction", func() {
			w.someArray("parts", func() {
				f.instructions(w, func(c piece) {
					w.object(func() { w.field("text").raw(f.x.Raw(c.value)) })
				})
			})
		})
		w.field("contents").array(func() {
			f.speeches(w, true, func(role Role, from, to int) {
				turns, name := f.turns[from:to], "user"
				current := turns[0].at > last
				switch role {
				case RoleAssistant:
					name = "model"
				case RoleTool:
					inCallOrder(turns)
				default:
				}
				w.object(func() {
					w.field("role").string(name)
					w.field("parts").array(func() { f.geminiParts(w, turns, current) })
				})
			})
		})
		f.geminiTools(w)
		w.someObject("generationConfig", func() { f.geminiSettings(w) })
	})
}

// inCallOrder puts the results of tools that follow each other into the order of
// their calls, as Gemini wants them. What is said between them, which does not
// belong to the conversation, keeps its own order.
func inCallOrder(turns []turn) {
	slices.SortFunc(turns, func(a, b turn) int {
		return cmp.Or(cmp.Compare(a.call, b.call), cmp.Compare(a.at, b.at))
	})
}

// geminiParts writes the parts of one content, which the turns have.
func (f *form) geminiParts(w *writer, turns []turn, current bool) {
	called := false
	for i := 0; f.more(w, i, len(turns)); i++ {
		t := &turns[i]
		switch t.role {
		case RoleSystem:
			continue
		case RoleTool:
			f.geminiResult(w, t)
			continue
		default:
		}
		pieces := f.piecesOf(t)
		for i := 0; f.more(w, i, len(pieces)); i++ {
			f.geminiPiece(w, pieces[i])
		}
		calls := f.callsOf(t)
		for i := 0; f.more(w, i, len(calls)); i++ {
			c := &calls[i]
			w.object(func() {
				w.field("functionCall").object(func() {
					f.geminiCallID(w, c)
					w.field("name").raw(f.x.Raw(c.name))
					w.field("args")
					f.argumentsOf(w, c, false)
				})
				switch {
				case c.signature != 0:
					w.field("thoughtSignature")
					f.signed(w, c.signature)
				case !called && current && f.signs():
					w.field("thoughtSignature").string(noSignature)
				}
			})
			called = true
		}
	}
}

// geminiPiece writes the part that the piece c is, if it is any.
func (f *form) geminiPiece(w *writer, c piece) {
	switch {
	case c.kind.silent(), c.kind == pieceText && f.void(c.value):
	case c.kind == pieceThought:
		// The signature of a part that has nothing else.
		w.object(func() {
			w.field("text").string("")
			w.field("thoughtSignature")
			f.signed(w, c.value)
		})
	case c.kind == pieceText:
		w.object(func() {
			w.field("text").raw(f.x.Raw(c.value))
			if c.note != 0 {
				w.field("thoughtSignature")
				f.signed(w, c.note)
			}
		})
	default:
		w.object(func() { f.geminiMedia(w, c) })
	}
}

// noSignature stands in for the thought signature of a call that another
// model has made. From Gemini 3 on the first call of every step in the turn at
// hand has to have one
// (https://aistudio.google.com/docs/thought-signatures).
const noSignature = "skip_thought_signature_validator"

// signs reports whether the model checks thought signatures. Only the names of
// models before Gemini 3 are sure to say what they are.
func (f *form) signs() bool {
	return !strings.HasPrefix(f.target, "gemini-1.") && !strings.HasPrefix(f.target, "gemini-2.")
}

// geminiCallID writes the ID of the call c, unless the Node has made it for a
// client that needs one.
func (f *form) geminiCallID(w *writer, c *toolCall) {
	if c.id != 0 && !f.starts(c.id, madeCallID) {
		w.field("id")
		f.callID(w, c)
	}
}

// madeCallID starts the ID that a tool call of Gemini gets from the Node when
// it has none of its own.
const madeCallID = "call_" + madeID

// geminiResult writes the result of a tool, whose text is the output member
// of an object, with what it shows beside that, which models take from Gemini 3 on
// (https://ai.google.dev/api/caching#FunctionResponse,
// https://aistudio.google.com/docs/function-calling#multimodal).
func (f *form) geminiResult(w *writer, t *turn) {
	c, pieces := &f.calls[t.call], f.piecesOf(t)
	w.object(func() {
		w.field("functionResponse").object(func() {
			f.geminiCallID(w, c)
			w.field("name").raw(f.x.Raw(c.name))
			w.field("response").object(func() {
				w.field("output").text(func() {
					for i := 0; f.more(w, i, len(pieces)); i++ {
						if c := pieces[i]; c.kind == pieceText {
							put(w, f.inside(c.value))
						}
					}
				})
			})
			w.someArray("parts", func() {
				for i := 0; f.more(w, i, len(pieces)); i++ {
					c := pieces[i]
					if c.kind == pieceText {
						continue
					}
					if !f.signs() {
						f.refuse(c.at, "is no text, and a model of dialect gemini before Gemini 3 takes no other result of a function")
					}
					w.object(func() { f.geminiMedia(w, c) })
				}
			})
		})
	})
}

// geminiSounds are the formats of sounds that Gemini takes
// (https://aistudio.google.com/docs/audio#supported-formats).
const geminiSounds = "wav mp3 aiff aac ogg flac"

// geminiMedia writes the member of a part that is no text. Gemini takes the
// data in the body, or gets an image or a file from the web itself
// (https://aistudio.google.com/docs/file-input-methods). A URL of the Files API
// names what is stored with the account of the provider, and the façade reads
// none of that for a client.
func (f *form) geminiMedia(w *writer, c piece) {
	var m media
	sound := ""
	switch c.kind {
	case pieceAudio, pieceClip:
		sound, m.data = f.sound(c, geminiSounds)
	case pieceImage:
		var inline bool
		if m, inline = f.image(c); !inline {
			f.geminiLink(w, c.value, imageTypeOf(f.inside(c.value)))
			return
		}
	case pieceLink:
		f.link(c)
		f.geminiLink(w, c.value, fileTypeOf(f.inside(c.value)))
		return
	default:
		m = f.file(c)
	}
	w.field("inlineData").object(func() {
		w.field("mimeType").text(func() {
			if sound != "" {
				put(w, "audio/")
				put(w, sound)
			} else {
				put(w, m.typ)
			}
		})
		w.field("data").base64(m.data)
	})
}

// geminiLink writes the URL at p of an image or a file on the web, whose media type is
// typ, or "" where the URL does not say it.
func (f *form) geminiLink(w *writer, p jsonval.Pos, typ string) {
	link := f.inside(p)
	if f.scheme(p) != "https" {
		f.refuse(p, "is no URL of https, and dialect gemini takes no other")
	} else if !openWeb(link, geminiHost) {
		f.refuse(p, "names no host of the open web")
	}
	w.field("fileData").object(func() {
		if typ != "" {
			w.field("mimeType").string(typ)
		}
		w.field("fileUri").raw(f.x.Raw(p))
	})
}

// imageTypeOf returns the media type that the extension in the path of the URL
// raw, the text of a JSON string, stands for, and "" for one that Gemini gets no
// image of.
func imageTypeOf(raw []byte) string {
	switch extensionOf(raw, "bmp jpg jpeg png webp") {
	case "bmp":
		return "image/bmp"
	case "jpg", "jpeg":
		return "image/jpeg"
	case "png":
		return "image/png"
	case "webp":
		return "image/webp"
	default:
		return ""
	}
}

// fileTypeOf does the same for a file, which may be an image too
// (https://aistudio.google.com/docs/file-input-methods#supported-content-types).
func fileTypeOf(raw []byte) string {
	switch extensionOf(raw, "pdf txt html htm css xml csv rtf js json") {
	case "pdf":
		return "application/pdf"
	case "txt":
		return "text/plain"
	case "html", "htm":
		return "text/html"
	case "css":
		return "text/css"
	case "xml":
		return "text/xml"
	case "csv":
		return "text/csv"
	case "rtf":
		return "text/rtf"
	case "js":
		return "text/javascript"
	case "json":
		return "application/json"
	default:
		return imageTypeOf(raw)
	}
}

// extensionOf returns the extension in the path of the URL raw, the text of a JSON
// string, where it is one of known in any case, and "" for any other.
func extensionOf(raw []byte, known string) string {
	var ext [16]byte
	// n is the length of what follows the last dot in the last element of the
	// path, which begins with the third slash, and more than ext has room for
	// where there is none.
	const none = len(ext) + 1
	slashes, n := 0, none
	u := jsonval.Unescaper{Raw: raw}
	for piece := u.Next(); piece != nil; piece = u.Next() {
		end := bytes.IndexAny(piece, "?#")
		if end >= 0 {
			piece = piece[:end]
		}
		for _, c := range piece {
			switch {
			case c == '/':
				slashes, n = slashes+1, none
			case c == '.' && slashes >= 3:
				n = 0
			case n < len(ext):
				ext[n] = c //nolint:gosec // G602: the case has n below the length of ext.
				n++
			default:
				n = none
			}
		}
		if end >= 0 {
			break
		}
	}
	if n == none {
		return ""
	}
	return pickFold(known, bytes.TrimRight(ext[:n], " \t\r\n"))
}

// geminiTools writes the functions and the choice among them
// (https://aistudio.google.com/docs/function-calling).
func (f *form) geminiTools(w *writer) {
	if len(f.tools) == 0 {
		return
	}
	mode := "AUTO"
	switch f.choice {
	case choiceNone:
		mode = "NONE"
	case choiceRequired, choiceNamed:
		mode = "ANY"
	case choiceAuto:
		if f.limited {
			mode = "VALIDATED"
		}
	}
	w.field("tools").array(func() {
		w.object(func() {
			w.field("functionDeclarations").array(func() {
				for i := 0; f.more(w, i, len(f.tools)); i++ {
					d := &f.tools[i]
					if d.strict && f.choice == choiceAuto {
						// The arguments follow the schema in no other mode where
						// the model has the choice.
						mode = "VALIDATED"
					}
					w.object(func() {
						w.field("name").raw(f.x.Raw(d.name))
						if !f.blank(d.description) {
							w.field("description").raw(f.x.Raw(d.description))
						}
						if d.parameters != 0 {
							w.field("parametersJsonSchema")
							f.schema(w, d.parameters)
						}
					})
				}
			})
		})
	})
	if mode == "AUTO" {
		return
	}
	w.field("toolConfig").object(func() {
		w.field("functionCallingConfig").object(func() {
			w.field("mode").string(mode)
			switch {
			case f.choice == choiceNamed:
				w.field("allowedFunctionNames").array(func() { w.raw(f.x.Raw(f.chosen)) })
			case f.limited && f.choice != choiceNone:
				w.field("allowedFunctionNames").array(func() {
					for i := 0; f.more(w, i, len(f.tools)); i++ {
						if d := &f.tools[i]; f.mayCall(d) {
							w.raw(f.x.Raw(d.name))
						}
					}
				})
			}
		})
	})
}

// geminiSettings writes the members of the generationConfig
// (https://ai.google.dev/api/generate-content#generationconfig).
func (f *form) geminiSettings(w *writer) {
	if f.limit != nil {
		w.field("maxOutputTokens").int(min(*f.limit, math.MaxInt32))
	}
	f.sampling(w, "topP")
	if f.presence != 0 {
		w.field("presencePenalty").raw(f.x.Raw(f.presence))
	}
	if f.frequency != 0 {
		w.field("frequencyPenalty").raw(f.x.Raw(f.frequency))
	}
	if f.seed != nil {
		w.field("seed").int(*f.seed)
	}
	w.someArray("stopSequences", func() { f.stopSequences(w) })
	if f.logprobs {
		w.field("responseLogprobs").bool(true)
		if f.topLogprobs != nil {
			w.field("logprobs").int(*f.topLogprobs)
		}
	}
	if f.answer.kind != "" {
		w.field("responseMimeType").string("application/json")
		if f.answer.schema != 0 {
			w.field("responseJsonSchema")
			f.described(w)
		}
	}
	f.geminiThinking(w)
}

// geminiThinking writes how much the model thinks, as Google itself maps
// reasoning_effort (https://aistudio.google.com/docs/openai), and whether the answer
// shows a summary of it, which a model that does not think has none of
// (https://aistudio.google.com/docs/thinking).
func (f *form) geminiThinking(w *writer) {
	w.someObject("thinkingConfig", func() {
		f.geminiEffort(w)
		if f.summary != 0 && !f.x.Is(f.effort, "none") {
			w.field("includeThoughts").bool(true)
		}
	})
}

// geminiEffort writes the effort as a level, and for the models before Gemini 3 as a
// number of tokens.
func (f *form) geminiEffort(w *writer) {
	word := f.word(f.effort)
	if len(word) == 0 {
		return
	}
	effort := pick("none minimal low medium high xhigh", word)
	if f.signs() {
		if effort == "" || effort == "none" {
			f.cannot(f.effort)
		}
		w.field("thinkingLevel").string(effort)
		return
	}
	budget := int64(0)
	switch effort {
	case "none":
	case "minimal", "low":
		budget = 1024
	case "medium":
		budget = 8192
	case "high":
		budget = 24576
	default:
		f.cannot(f.effort)
	}
	w.field("thinkingBudget").int(budget)
}
