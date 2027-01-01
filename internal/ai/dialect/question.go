// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"hash"
	"io"
	"iter"
	"net/http"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Question is a request to a model as the Semantic Cache compares it: what the
// user says last by its meaning, and everything else that the answer depends on to
// the letter (docs/architecture/06-ai-llm-gateway.md "Semantic Cache"). Two
// requests ask for the same where Rest is equal and Text means the same.
type Question struct {
	// Text is the text of the last turn of the user, each part of it on lines of
	// its own. Something in it is no space.
	Text string
	// Rest is the digest of the rest of the request: of its dialect and API, the
	// versions and the betas of that which its header fields name, and the whole body
	// but for what has no part in the answer. White space around the values and the way
	// in which strings are escaped do not count, and the order of the members does.
	//
	// What the body says of the model, of the stream and of the cap on the output
	// is left out, since the caller has each from the AIModel, the Format and C,
	// and so are the markers and the keys of the Prompt Cache and the labels under
	// which a provider keeps its records.
	Rest [sha256.Size]byte
}

// Bypass is why a request has no Question.
type Bypass string

// The reasons of a Bypass.
const (
	// BypassUninspected is input whose content the text does not tell: media,
	// parts by reference and server tools
	// (docs/architecture/06-ai-llm-gateway.md "Uninspected input").
	BypassUninspected Bypass = "uninspected input"
	// BypassToolResult is what a tool has answered, which is as good as the moment
	// in which it did.
	BypassToolResult Bypass = "a tool result"
	// BypassNoText is a request in which the user says nothing.
	BypassNoText Bypass = "no text of the user" //nolint:gosec // G101: a reason, no credential.
	// BypassTooLong is a text over the limit of the caller.
	BypassTooLong Bypass = "a text over the embedding limit"
	// BypassOffGrid is a parameter with a value between those that the cache keeps
	// answers apart for.
	BypassOffGrid Bypass = "a parameter off the grid" //nolint:gosec // G101: a reason, no credential.
)

// Error returns the reason in a sentence.
func (b Bypass) Error() string {
	return "dialect: the request has no question to compare: " + string(b)
}

// questionFields say how the digest of a question takes the members of a body.
type questionFields struct {
	// idle have no part in the answer: whether it comes as a stream, which the
	// Format says, and what is between the client and the account of the provider.
	idle string
	// input hold what the model reads. Any number may stand there.
	input string
}

// questionFields returns those of the API of the request
// (docs/architecture/06-ai-llm-gateway.md "Partitions of the Semantic Cache"). The
// user of the client that a request names, in user, safety_identifier or
// metadata.user_id, is not idle: whatever one of them has said is nothing to another.
// In Responses nothing but the stream is, since that answer repeats the fields of its
// request.
func (r *Request) questionFields() questionFields {
	switch r.API {
	case APIChat:
		return questionFields{
			idle:  "stream stream_options metadata prompt_cache_key prompt_cache_retention prompt_cache_options",
			input: "messages",
		}
	case APIResponses:
		return questionFields{idle: "stream stream_options", input: "input"}
	case APIMessages:
		return questionFields{idle: "stream", input: "messages system"}
	case APIGemini:
		return questionFields{idle: "labels", input: "contents systemInstruction system_instruction"}
	case APIConverse:
		return questionFields{idle: "requestMetadata", input: "messages system promptVariables"}
	case APIOllama:
		return questionFields{idle: "stream keep_alive", input: "messages"}
	case APIInvoke:
		return questionFields{input: "messages system"}
	default:
		return questionFields{}
	}
}

// treatment is what the digest of a question makes of a stretch of the body.
type treatment uint8

const (
	// stretchOut is a member or an element without a part in the answer, or the value
	// of such a member, whose name goes with it.
	stretchOut treatment = iota
	// stretchText is a text of the question, of which only the place counts.
	stretchText
	// stretchFree is a schema or the definition of a tool, in which any number may stand.
	stretchFree
)

// stretch is a part of a body with its treatment.
type stretch struct {
	Span
	as treatment
}

// stretchSize is the size of a stretch in bytes.
const stretchSize = 24

