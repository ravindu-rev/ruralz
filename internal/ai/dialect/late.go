// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"errors"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect/eventstream"
)

// errRun reports a run that does not end with the event it is asked of.
var errRun = errors.New("dialect: the run does not end with this event")

// Late returns an event with more text of the run r, which e.Ends yields, for
// the client to get right in front of e: a piece of the run in the form in which
// the API gives one, after which nothing of the run follows. It is what a Policy
// that has held back the end of a run gives it out in where e has no piece of the
// run (docs/architecture/06-ai-llm-gateway.md "Pattern and deny-list detectors").
//
// The text is the only one of the event, and may be a piece of the JSON text that
// the arguments of a tool call are. A string of partialArgs has one in front of it
// where Paths yields one for r: that jsonPath. An event of Responses gets the
// sequence_number of e, since the numbers of the events around it are the provider's.
//
// maxCost bounds the memory that this takes: twice the length of the text and of
// the path as JSON strings, and less than 8 KiB beside them. A chunk of InvokeModel
// takes five times that length. The error is that of a text which is no UTF-8 or needs
// more.
func (e *Event) Late(r Run, text []byte, maxCost int64) (*Event, error) {
	return e.LateWith(r, text, maxCost, nil)
}

// LateWith is Late, which has m reserve what it takes: of that the new event holds its
// Cost.
func (e *Event) LateWith(r Run, text []byte, maxCost int64, m Memory) (*Event, error) {
	i := slices.IndexFunc(e.ending, func(o openRun) bool { return o.run == r })
	if i < 0 {
		return nil, errRun
	}
	l := lateEvent{e: e, run: r, place: e.ending[i].path, address: e.ending[i].address, text: text}
	b := &budget{max: maxCost, memory: m}
	if err := b.take(taken(eventSize) + taken(partSize) + taken(2*textSize) + taken(max(partialStartSize, argPieceSize))); err != nil {
		return nil, err
	}
	frame, err := b.written(l.frame)
	if err != nil {
		return nil, err
	}
	if l.at.End == 0 {
		return nil, errForeign(e.api)
	}
	if e.framed.framing == FramingEvents {
		if frame, err = e.api.message("contentBlockDelta", frame, b); err != nil {
			return nil, err
		}
	}
	f, err := e.api.openFrame(e.framed.framing, frame, b)
	if err != nil {
		return nil, err
	}
	// place returns where in the payload stands what the frame has at s.
	place := func(s Span) Span {
		if e.framed.framing == FramingEvents {
			return s
		}
		return Span{s.Start - f.pieces[0].Start, s.End - f.pieces[0].Start}
	}
	textAt := func(s Span, form Form) Text {
		return Text{Span: s, Form: form, Escaped: slices.Contains(f.payload[s.Start:s.End], '\\')}
	}
	at := place(l.at)
	part := Part{Kind: r.Kind, Role: RoleAssistant, Message: r.Message, Block: r.Block, Type: r.Type, Value: at}
	late := &Event{framed: f, api: e.api, delta: true, Commits: true, Content: Content{Body: f.payload}}
	switch {
	case r.JSON:
		late.Texts = []Text{textAt(at, FormPartial)}
		// Where in the JSON text the piece starts knows an Arguments that has got
		// all before it. A Redact of the event does not, and takes the piece for
		// plain text, so that nothing of a match stays.
		late.starts = []partialStart{{0, jsonState{at: jsonPlain}}}
	case l.call():
		part.Value, part.partial = place(l.args), true
		if l.place != "" {
			late.Texts = []Text{textAt(place(l.path), FormString)}
		}
		late.args = []argPiece{{text: len(late.Texts), run: r, path: len(late.Texts) - 1, loose: r.Place == ""}}
		late.Texts = append(late.Texts, textAt(at, FormString))
	default:
		late.Texts = []Text{textAt(at, FormString)}
		if r.Kind == KindToolResult {
			part.Type, _, _ = strings.Cut(r.Type, ".")
			late.Texts[0].strand = strandOf(r.Type)
		}
	}
	late.Parts = []Part{part}
	late.cost = taken(partSize) + taken(int64(cap(late.Texts))*textSize) + f.cost() +
		taken(int64(len(late.starts))*partialStartSize) + taken(int64(len(late.args))*argPieceSize)
	return late, nil
}

// lateHeaders is more than the headers and the frame of a message take.
const lateHeaders = 256

// eventMessage returns the message of an AWS event stream that has the event
// name with a JSON payload.
func eventMessage(name string, payload []byte) ([]byte, error) {
	m := eventstream.Message{Payload: payload}
	for _, h := range [][2]string{
		{eventstream.HeaderEventType, name},
		{eventstream.HeaderContentType, "application/json"},
		{eventstream.HeaderMessageType, "event"},
	} {
		block, err := eventstream.AppendHeader(m.HeaderBlock, h[0], h[1])
		if err != nil {
			return nil, err
		}
		m.HeaderBlock = block
	}
	return eventstream.Append(nil, m)
}

// lateEvent writes an event with one piece of a run, whose jsonPath place is.
type lateEvent struct {
	e       *Event
	run     Run
	place   string
	address []byte
	text    []byte
	// at is where the text has been written, quotes included, path where place has,
	// and args where the partialArgs have.
	at, path, args Span
}

// call reports whether the run is a string of partialArgs.
func (l *lateEvent) call() bool { return l.e.api == APIGemini && l.run.Kind == KindToolCall }

