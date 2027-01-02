// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"iter"
	"math"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect/eventstream"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Framing says how the body of an answer splits into frames, each of which
// is one event, message or line of the provider and one onChunk call
// (docs/architecture/06-ai-llm-gateway.md "Streaming").
type Framing uint8

// The framings.
const (
	// FramingNone is that of an answer that is one JSON document.
	FramingNone Framing = iota
	// FramingSSE is server-sent events
	// (https://html.spec.whatwg.org/multipage/server-sent-events.html).
	FramingSSE
	// FramingLines is one JSON document per line, as Ollama streams.
	FramingLines
	// FramingArray is one JSON array whose elements arrive one by one, as
	// Gemini streams without alt=sse.
	FramingArray
	// FramingEvents is an AWS event stream.
	FramingEvents
)

// String returns the media type of the framing.
func (f Framing) String() string {
	switch f {
	case FramingNone, FramingArray:
		return "application/json"
	case FramingSSE:
		return "text/event-stream"
	case FramingLines:
		return "application/x-ndjson"
	case FramingEvents:
		return eventstream.ContentType
	default:
		return ""
	}
}

// ErrFrameTooLarge reports a frame longer than its Framer allows, which
// ends the stream with RZ-RT-013
// (docs/architecture/03-data-plane.md "Streaming").
var ErrFrameTooLarge = errors.New("dialect: a frame over its limit")

// ErrMalformed reports bytes of a provider that are not what its API
// documents: a frame, or the JSON in it. The stream has to end, since
// nothing says what the Node missed.
var ErrMalformed = errors.New("dialect: malformed answer")

// Framer splits the body of a streamed answer into its frames. It holds
// the bytes of one incomplete frame and nothing else, and its frames do not
// depend on how the body was cut into the pieces it was fed. The frames
// together, with what Close returns, are the body.
type Framer struct {
	framing Framing
	max     int
	buf     []byte
	err     error

	// text is set once the current line of an SSE frame or of NDJSON has a
	// byte, filled once the frame has a line with one, and cr after a
	// carriage return, whose line feed may be in the next piece.
	text, filled, cr bool

	// The state of a JSON array: the nesting, the nesting between elements,
	// and whether the reader is in a string, or after a backslash in one.
	depth, base     int
	started, quoted bool
	escaped         bool
	need            int64
}

// NewFramer returns a Framer for frames of at most maxFrame bytes, the
// limits.maxChunkBytes of the Gateway. FramingNone makes the whole body one
// frame.
func NewFramer(f Framing, maxFrame int) *Framer { return &Framer{framing: f, max: maxFrame} }

// Feed yields the frames that p completes, in order. A frame aliases p or
// the Framer's own buffer and is valid until the next one. After an error,
// which comes last, the Framer reads no more.
func (f *Framer) Feed(p []byte) iter.Seq2[[]byte, error] {
	return func(yield func([]byte, error) bool) {
		if f.err != nil {
			yield(nil, f.err)
			return
		}
		for len(p) > 0 {
			// n is the number of bytes of p that belong to the frame at hand.
			n, whole, err := f.cut(p)
			if err == nil && len(f.buf)+n > f.max {
				err = tooLong(f.max)
			}
			if err != nil {
				f.err = err
				yield(nil, err)
				return
			}
			if !whole {
				f.buf = append(f.buf, p...)
				return
			}
			frame := p[:n:n]
			if len(f.buf) > 0 {
				frame = append(f.buf, frame...)
				f.buf = frame[:0]
			}
			p = p[n:]
			if cap(f.buf) > keptBytes {
				f.buf = nil
			}
			if !yield(frame, nil) {
				f.err = errFramer
				return
			}
		}
	}
}

// Splitter finds the frames of a streamed answer in the bytes of a caller that
// has a buffer of its own for them, where a Framer keeps an incomplete frame
// itself. The frames are those of a Framer, and it takes no memory.
type Splitter struct {
	f Framer
	// seen is how much of the data it has read and found no end in.
	seen int
}

// NewSplitter returns a Splitter for frames of at most maxFrame bytes.
func NewSplitter(f Framing, maxFrame int) *Splitter {
	return &Splitter{f: Framer{framing: f, max: maxFrame}}
}

