// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"iter"
	"slices"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Span is a range of bytes of a body, body[Start:End].
type Span struct{ Start, End int }

// Role says who speaks in a message.
type Role uint8

// The roles. Each API's own names map to them: developer is RoleSystem,
// model is RoleAssistant, function is RoleTool.
const (
	// RoleNone is that of a part outside every message, such as the
	// definition of a tool, and of a role the API does not define.
	RoleNone Role = iota
	// RoleSystem instructs the model.
	RoleSystem
	// RoleUser is the model's user.
	RoleUser
	// RoleAssistant is the model itself.
	RoleAssistant
	// RoleTool carries the results of tools in a message of its own.
	RoleTool
)

// String returns the role as the telemetry conventions name it.
func (r Role) String() string {
	switch r {
	case RoleSystem:
		return "system"
	case RoleUser:
		return "user"
	case RoleAssistant:
		return "assistant"
	case RoleTool:
		return "tool"
	default:
		return ""
	}
}

// Kind says what a part of a request or an answer is.
type Kind uint8

// The kinds. A part of one of the first eight is inline text: its Texts
// hold all of it.
const (
	// KindText is text of a message, of the system prompt or of the input
	// of an embedding.
	KindText Kind = iota + 1
	// KindReasoning is reasoning of the model that the API shows as text.
	KindReasoning
	// KindRefusal is the text with which a model declines.
	KindRefusal
	// KindToolCall is a call of a tool by the model, with its arguments.
	KindToolCall
	// KindToolResult is what a tool answered.
	KindToolResult
	// KindToolDefinition describes a function tool to the model.
	KindToolDefinition
	// KindSchema describes the form the answer has to have.
	KindSchema
	// KindOther is any other text: the name of a participant or of a file, a
	// label, a stop sequence, and every field that the API did not have when
	// this release was built. A detector reads it like any text, and it
	// counts as input.
	KindOther
	// KindTokens is input of an embedding that the client sent as token IDs.
	// The Node knows its size, in Part.Tokens, and not its text.
	KindTokens
	// KindMedia is an image, a sound or a document in the body itself.
	KindMedia
	// KindReference is input the body only names, or a part of a type the
	// API did not have when this release was built.
	KindReference
)

// String returns the kind in a word or two.
func (k Kind) String() string {
	switch k {
	case KindText:
		return "text"
	case KindReasoning:
		return "reasoning"
	case KindRefusal:
		return "refusal"
	case KindToolCall:
		return "tool call"
	case KindToolResult:
		return "tool result"
	case KindToolDefinition:
		return "tool definition"
	case KindSchema:
		return "schema"
	case KindOther:
		return "other text"
	case KindTokens:
		return "tokens"
	case KindMedia:
		return "media"
	case KindReference:
		return "reference"
	default:
		return "unknown"
	}
}

// Class returns the class of uninspected input the kind belongs to, as
// ai.guardrail names it in config.allow, and "" for inline text
// (docs/architecture/06-ai-llm-gateway.md "Uninspected input"). The third
// class, server tools, is that of Request.ServerTools.
func (k Kind) Class() string {
	switch k {
	case KindMedia:
		return ClassInlineMedia
	case KindReference, KindTokens:
		return ClassByReference
	default:
		return ""
	}
}

// Part is one piece of the input or the output of a model.
type Part struct {
	Kind Kind
	// Role is the role of the message the part belongs to.
	Role Role
	// Repeat marks text that the same stream has given before, as the
	// events of Responses that end an item do. A count of the output leaves
	// it out; a guardrail has to read it like any other.
	Repeat bool
	// Source marks text that a message holds for the model to read and that its
	// author has not said: a document or a search result, with its title.
	Source bool
	// Echo marks what an answer gives back of its own request, as Responses
	// does with the instructions and the tools. The client wrote it and no
	// model, so a rule about output does not apply to it.
	Echo bool
	// partial marks a call that has its arguments as the partialArgs of Vertex AI.
	partial bool
	// modality is that of media whose Type does not tell it.
	modality modality
	// Message is the position of its message in a request, or of its choice
	// in an answer, and -1 for a part outside them: the system prompt where
	// the API keeps it apart, a tool definition, a schema.
	Message int
	// Block is the position of the part in its message or choice, or among
	// the parts outside them. A text of a stream has the same one in each of
	// its events, and Event.Run says what else its pieces have in common.
	Block int
	// Type is what the API calls the part, such as input_image, and for a
	// part of KindOther the name of its field. For a part of an unknown type
	// it is all there is to show.
	Type string
	// ID and Name are those of a tool call or a tool result, where the API
	// gives them: strings of the body, with their quotes, empty if absent.
	ID, Name Span
	// Value is the JSON value that the part is: the string with its text or
	// its data, or a value of any other kind. It is empty where there is
	// none, as for a tool that answered nothing.
	Value Span
	// Tokens is the size of a part of KindTokens.
	Tokens int64

	// signature is the thought signature that Gemini gives with a call and
	// wants back with it.
	signature Span
}

