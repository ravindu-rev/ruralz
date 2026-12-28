// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"iter"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Draft is an operation that reads a body before that is its request: the one that a
// client has sent to a composition, of which each step makes a request of its own. A
// Token Budget reserves for the steps before any of them has done so
// (docs/architecture/06-ai-llm-gateway.md "Several models in one Route").
type Draft struct {
	endpoint Endpoint
	facade   bool
}

// Drafts returns the operations of dialect d that a request with this escaped path may
// ask for and that have a body: all of them for path "", which nobody knows yet, and none
// for one that is of no such operation. With facade they are those of the
// OpenAI-compatible façade, whose dialect is openai.
func Drafts(d v1alpha1.AIDialect, facade bool, path string) []Draft {
	var out []Draft
	for _, e := range operations(d) {
		if facade && e.API != APIChat {
			continue
		}
		if path != "" {
			to, err := Match(d, http.MethodPost, path)
			if err != nil || to.API != e.API || to.Operation != e.Operation {
				continue
			}
		}
		out = append(out, Draft{endpoint: e, facade: facade})
	}
	return out
}

// operations returns those of dialect d whose requests have a body.
func operations(d v1alpha1.AIDialect) []Endpoint {
	chat := Endpoint{Dialect: d, API: APIChat, Operation: OpGenerate}
	of := func(a API, o Operation) Endpoint { return Endpoint{Dialect: d, API: a, Operation: o} }
	switch d {
	case v1alpha1.AIDialectOpenAI:
		return []Endpoint{chat, of(APIChat, OpEmbed), of(APIResponses, OpGenerate)}
	case v1alpha1.AIDialectMistral:
		return []Endpoint{chat, of(APIChat, OpEmbed)}
	case v1alpha1.AIDialectAnthropic:
		return []Endpoint{of(APIMessages, OpGenerate)}
	case v1alpha1.AIDialectGemini:
		return []Endpoint{of(APIGemini, OpGenerate), of(APIGemini, OpEmbed)}
	case v1alpha1.AIDialectBedrock:
		return []Endpoint{of(APIConverse, OpGenerate)}
	case v1alpha1.AIDialectOllama:
		return []Endpoint{of(APIOllama, OpGenerate), of(APIOllama, OpEmbed)}
	default:
		return nil
	}
}

// Generates reports an operation whose answer is output of a model, which embeddings
// are not.
func (d Draft) Generates() bool { return d.endpoint.Operation == OpGenerate }

// Decode reads body as the surface decoder reads a request to the operation, so of a body
// that the decoder takes it finds the same parts with the same texts. It refuses nothing
// that a transform.request may set right before the step sends the body, such as a model
// that is missing: what the operation cannot read is text beside the content, as a member
// is that it does not know. The path, the query and the header fields are the step's own,
// so nobody asks for them here.
//
// The error is a Refusal of a body that is not strict JSON or no object, or matches
// jsonval.ErrTooLarge for one that needs more memory than maxCost (Options.MaxCost).
func (d Draft) Decode(body []byte, maxCost int64) (*Request, error) {
	reader, err := newDecoder(d.endpoint, d.facade, Input{Body: body}, Options{MaxCost: maxCost})
	if err != nil {
		return nil, err
	}
	reader.draft = true
	return reader.request()
}

// Forms returns what Pieces yields of the body in each form in which a request may have
// it: as the client has written it and, where that is another one, as a transform.request
// writes it, which is what jsonval.Compactor makes of it. Only the values differ that
// count as they are written, such as the definition of a tool.
func (c *Content) Forms() []iter.Seq2[[]byte, bool] {
	forms, w := []iter.Seq2[[]byte, bool]{c.Pieces()}, new(compactor)
	for i := range c.Parts {
		p := &c.Parts[i]
		if isInline(p.Kind) && !p.Repeat && p.Kind != KindOther && !w.wrote(c.Raw(p.Value)) {
			return append(forms, c.pieces(isInline, false, w))
		}
	}
	return forms
}