// Split returns the length of the first frame of data, and 0 as long as data does
// not hold all of it. Data starts behind the last frame that Split has returned,
// so after a 0 it is the same bytes and more, of which none is read twice. Eof
// reports that nothing follows data: what is left is a frame then, as what
// Framer.Close returns is one.
//
// Least is how long the frame is, where it says that itself before it is there,
// and 0 for any other. The errors are those of a Framer.
func (s *Splitter) Split(data []byte, eof bool) (n, least int, err error) {
	if s.f.err == nil {
		n, least, s.f.err = s.split(data, eof)
	}
	if s.f.err != nil {
		return 0, 0, s.f.err
	}
	return n, least, nil
}

func (s *Splitter) split(data []byte, eof bool) (n, least int, err error) {
	if s.f.framing == FramingEvents {
		if n, least, err = messageLen(data, s.f.max); err == nil && n == 0 && eof && len(data) > 0 {
			err = errInside()
		}
		return n, least, err
	}
	n, whole, err := s.f.cut(data[s.seen:])
	if n += s.seen; err == nil && n > s.f.max {
		err = tooLong(s.f.max)
	}
	if err != nil {
		return 0, 0, err
	}
	if whole || eof {
		s.seen = 0
		return n, 0, nil
	}
	s.seen = n
	return 0, 0, nil
}

// messageLen returns the length of the AWS message that data starts with, as n
// once data has all of it and as least before that.
func messageLen(data []byte, most int) (n, least int, err error) {
	if len(data) < eventstream.PreludeBytes {
		return 0, eventstream.PreludeBytes, nil
	}
	total, err := eventstream.FrameLen(data[:eventstream.PreludeBytes])
	switch {
	case err != nil:
		return 0, 0, fmt.Errorf("%w: %w", ErrMalformed, err)
	case total > int64(most):
		return 0, 0, tooLong(most)
	case int64(len(data)) < total:
		return 0, int(total), nil
	default:
		return int(total), int(total), nil
	}
}

// tooLong returns the error of a frame over limit bytes.
func tooLong(limit int) error { return fmt.Errorf("%w of %d bytes", ErrFrameTooLarge, limit) }

// keptBytes is the largest buffer a Framer or a Reader keeps from one frame
// to the next, so a stream with one long frame does not hold its memory
// until it ends.
const keptBytes = 64 << 10

// errFramer reports a Framer whose caller stopped in the middle of a piece.
var errFramer = errors.New("dialect: the framer was stopped")

// Close returns the bytes after the last frame. The last event of SSE or
// the last line of NDJSON may lack its end and is still one, so a caller
// reads what it gets as a frame. An AWS event stream that ends inside a
// message is an error.
func (f *Framer) Close() ([]byte, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.err = errFramer
	if f.framing == FramingEvents && len(f.buf) > 0 {
		return nil, errInside()
	}
	return f.buf, nil
}

// Frames yields the frames of a body that is all there, in order: those that a
// Framer for frames of any length finds in it, and what its Close returns after
// them. Each aliases the body, of which nothing is copied. An error comes last.
func Frames(framing Framing, body []byte) iter.Seq2[[]byte, error] {
	return func(yield func([]byte, error) bool) {
		f := NewFramer(framing, math.MaxInt)
		for len(body) > 0 {
			n, whole, err := f.cut(body)
			if err == nil && !whole && framing == FramingEvents {
				err = errInside()
			}
			if err != nil {
				yield(nil, err)
				return
			}
			if !yield(body[:n:n], nil) {
				return
			}
			body = body[n:]
		}
	}
}

// errInside returns the error of an AWS event stream that ends inside a message.
func errInside() error { return fmt.Errorf("%w: the stream ends inside a message", ErrMalformed) }

// cut returns how many bytes of p belong to the frame at hand and whether
// they complete it.
func (f *Framer) cut(p []byte) (n int, whole bool, err error) {
	switch f.framing {
	case FramingSSE:
		n, whole = f.cutSSE(p)
	case FramingLines:
		n, whole = f.cutLine(p)
	case FramingArray:
		n, whole = f.cutElement(p)
	case FramingEvents:
		return f.cutMessage(p)
	default:
		n = len(p)
	}
	return n, whole, nil
}