// Form says how the body writes a text.
type Form uint8

// The forms.
const (
	// FormString is a JSON string.
	FormString Form = iota
	// FormJSON is a JSON string that holds a JSON text of its own, as the
	// arguments of an OpenAI tool call do.
	FormJSON
	// FormName is a member name inside a JSON value a tool takes or gives.
	FormName
	// FormNumber is a number inside such a value.
	FormNumber
	// FormPartial is a JSON string that holds a piece of the JSON text that
	// the arguments of a tool call make over many events.
	FormPartial
)

// Text is one string, member name or number of a body that a model reads or
// wrote.
type Text struct {
	// Span is its place in the body, quotes included.
	Span
	// Part is the position in Parts of the part it belongs to.
	Part int32
	Form Form
	// Escaped reports a string with escape sequences, whose value is not
	// simply the bytes between its quotes.
	Escaped bool

	// strand says which text the string is a piece of, where its part does not.
	strand strand
}

// Content is the parts of one JSON body: of a request, of a whole answer or
// of one event of a stream.
type Content struct {
	// Body is the JSON text itself. Nothing may change it while the Content
	// is in use.
	Body []byte
	// Parts are in the order of the messages and of what each holds. The
	// fields of one part come in the order the API documents them.
	Parts []Part
	// Texts are all inline text of Parts, in their order. No byte of the
	// body is in two of them.
	Texts []Text

	// logprobs are the lists of log probabilities, which repeat texts token
	// by token.
	logprobs []Span
	// starts say where each text of FormPartial starts, in the order of Texts.
	starts []partialStart
	// args are the texts that are strings of partialArgs, in the order of Texts.
	args []argPiece
	// links are the texts of which some go on in others, in the order of Texts: those of
	// a request, and of an answer that is one JSON document.
	links []textLink
}

// textLink says where a text goes on that the body has in several strings.
type textLink struct {
	// text is the position of the string in Texts, and next that of the one behind it,
	// or -1.
	text, next int
	// later says that a string of the text is in front of it.
	later bool
}

// argPiece is a string of partialArgs, in which Vertex AI gives the arguments of a
// tool call: a piece of the string that stands at one place of the arguments.
type argPiece struct {
	// text is its position in Texts, and run the string that it is a piece of.
	text int
	run  Run
	// path is the position in Texts of its jsonPath, and -1 where it has none.
	path int
	// loose says that the path says no place. Such a piece ends no string.
	loose bool
	// more says that another piece of the string is promised.
	more bool
	// later says that a piece of the string is in front of it in the body, and again
	// that this one has the same path. next is the position in Content.args of the
	// piece behind it, or 0.
	later, again bool
	next         int
}

// arg returns the piece that the text at the position i of Texts is, and nil for
// any other text.
func (c *Content) arg(i int) *argPiece {
	at, ok := slices.BinarySearchFunc(c.args, i, func(p argPiece, i int) int { return p.text - i })
	if !ok {
		return nil
	}
	return &c.args[at]
}