// frame writes the frame, and of an AWS message the payload alone.
func (l *lateEvent) frame(w *writer) {
	switch l.e.framed.framing {
	case FramingSSE:
		switch l.e.api {
		case APIMessages:
			put(w, "event: content_block_delta\n")
		case APIResponses:
			put(w, "event: ")
			put(w, l.name())
			put(w, "\n")
		default:
		}
		put(w, "data: ")
		w.object(func() { l.payload(w) })
		put(w, "\n\n")
	case FramingLines:
		w.object(func() { l.payload(w) })
		put(w, "\n")
	case FramingArray:
		put(w, ",")
		w.object(func() { l.payload(w) })
	default:
		w.object(func() { l.payload(w) })
	}
}

// name returns the event of Responses that gives a piece of the run.
func (l *lateEvent) name() string {
	typ, _, _ := strings.Cut(l.run.Type, ".")
	if l.run.Kind != KindToolResult {
		typ = l.run.Type
	}
	return "response." + typ + ".delta"
}

// piece writes the text.
func (l *lateEvent) piece(w *writer) {
	from := len(w.buf)
	w.inner(l.text)
	l.at = Span{from, len(w.buf)}
}

// members writes members that are JSON already, one behind the other.
func members(w *writer, raw []byte) {
	if len(raw) > 0 {
		w.next()
		put(w, raw)
	}
}

// payload writes the members of the payload.
func (l *lateEvent) payload(w *writer) {
	switch l.e.api {
	case APIChat:
		members(w, l.e.head)
		w.field("choices").array(func() {
			w.object(func() {
				w.field("index").int(int64(l.run.Message))
				w.field("delta").object(func() { l.chat(w) })
				w.field("finish_reason").null()
			})
		})
	case APIResponses:
		w.field("type").string(l.name())
		w.field("sequence_number").int(max(l.e.sequence, 0))
		members(w, l.address)
		if w.field("delta"); l.run.Kind != KindToolResult {
			l.piece(w)
		} else {
			_, member, _ := strings.Cut(l.run.Type, ".")
			w.object(func() { l.piece(w.field(member)) })
		}
		if l.run.Kind == KindText && l.run.Type == "output_text" {
			w.field("logprobs").array(func() {})
		}
	case APIMessages, APIInvoke:
		w.field("type").string("content_block_delta")
		w.field("index").int(int64(l.run.Block))
		w.field("delta").object(func() {
			member := l.run.Type
			if l.run.Kind == KindToolCall {
				member = "partial_json"
			}
			w.field("type").string(l.run.Type + "_delta")
			l.piece(w.field(member))
		})
	case APIGemini:
		w.field("candidates").array(func() {
			w.object(func() {
				w.field("content").object(func() {
					w.field("parts").array(func() {
						w.object(func() {
							if l.call() {
								w.field("functionCall").object(func() { l.gemini(w) })
								return
							}
							l.piece(w.field("text"))
							if l.run.Kind == KindReasoning {
								w.field("thought").bool(true)
							}
						})
					})
					w.field("role").string("model")
				})
				w.field("index").int(int64(l.run.Message))
			})
		})
		members(w, l.e.head)
	case APIConverse:
		w.field("contentBlockIndex").int(int64(l.run.Block))
		w.field("delta").object(func() { l.converse(w) })
	case APIOllama:
		members(w, l.e.head)
		w.field("message").object(func() {
			w.field("role").string("assistant")
			if l.run.Kind == KindReasoning {
				w.field("content").string("")
			}
			l.piece(w.field(l.run.Type))
		})
		w.field("done").bool(false)
	default:
		// LateWith says that no text has been written.
	}
}

// gemini writes a part of a call with the string in partialArgs. The call has not
// ended with the part before it, or the run would have, so it goes on.
func (l *lateEvent) gemini(w *writer) {
	w.field("partialArgs")
	from := len(w.buf)
	w.array(func() {
		w.object(func() {
			if l.place != "" {
				w.field("jsonPath")
				at := len(w.buf)
				w.string(l.place)
				l.path = Span{at, len(w.buf)}
			}
			l.piece(w.field("stringValue"))
		})
	})
	l.args = Span{from, len(w.buf)}
	w.field("willContinue").bool(true)
}

// chat writes the delta of a choice.
func (l *lateEvent) chat(w *writer) {
	switch l.run.Type {
	case "transcript":
		w.field("audio").object(func() { l.piece(w.field("transcript")) })
	case "thinking":
		// Mistral gives its reasoning as a part of the content.
		w.field("content").array(func() {
			w.object(func() {
				w.field("type").string("thinking")
				w.field("thinking").array(func() {
					w.object(func() {
						w.field("type").string("text")
						l.piece(w.field("text"))
					})
				})
			})
		})
	case "function_call":
		w.field("function_call").object(func() { l.piece(w.field("arguments")) })
	case "function", "custom":
		w.field("tool_calls").array(func() {
			w.object(func() {
				w.field("index").int(int64(l.run.Block))
				w.field(l.run.Type).object(func() {
					if l.run.Type == "custom" {
						l.piece(w.field("input"))
					} else {
						l.piece(w.field("arguments"))
					}
				})
			})
		})
	default:
		if l.run.Kind == KindText {
			l.piece(w.field("content"))
			return
		}
		// The other fields have the name of what is in them: refusal, reasoning
		// and reasoning_content.
		l.piece(w.field(l.run.Type))
	}
}

// converse writes the delta of a content block.
func (l *lateEvent) converse(w *writer) {
	switch l.run.Kind {
	case KindReasoning:
		w.field("reasoningContent").object(func() { l.piece(w.field("text")) })
	case KindToolCall:
		w.field("toolUse").object(func() { l.piece(w.field("input")) })
	case KindToolResult:
		w.field("toolResult").array(func() { w.object(func() { l.piece(w.field("text")) }) })
	default:
		l.piece(w.field("text"))
	}
}