// Rest returns the size of what is left of the body beside all that counts as input: the
// texts that Pieces yields, media and token IDs. These are the names and the punctuation
// of the API and its settings, the numbers and the literals beside the texts of a member
// that the API does not know, and all of a part by reference.
func (c *Content) Rest() int64 {
	rest, texts := len(c.Body), c.Texts
	var name Span
	for i := range c.Parts {
		p := &c.Parts[i]
		n := 0
		for n < len(texts) && int(texts[n].Part) == i {
			n++
		}
		of := texts[:n]
		texts = texts[n:]
		switch {
		case p.Repeat || p.Kind == KindReference:
		case p.Kind == KindOther:
			for _, t := range of {
				rest -= t.End - t.Start
			}
		case p.Kind == KindTokens && bytes.ContainsAny(c.Raw(p.Value)[1:], `"[{`):
			// No API takes a list of token IDs with anything else in it, which is parts of
			// its own.
		default:
			rest -= p.Value.End - p.Value.Start
			if isInline(p.Kind) && p.Name != name {
				// The parts of one result share the name of its tool.
				name = p.Name
				rest -= name.End - name.Start
			}
		}
	}
	return int64(rest)
}

// compactor writes JSON values as jsonval.Compactor does, without space between their
// tokens and with no escape sequence that a string does not need. It takes a few KiB,
// however long a value is.
type compactor struct {
	s   jsonval.Scanner
	u   jsonval.Unescaper
	buf []byte
	// escape holds what stands for one character.
	escape [len(`\u0000`)]byte
}

// wrote reports whether raw, a value of a body or nothing, reads as the compactor writes
// it: it does so already, or it is a string, which counts as what it stands for.
func (w *compactor) wrote(raw []byte) bool {
	if len(raw) == 0 || raw[0] == '"' {
		return true
	}
	left := raw
	return w.write(raw, func(piece []byte, _ bool) bool {
		same := bytes.HasPrefix(left, piece)
		if same {
			left = left[len(piece):]
		}
		return same
	}) && len(left) == 0
}

// write yields the value raw of a body that was read as strict JSON. The pieces are
// those of one text, of which end marks the last, and alias raw or a buffer that the next
// one overwrites. It returns what yield did last.
func (w *compactor) write(raw []byte, yield func(piece []byte, end bool) bool) bool {
	w.s.Reset(raw, jsonval.ScanOptions{MaxDepth: jsonval.MaxDepthLimit, AllowDuplicateNames: true})
	w.buf = w.buf[:0]
	// due says that a comma comes in front of another value or name.
	for due := false; ; {
		t, err := w.s.Next()
		if err != nil {
			return yield(w.buf, true)
		}
		if due && t.Kind != jsonval.KindObjectEnd && t.Kind != jsonval.KindArrayEnd {
			if !w.room(1, yield) {
				return false
			}
			w.buf = append(w.buf, ',')
		}
		if !w.token(t, yield) || !w.room(1, yield) {
			return false
		}
		if t.Kind == jsonval.KindName {
			w.buf = append(w.buf, ':')
		}
		due = t.Kind != jsonval.KindName && t.Kind != jsonval.KindObjectStart && t.Kind != jsonval.KindArrayStart
	}
}

// token writes one token.
func (w *compactor) token(t jsonval.Token, yield func([]byte, bool) bool) bool {
	raw := w.s.Bytes(t)
	if !t.Escaped {
		return w.put(raw, yield)
	}
	if !w.put(raw[:1], yield) {
		return false
	}
	w.u.Raw = raw[1 : len(raw)-1]
	for piece := w.u.Next(); piece != nil; piece = w.u.Next() {
		if len(piece) == 1 {
			// What an escape sequence stands for may need one again. Nothing else does.
			piece, _ = jsonval.AppendEscaped(w.escape[:0], piece)
		}
		if !w.put(piece, yield) {
			return false
		}
	}
	return w.put(raw[len(raw)-1:], yield)
}

// put writes b.
func (w *compactor) put(b []byte, yield func([]byte, bool) bool) bool {
	if !w.room(len(b), yield) {
		return false
	}
	if len(b) > pieceBytes {
		return yield(b, false)
	}
	w.buf = append(w.buf, b...)
	return true
}

// room yields what the buffer holds where n bytes more would make it longer than
// pieceBytes.
func (w *compactor) room(n int, yield func([]byte, bool) bool) bool {
	if len(w.buf) == 0 || len(w.buf)+n <= pieceBytes {
		return true
	}
	if !yield(w.buf, false) {
		return false
	}
	w.buf = w.buf[:0]
	return true
}