// Next returns the position in Texts of the text that goes on where the one at the
// position i ends, and -1 where that is all of it that the body has. first is false for
// a text that goes on from another one there.
//
// A body has one text in several strings where Vertex AI has given a string of the
// arguments of a call so. So has a request with texts of one kind side by side in the
// parts of a message (row), and an answer that is one JSON document wherever a stream
// would give them as the pieces of one Run (answer.link). The events of a stream have
// their Run for that.
func (c *Content) Next(i int) (next int, first bool) {
	if at, ok := slices.BinarySearchFunc(c.links, i, func(l textLink, i int) int { return l.text - i }); ok {
		return c.links[at].next, !c.links[at].later
	}
	p := c.arg(i)
	switch {
	case p == nil:
		return -1, true
	case p.next == 0:
		return -1, !p.later
	default:
		return c.args[p.next].text, !p.later
	}
}

// Place returns the string of partialArgs beside which the text at the position i of
// Texts stands, as its jsonPath, and ok is false for any other text. Each piece of a
// string has one. again reports that the piece in front of this one (Next) has the same.
func (c *Content) Place(i int) (of Run, again, ok bool) {
	at, _ := slices.BinarySearchFunc(c.args, i, func(p argPiece, i int) int { return p.text - i })
	// An entry has one piece, in front of its place or behind it.
	for _, p := range c.args[max(at-1, 0):min(at+1, len(c.args))] {
		if p.path == i {
			return p.run, p.again, true
		}
	}
	return Run{}, false, false
}

// partialStart is where the text at the position text of Texts starts in the
// JSON text that it is a piece of.
type partialStart struct {
	text  int
	state jsonState
}

// The sizes of what the lists of a Content, of a Request, of an editor and of a
// redaction hold, in bytes.
const (
	partSize         = 112
	textSize         = 24
	spanSize         = 16
	partialStartSize = 32
	stringSize       = 16
	argPieceSize     = 88
	textLinkSize     = 24
	toolSize         = 40
	storedIDSize     = 40
	itemSize         = 88
	slotSize         = 24
	capFieldSize     = 56
	betaSize         = 40
	editSize         = 40
	replacementSize  = 40
	rangeSize        = 40
	sliceSize        = 24
)

// Raw returns the bytes of s.
func (c *Content) Raw(s Span) []byte { return c.Body[s.Start:s.End] }

// inside returns the text between the quotes of the string at s.
func (c *Content) inside(s Span) []byte { return c.Body[s.Start+1 : s.End-1] }

// Field returns the path of the value at s, such as
// messages[2].content[0].source.file_id, for the refusal or the event that
// names it. It reads the body up to s, so a caller asks for the one value it
// reports and not for each.
func (c *Content) Field(s Span) string { return jsonval.PathAt(c.Body, s.Start) }

// String returns the value of the JSON string at s, or "" for an empty s.
func (c *Content) String(s Span) string {
	raw := c.Raw(s)
	if len(raw) < 2 || raw[0] != '"' {
		return string(raw)
	}
	return jsonval.Unescaped(raw[1 : len(raw)-1])
}

// TextBytes returns what t reads as. Text without escapes is returned
// without a copy, so the result is read-only; any other is written to buf, or
// to a new buffer of its own size where buf has no room for it.
func (c *Content) TextBytes(buf []byte, t Text) []byte {
	raw := c.unquoted(t)
	if !t.Escaped {
		return raw
	}
	if n := jsonval.UnescapedLen(raw); n > cap(buf) {
		buf = make([]byte, 0, n)
	}
	return jsonval.AppendUnescaped(buf[:0], raw)
}

// TextLen returns the length of what TextBytes returns for t.
func (c *Content) TextLen(t Text) int {
	raw := c.unquoted(t)
	if !t.Escaped {
		return len(raw)
	}
	return jsonval.UnescapedLen(raw)
}

// unquoted returns t as the body has it, without the quotes of a string.
func (c *Content) unquoted(t Text) []byte {
	if t.Form == FormNumber {
		return c.Raw(t.Span)
	}
	return c.inside(t.Span)
}

// pieceBytes bounds one piece of an escaped text that Pieces unescapes.
const pieceBytes = 4 << 10

// Pieces yields everything a model reads in the parts of c, for a count of
// its tokens: the names of tools, the text of strings, and tool arguments,
// tool results, definitions and schemas that are JSON values as they are
// written. The pieces of one text follow each other without a gap, and end
// marks the last of them, so a counter ends a token there. A piece aliases
// the body or a buffer that the next one overwrites; no more than 4 KiB are
// copied at a time, however long a text is.
func (c *Content) Pieces() iter.Seq2[[]byte, bool] {
	return c.pieces(isInline, false, nil)
}