// cutSSE looks for the empty line that ends an event. A line ends with a
// line feed, a carriage return or both. Empty lines before an event belong
// to its frame.
func (f *Framer) cutSSE(p []byte) (int, bool) {
	for i, c := range p {
		if f.cr && c != '\n' {
			// The carriage return before c was a line end of its own.
			f.cr = false
			if f.endLine() {
				return i, true
			}
		}
		switch c {
		case '\r':
			f.cr = true
		case '\n':
			f.cr = false
			if f.endLine() {
				return i + 1, true
			}
		default:
			f.text, f.filled = true, true
		}
	}
	return len(p), false
}

// endLine ends a line and reports whether it ended the frame.
func (f *Framer) endLine() bool {
	end := f.filled && !f.text
	f.text = false
	if end {
		f.filled = false
	}
	return end
}

// cutLine looks for the end of a line that holds anything but space.
func (f *Framer) cutLine(p []byte) (int, bool) {
	for i, c := range p {
		if c == '\n' {
			if f.text {
				f.text = false
				return i + 1, true
			}
		} else if !isSpace(c) {
			f.text = true
		}
	}
	return len(p), false
}

// cutElement looks for the end of an element of the array, which is an
// object, with the punctuation before it. The bracket that ends the array
// is a frame of its own. A body that starts with an object is one element.
func (f *Framer) cutElement(p []byte) (int, bool) {
	for i, c := range p {
		if f.quoted {
			switch {
			case f.escaped:
				f.escaped = false
			case c == '\\':
				f.escaped = true
			case c == '"':
				f.quoted = false
			}
			continue
		}
		switch c {
		case '"':
			f.quoted = true
		case '{', '[':
			if !f.started {
				f.started = true
				if c == '[' {
					f.base = 1
				}
			}
			f.depth++
		case '}', ']':
			f.depth--
			if f.depth <= f.base {
				f.depth = max(f.depth, 0)
				return i + 1, true
			}
		}
	}
	return len(p), false
}

// cutMessage reads the length of a message from its prelude and waits for
// the rest of it.
func (f *Framer) cutMessage(p []byte) (int, bool, error) {
	if f.need == 0 {
		missing := eventstream.PreludeBytes - len(f.buf)
		if len(p) < missing {
			return len(p), false, nil
		}
		_, least, err := messageLen(slices.Concat(f.buf, p[:missing]), f.max)
		if err != nil {
			return 0, false, err
		}
		f.need = int64(least)
	}
	missing := int(f.need) - len(f.buf)
	if len(p) < missing {
		return len(p), false, nil
	}
	f.need = 0
	return missing, true, nil
}

// framed is one frame taken apart: the JSON payload in it and what is
// around that.
type framed struct {
	framing Framing
	frame   []byte
	// pieces are where the payload sits in the frame: one piece, or for an
	// SSE event with several data lines the value of each.
	pieces []Span
	// payload is the pieces joined with line feeds. It aliases the frame
	// when there is one, but for a chunk: that is of InvokeModel, and the payload
	// is what the one piece, which is base64, stands for.
	payload []byte
	// name is the event an SSE frame or an AWS message names, the latter
	// being message.
	name    string
	message eventstream.Message
	// failure marks a frame that says by itself that it reports a failure,
	// whatever the payload is. Where that alone is not the JSON text that
	// holds all of the failure, quote makes one: sentence and quoted say of
	// what.
	failure          bool
	sentence, quoted bool
	chunk            bool
}