// Question returns the Question of the request, or a Bypass where it has none. in
// are the header fields of the client, and maxText bounds the length of the text in
// bytes. m reserves what the work takes, which is some 24 bytes for each part of the
// turn, tool and marker beside the text; its error is wrapped in the one returned.
//
// The last turn of the user are its messages after the last one of the model, or
// before the words of the model that the answer goes on from. Of these it is their
// text alone: a document or a search result in them is compared to the letter, as
// the system prompt and the turns before are, since a long text that two requests
// have in common would make any two questions look alike.
func (r *Request) Question(in http.Header, maxText int, m Memory) (*Question, error) {
	if r.Operation != OpGenerate {
		return nil, BypassNoText
	}
	kept := 0
	for i := range r.Parts {
		switch p := &r.Parts[i]; {
		case p.Kind.Class() != "":
			return nil, BypassUninspected
		case p.Kind == KindToolResult:
			return nil, BypassToolResult
		case p.Kind == KindToolDefinition || p.Kind == KindSchema:
			kept++
		}
	}
	if slices.ContainsFunc(r.Tools, func(t Tool) bool { return t.Server }) {
		return nil, BypassUninspected
	}
	texts, size := 0, 0
	for p := range r.lastTurn() {
		// A line break parts it from the next one.
		texts, size = texts+1, size+jsonval.UnescapedLen(r.inside(p.Value))+1
		if size-1 > maxText {
			return nil, BypassTooLong
		}
	}
	if texts == 0 {
		return nil, BypassNoText
	}

	b := budget{memory: m}
	n := texts + kept + len(r.markers) + len(r.capNames) + 2
	if err := b.take(taken(int64(n)*stretchSize) + taken(int64(size)) + digestCost); err != nil {
		return nil, err
	}
	list := make([]stretch, 0, n)
	for p := range r.lastTurn() {
		list = append(list, stretch{p.Value, stretchText})
	}
	for i := range r.Parts {
		if p := &r.Parts[i]; p.Kind == KindToolDefinition || p.Kind == KindSchema {
			list = append(list, stretch{p.Value, stretchFree})
		}
	}
	for _, s := range r.markers {
		list = append(list, stretch{s.Span, stretchOut})
	}
	for _, f := range r.capNames {
		list = append(list, stretch{f.Span, stretchOut})
	}
	for _, s := range []Span{r.model, r.cap.value} {
		if s.End > 0 {
			list = append(list, stretch{s, stretchOut})
		}
	}
	slices.SortFunc(list, func(a, b stretch) int { return cmp.Compare(a.Start, b.Start) })

	q := new(Question)
	if q.Text = r.joined(list, size); strings.TrimSpace(q.Text) == "" {
		return nil, BypassNoText
	}
	if err := r.digest(q, in, list); err != nil {
		return nil, err
	}
	return q, nil
}

// lastTurn yields the texts of the last turn of the user, the last one first.
func (r *Request) lastTurn() iter.Seq[*Part] {
	return func(yield func(*Part) bool) {
		begun := false
		for i := range slices.Backward(r.Parts) {
			switch p := &r.Parts[i]; {
			case p.Message < 0 || p.Role == RoleSystem:
				// The instructions of an operator may stand anywhere.
			case p.Role != RoleUser:
				if begun {
					return
				}
			default:
				begun = true
				if p.Kind == KindText && !p.Source && !yield(p) {
					return
				}
			}
		}
	}
}

// joined returns the texts of a question in the order of the body, which take size
// bytes with a line break behind each.
func (r *Request) joined(list []stretch, size int) string {
	var text strings.Builder
	text.Grow(size)
	for _, s := range list {
		if s.as != stretchText {
			continue
		}
		if text.Len() > 0 {
			text.WriteByte('\n')
		}
		u := jsonval.Unescaper{Raw: r.inside(s.Span)}
		for piece := u.Next(); piece != nil; piece = u.Next() {
			text.Write(piece)
		}
	}
	return text.String()
}

const (
	// digestBuffer is how much of a request goes into the digest at once.
	digestBuffer = 4 << 10
	// digestCost is what a digest takes beside that.
	digestCost = digestBuffer + 2<<10
)

// questionForm names the form in which a digest takes a request. Another form has
// another name, so its digests are never those of this one.
const questionForm = "ruralz question 1"

// digester writes the tokens of a body into a hash, each in a way that no other
// ones share.
type digester struct {
	to  hash.Hash
	buf []byte
}

// digested writes p into d.
func digested[T ~string | ~[]byte](d *digester, p T) {
	for len(p) > 0 {
		if len(d.buf) == cap(d.buf) {
			_, _ = d.to.Write(d.buf)
			d.buf = d.buf[:0]
		}
		n := min(len(p), cap(d.buf)-len(d.buf))
		d.buf, p = append(d.buf, p[:n]...), p[n:]
	}
}

// open writes the kind of a value and the length of what follows of it.
func (d *digester) open(kind byte, n int) {
	var head [9]byte
	head[0] = kind
	binary.BigEndian.PutUint64(head[1:], uint64(n)) //nolint:gosec // a length is never below zero
	digested(d, head[:])
}

// text writes s.
func (d *digester) text(s string) {
	d.open('t', len(s))
	digested(d, s)
}