// Size returns how many bytes Pieces yields at most, and any of the Forms: as many as its
// texts take in the body, where an escape sequence is longer than what it stands for.
func (c *Content) Size() int64 {
	size, texts := 0, c.Texts
	for i := range c.Parts {
		p, n := &c.Parts[i], 0
		for n < len(texts) && int(texts[n].Part) == i {
			n++
		}
		switch {
		case p.Repeat || !isInline(p.Kind):
		case p.Kind == KindOther:
			for _, t := range texts[:n] {
				size += t.End - t.Start
			}
		default:
			size += p.Name.End - p.Name.Start + p.Value.End - p.Value.Start
		}
		texts = texts[n:]
	}
	return int64(size)
}

// isInline reports whether the Texts of a part of the kind hold all of it.
func isInline(k Kind) bool { return k.Class() == "" }

// pieces yields those of the parts whose kind keep takes. With more the
// strings that are the values of parts go on in another body, so nothing
// marks their end. Of partialArgs, which name the place of each piece anew, it
// yields the values alone then. With w a value that is no string comes as that
// writes it.
func (c *Content) pieces(keep func(Kind) bool, more bool, w *compactor) iter.Seq2[[]byte, bool] {
	return func(yield func(piece []byte, end bool) bool) {
		var buf []byte
		text := func(s Span, more bool) bool {
			raw := c.Raw(s)
			if len(raw) == 0 {
				return true
			}
			if raw[0] != '"' {
				if w != nil {
					return w.write(raw, yield)
				}
				return yield(raw, true)
			}
			raw = raw[1 : len(raw)-1]
			for {
				// The bytes before the next escape need no copy. Every byte
				// looked at here is part of this piece, so none is looked at
				// twice.
				n := bytes.IndexByte(raw, '\\')
				if n < 0 {
					return yield(raw, !more)
				}
				piece := raw[:n]
				if n < pieceBytes {
					if n = min(len(raw), pieceBytes); n < len(raw) {
						n = cutRaw(raw, n)
					}
					buf = jsonval.AppendUnescaped(buf[:0], raw[:n])
					piece = buf
				}
				raw = raw[n:]
				if !yield(piece, len(raw) == 0 && !more) {
					return false
				}
				if len(raw) == 0 {
					return true
				}
			}
		}
		next := 0
		for i := range c.Parts {
			first := next
			for next < len(c.Texts) && int(c.Texts[next].Part) == i {
				next++
			}
			p := &c.Parts[i]
			switch {
			case p.Repeat || !keep(p.Kind):
			case p.partial && more:
				if !text(p.Name, false) {
					return
				}
				for at := first; at < next; at++ {
					t := &c.Texts[at]
					arg := c.arg(at)
					if arg == nil && t.Form != FormNumber {
						continue
					}
					if !text(t.Span, arg != nil && arg.more) {
						return
					}
				}
			case p.Kind == KindOther:
				// Its value may hold parts of their own, so its texts count.
				for _, t := range c.Texts[first:next] {
					if !text(t.Span, false) {
						return
					}
				}
			case !text(p.Name, false) || !text(p.Value, more):
				return
			}
		}
	}
}

// cutRaw returns the largest cut of the string text raw at or before n that
// splits no escape sequence, surrogate pair or UTF-8 sequence.
func cutRaw(raw []byte, n int) int {
	at := 0
	for at < n {
		size := unitLen(raw[at:])
		if at+size > n {
			break
		}
		at += size
	}
	return at
}

// unitLen returns the length of the first character or escape sequence of
// the string text raw, a surrogate pair counting as one.
func unitLen(raw []byte) int {
	if raw[0] != '\\' {
		if raw[0] < utf8.RuneSelf {
			return 1
		}
		_, n := utf8.DecodeRune(raw)
		return n
	}
	if raw[1] != 'u' {
		return 2
	}
	// A high surrogate, D800 to DBFF, takes the escape after it.
	if c := raw[2] | 0x20; c == 'd' && (raw[3] >= '8' && raw[3] <= '9' || raw[3]|0x20 == 'a' || raw[3]|0x20 == 'b') {
		return 12
	}
	return 6
}