// openFrame finds the payload of a frame. A frame without one, such as a
// comment that keeps the connection open, has an empty payload.
func openFrame(framing Framing, frame []byte, b *budget) (framed, error) {
	f := framed{framing: framing, frame: frame}
	switch framing {
	case FramingSSE:
		if err := f.openSSE(b); err != nil {
			return f, err
		}
	case FramingEvents:
		if len(frame) == 0 {
			return f, nil
		}
		if err := b.take(taken(eventstream.Cost(frame))); err != nil {
			return f, err
		}
		m, err := eventstream.Parse(frame)
		if err != nil {
			return f, fmt.Errorf("%w: %w", ErrMalformed, err)
		}
		at := eventstream.PreludeBytes + len(m.HeaderBlock)
		f.message, f.pieces = m, []Span{{at, at + len(m.Payload)}}
		var name []byte
		switch string(m.Text(eventstream.HeaderMessageType)) {
		case "exception":
			f.failure, name = true, m.Text(eventstream.HeaderExceptionType)
		case "error":
			f.failure, name = true, m.Text(eventstream.HeaderErrorCode)
		default:
			name = m.Text(eventstream.HeaderEventType)
		}
		if err := b.take(taken(int64(len(name)))); err != nil {
			return f, err
		}
		f.name = string(name)
	case FramingArray:
		start, end := 0, len(frame)
		for start < end && (isSpace(frame[start]) || frame[start] == ',') {
			start++
		}
		if start < end && frame[start] == '[' {
			start++
		}
		if len(bytes.TrimSpace(frame[start:])) > 0 && bytes.TrimSpace(frame[start:])[0] != ']' {
			f.pieces = []Span{{start, end}}
		}
	default:
		f.pieces = []Span{{0, len(frame)}}
	}
	switch len(f.pieces) {
	case 0:
	case 1:
		f.payload = frame[f.pieces[0].Start:f.pieces[0].End]
		if len(bytes.TrimSpace(f.payload)) == 0 {
			f.payload = nil
		}
	default:
		size := len(f.pieces) - 1
		for _, s := range f.pieces {
			size += s.End - s.Start
		}
		if err := b.take(taken(int64(size))); err != nil {
			return f, err
		}
		f.payload = make([]byte, 0, size)
		for i, s := range f.pieces {
			if i > 0 {
				f.payload = append(f.payload, '\n')
			}
			f.payload = append(f.payload, frame[s.Start:s.End]...)
		}
	}
	return f, nil
}

// cost returns what f holds beside its frame and a payload that is a part of that.
func (f *framed) cost() int64 {
	n := taken(int64(len(f.pieces))*spanSize) + taken(int64(len(f.name)))
	if f.framing == FramingEvents {
		n += taken(eventstream.Cost(f.frame))
	}
	if f.chunk {
		n += taken(int64(cap(f.payload)))
	}
	return n
}

// openSSE reads the fields of an event.
func (f *framed) openSSE(b *budget) error {
	lines, name := 0, Span{}
	for field, value := range sseFields(f.frame) {
		switch field {
		case sseData:
			lines++
		case sseEvent:
			name = value
		}
	}
	if err := b.take(taken(int64(lines)*spanSize) + taken(int64(name.End-name.Start))); err != nil {
		return err
	}
	f.name, f.pieces = string(f.frame[name.Start:name.End]), make([]Span, 0, lines)
	for field, value := range sseFields(f.frame) {
		if field == sseData {
			f.pieces = append(f.pieces, value)
		}
	}
	return nil
}

// The fields of a server-sent event that a Reader reads.
const (
	sseData  = "data"
	sseEvent = "event"
)

// sseFields yields the lines of a server-sent event that have one of these
// fields, with the place of its value.
func sseFields(frame []byte) iter.Seq2[string, Span] {
	return func(yield func(string, Span) bool) {
		// A byte order mark may start the stream.
		at := len(frame) - len(bytes.TrimPrefix(frame, []byte("\ufeff")))
		for at < len(frame) {
			end := at
			for end < len(frame) && frame[end] != '\n' && frame[end] != '\r' {
				end++
			}
			name, value, _ := bytes.Cut(frame[at:end], []byte(":"))
			start := end - len(value)
			if len(value) > 0 && value[0] == ' ' {
				start++
			}
			if field := pick(sseData+" "+sseEvent, name); field != "" && !yield(field, Span{start, end}) {
				return
			}
			at = end + 1
		}
	}
}

// quote makes the payload of a failure a JSON array of all that the frame
// says of it: the sentence that an AWS message has in a header, if there is
// one, and the payload, as a string where valid does not say that it is a JSON
// text of its own.
func (f *framed) quote(valid bool, b *budget) error {
	sentence := f.message.Text(eventstream.HeaderErrorMessage)
	f.sentence, f.quoted = len(sentence) > 0, len(f.payload) > 0 && !valid
	out, err := b.written(func(w *writer) {
		w.array(func() {
			if f.sentence {
				w.text(func() { w.lossy(sentence) })
			}
			if f.quoted {
				w.text(func() { w.lossy(f.payload) })
			} else if len(f.payload) > 0 {
				w.raw(f.payload)
			}
		})
	})
	if err != nil {
		return err
	}
	f.payload = out
	return nil
}