// token writes the token t of body as what it reads as.
func (d *digester) token(body []byte, t jsonval.Token) {
	raw := body[t.Offset:t.End]
	switch t.Kind {
	case jsonval.KindString, jsonval.KindName:
		raw = raw[1 : len(raw)-1]
		d.open(byte(t.Kind), jsonval.UnescapedLen(raw))
		u := jsonval.Unescaper{Raw: raw}
		for piece := u.Next(); piece != nil; piece = u.Next() {
			digested(d, piece)
		}
	case jsonval.KindNumber:
		raw = shortNumber(raw)
		d.open(byte(t.Kind), len(raw))
		digested(d, raw)
	default:
		d.open(byte(t.Kind), 0)
	}
}

// digest writes Rest. list are the stretches of the body with a treatment of their
// own, in their order.
func (r *Request) digest(q *Question, in http.Header, list []stretch) error {
	d := &digester{to: sha256.New(), buf: make([]byte, 0, digestBuffer)}
	d.text(questionForm)
	d.text(string(r.Dialect))
	d.text(r.API.String())
	d.text(r.version)
	for _, name := range r.questionHeader() {
		for v := range fieldValues(in, name) {
			d.text(v)
		}
		d.open('.', 0)
	}

	fields := r.questionFields()
	s := jsonval.NewScanner(r.Body, jsonval.ScanOptions{AllowDuplicateNames: true})
	var (
		idle, input bool          // what the member of the body at hand is
		out, free   int           // the ends of what is left out and of what may hold any number
		name        jsonval.Token // a member name whose value is next
		short       [maxWord]byte
	)
	for {
		t, err := s.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		place := false
		for len(list) > 0 && list[0].Start <= t.Offset {
			switch list[0].as {
			case stretchOut:
				out = max(out, list[0].End)
			case stretchFree:
				free = max(free, list[0].End)
			case stretchText:
				place = true
			}
			list = list[1:]
		}
		switch {
		case s.Depth() == 0:
			// The end of the body ends its last member.
			idle = false
		case s.Depth() == 1 && t.Kind == jsonval.KindName:
			word := readWord(r.Body[t.Offset+1:t.End-1], t.Escaped, &short)
			idle, input = has(fields.idle, word), has(fields.input, word)
		}
		switch {
		case idle || t.Offset < out:
			name = jsonval.Token{}
			continue
		case t.Kind == jsonval.KindNumber && !input && t.Offset >= free && !onGrid(r.Body[t.Offset:t.End]):
			return BypassOffGrid
		}
		// A name waits for its value, since both are left out as one.
		if name.Kind == jsonval.KindName {
			d.token(r.Body, name)
			name = jsonval.Token{}
		}
		switch {
		case t.Kind == jsonval.KindName:
			name = t
		case place:
			d.open('q', 0)
		default:
			d.token(r.Body, t)
		}
	}
	_, _ = d.to.Write(d.buf)
	d.to.Sum(q.Rest[:0])
	return nil
}

// questionHeader returns the header fields that the provider of a native request
// answers by (ProviderHeader).
func (r *Request) questionHeader() []string {
	names := []string{"Anthropic-Version", "Anthropic-Beta", "Openai-Beta"}
	switch {
	case r.API == APIInvoke:
		return append(names, invokeSettings()...)
	case r.guardrail.named():
		return append(names, guardrailFields()...)
	default:
		return names
	}
}

// fieldValues yields the values of a header field that takes a list of words.
func fieldValues(in http.Header, name string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for _, line := range in.Values(name) {
			for v := range strings.SplitSeq(line, ",") {
				if v = strings.TrimSpace(v); v != "" && !yield(v) {
					return
				}
			}
		}
	}
}

// onGrid reports whether lit is one of the numbers that the Semantic Cache keeps
// answers apart for: the whole ones and the hundredths
// (docs/architecture/06-ai-llm-gateway.md "Partitions of the Semantic Cache"). A
// parameter with any value at all would make a partition of its own for each request.
func onGrid(lit []byte) bool {
	if bytes.ContainsAny(lit, "eE") {
		return false
	}
	_, fraction, _ := bytes.Cut(shortNumber(lit), []byte("."))
	return len(fraction) <= len("99")
}

// shortNumber returns the number lit without the zeros that end its fraction, which
// some clients write and others do not. One with an exponent stays as it is.
func shortNumber(lit []byte) []byte {
	if !bytes.Contains(lit, []byte(".")) || bytes.ContainsAny(lit, "eE") {
		return lit
	}
	return bytes.TrimSuffix(bytes.TrimRight(lit, "0"), []byte("."))
}