// unquote puts what an edit has made of the text of quote back in its places.
// What it takes goes on the budget b.
func (f *framed) unquote(text []byte, b *budget) (m eventstream.Message, payload []byte, err error) {
	m = f.message
	var x jsonval.Index
	if _, err = openText(&x, text, b); err != nil {
		return m, nil, err
	}
	if err = b.take(x.Cost()); err != nil {
		return m, nil, err
	}
	for i, p := range x.Elements(0) {
		at := x.Token(p)
		switch raw := text[at.Offset:at.End]; {
		case f.sentence && i == 0:
			size := int64(jsonval.UnescapedLen(raw[1 : len(raw)-1]))
			if err = b.take(taken(size) + taken(int64(len(m.HeaderBlock))+size)); err != nil {
				return m, nil, err
			}
			if m, err = m.WithText(eventstream.HeaderErrorMessage, x.Text(p)); err != nil {
				return m, nil, err
			}
		case f.quoted:
			raw = raw[1 : len(raw)-1]
			if payload, err = b.room(jsonval.UnescapedLen(raw)); err != nil {
				return m, nil, err
			}
			payload = jsonval.AppendUnescaped(payload, raw)
		default:
			payload = raw
		}
	}
	return m, payload, nil
}

// around returns how long the frame is at most around a payload of n bytes. A
// line of it may get a colon and a space of its own.
func (f *framed) around(n int) int {
	if f.chunk {
		n = base64.StdEncoding.EncodedLen(n)
	}
	n += len(f.frame) + len(f.pieces)*len(": ")
	for _, s := range f.pieces {
		n -= s.End - s.Start
	}
	return n
}

// rebuild returns the frame around another payload. What it takes goes on the
// budget b.
func (f *framed) rebuild(payload []byte, b *budget) ([]byte, error) {
	m := f.message
	if f.sentence || f.quoted {
		var err error
		if m, payload, err = f.unquote(payload, b); err != nil {
			return nil, err
		}
	}
	if err := b.take(taken(int64(f.around(len(payload)) + len(m.HeaderBlock) - len(f.message.HeaderBlock)))); err != nil {
		return nil, err
	}
	if f.framing == FramingEvents {
		if m.Payload = payload; f.chunk {
			var err error
			if m.Payload, err = f.wrap(payload, b); err != nil {
				return nil, err
			}
		}
		return eventstream.Append(nil, m)
	}
	switch {
	case len(f.pieces) == 0:
		return f.frame, nil
	case f.framing == FramingSSE:
		return f.rebuildSSE(payload), nil
	default:
		s := f.pieces[0]
		return concat(f.frame[:s.Start], payload, f.frame[s.End:]), nil
	}
}

// rebuildSSE is rebuild for a server-sent event. The event keeps its data
// lines: each has its line of the payload, or, where an edit has taken lines
// out or brought new ones, the first one has all of it. The line breaks of a
// JSON text are never inside of a string, so a space does as well.
func (f *framed) rebuildSSE(payload []byte) []byte {
	out := make([]byte, 0, f.around(len(payload)))
	single := bytes.Count(payload, []byte("\n"))+1 != len(f.pieces)
	at := 0
	for _, s := range f.pieces {
		out = append(out, f.frame[at:s.Start]...)
		line := payload
		if single {
			payload = nil
		} else {
			line, payload, _ = bytes.Cut(payload, []byte("\n"))
		}
		if len(line) > 0 {
			// A line of no value may be the name of the field alone, and the
			// first space behind the colon is not a part of the value.
			switch f.frame[s.Start-1] {
			case ' ':
			case ':':
				if line[0] != '\t' && isSpace(line[0]) {
					out = append(out, ' ')
				}
			default:
				out = append(out, ": "...)
			}
		}
		from := len(out)
		out = append(out, line...)
		for i, c := range out[from:] {
			if c == '\r' || c == '\n' {
				out[from+i] = ' '
			}
		}
		at = s.End
	}
	return append(out, f.frame[at:]...)
}
