// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"iter"
	"math"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The answer to a request for embeddings can hold millions of numbers. It is
// read token by token, without an index of them, so nothing but what comes out
// of it takes memory.

// vector is one vector in the answer to a request for embeddings.
type vector struct {
	// index is the position of its text in the request.
	index int
	// raw is the array of its numbers.
	raw []byte
}

// vectors yields the vectors in body, an answer to OpEmbed in the format f, and
// at the end the error of one that is not what the API documents, or that has not
// one vector for each text of the request, at a position of its own
// (https://github.com/openai/openai-python/blob/main/src/openai/types/embedding.py,
// https://docs.mistral.ai/openapi.yaml,
// https://ai.google.dev/api/embeddings#v1beta.BatchEmbedContentsResponse,
// https://docs.ollama.com/api/embed).
func (f Format) vectors(body []byte) iter.Seq2[vector, error] {
	return func(yield func(vector, error) bool) {
		r := vectorReader{Scanner: jsonval.NewScanner(body, jsonval.ScanOptions{
			MaxDepth: jsonval.MaxDepthLimit, AllowDuplicateNames: true,
		})}
		list, single := "embeddings", ""
		switch f.API {
		case APIChat:
			list = "data"
		case APIGemini:
			single = "embedding"
		default:
		}
		n := 0
		var seen [(maxEmbeddingTexts + 63) / 64]uint64
		next := func(v jsonval.Token) bool {
			got := r.vector(v, n, f.API == APIChat)
			if n++; r.err == nil && got.index >= f.texts {
				r.fail("an embedding of no text")
			}
			if r.err != nil {
				return true
			}
			word, bit := got.index/64, uint64(1)<<(got.index%64)
			if seen[word]&bit != 0 {
				r.fail("two embeddings of one text")
				return true
			}
			seen[word] |= bit
			return yield(got, nil)
		}
		if r.token().Kind != jsonval.KindObjectStart {
			r.fail("no JSON object")
		}
		for k := r.token(); k.Kind == jsonval.KindName; k = r.token() {
			switch v := r.token(); {
			case v.Kind == jsonval.KindArrayStart && r.is(k, list):
				for e := r.token(); r.err == nil && e.Kind != jsonval.KindArrayEnd; e = r.token() {
					if !next(e) {
						return
					}
				}
			case v.Kind == jsonval.KindObjectStart && r.is(k, single):
				if !next(v) {
					return
				}
			default:
				r.value(v)
			}
		}
		if _, err := r.Next(); r.err == nil && !errors.Is(err, io.EOF) {
			r.fail("something behind the document")
		}
		if n != f.texts {
			r.fail("a text without an embedding")
		}
		if r.err != nil {
			yield(vector{}, r.err)
		}
	}
}

// vectorReader reads the tokens of an answer to OpEmbed. Its first failure sticks
// in err.
type vectorReader struct {
	*jsonval.Scanner
	err error
}

func (r *vectorReader) fail(what string) {
	if r.err == nil {
		r.err = fmt.Errorf("%w: %s", ErrMalformed, what)
	}
}

// token returns the next token, and the zero one after a failure.
func (r *vectorReader) token() jsonval.Token {
	if r.err != nil {
		return jsonval.Token{}
	}
	t, err := r.Next()
	if err != nil {
		r.err = fmt.Errorf("%w: %w", ErrMalformed, err)
	}
	return t
}

// is reports whether k is the member name name, which is "" for none.
func (r *vectorReader) is(k jsonval.Token, name string) bool {
	return name != "" && jsonval.TextIs(inside(r.Bytes(k)), name)
}

// value reads the value that starts with t to its end, and returns its text.
func (r *vectorReader) value(t jsonval.Token) []byte {
	if t.Kind == jsonval.KindObjectStart || t.Kind == jsonval.KindArrayStart {
		for open := r.Depth(); r.err == nil && r.Depth() >= open; {
			r.token()
		}
		t.End = r.Offset()
	}
	return r.Bytes(t)
}

// vector reads the vector that starts with t, the entry i of its list: an array
// of numbers, or an object that has one. Its text is the one at the same place,
// unless it is numbered: then the object has to say which one.
func (r *vectorReader) vector(t jsonval.Token, i int, numbered bool) vector {
	out := vector{index: i}
	said := !numbered
	if t.Kind == jsonval.KindObjectStart {
		for k := r.token(); k.Kind == jsonval.KindName; k = r.token() {
			raw := r.value(r.token())
			switch {
			case r.err != nil:
			case r.is(k, "embedding"), r.is(k, "values"):
				out.raw = raw
			case numbered && r.is(k, "index"):
				n, ok := jsonval.Integer(raw)
				if !ok || n < 0 || n >= maxEmbeddingTexts {
					r.fail("an embedding with no position")
				}
				out.index, said = int(n), true
			}
		}
	} else {
		out.raw = r.value(t)
	}
	switch {
	case r.err != nil:
		// What there is of the value ends anywhere.
	case i >= maxEmbeddingTexts:
		r.fail("more embeddings than texts")
	case !said:
		r.fail("an embedding that does not say of which text")
	case blank(out.raw) || out.raw[0] != '[' || len(bytes.Trim(inside(out.raw), "0123456789+-.eE, \t\r\n")) > 0:
		r.fail("an embedding that is no list of numbers")
	}
	return out
}

// numbers yields the numbers of v, and false in the place of the first one that
// a float32 has no room for.
func (v vector) numbers() iter.Seq2[float32, bool] {
	return func(yield func(float32, bool) bool) {
		rest, more := inside(v.raw), true
		for more {
			var lit []byte
			lit, rest, more = bytes.Cut(rest, []byte(","))
			d, ok := jsonval.Double(bytes.TrimSpace(lit))
			n := float32(d)
			ok = ok && !math.IsInf(float64(n), 0)
			if !yield(n, ok) || !ok {
				return
			}
		}
	}
}

// errNumber is the error of a number that a float32 has no room for.
func errNumber() error { return fmt.Errorf("%w: a number out of range", ErrMalformed) }

// base64 writes v as a string of base64, as OpenAI does: of the bytes of its
// numbers, each a float32 with the low byte first
// (https://github.com/openai/openai-python/blob/main/src/openai/resources/embeddings.py).
func (v vector) base64(w *writer) {
	// Three numbers are 12 bytes, which are 16 characters.
	var raw [12]byte
	var text [16]byte
	w.text(func() {
		n := 0
		for x, ok := range v.numbers() {
			if !ok && w.err == nil {
				w.err = errNumber()
			}
			if w.err != nil {
				return
			}
			binary.LittleEndian.PutUint32(raw[n:], math.Float32bits(x))
			if n += 4; n == len(raw) {
				base64.StdEncoding.Encode(text[:], raw[:])
				put(w, text[:])
				n = 0
			}
		}
		base64.StdEncoding.Encode(text[:], raw[:n])
		put(w, text[:base64.StdEncoding.EncodedLen(n)])
	})
}

// Vectors returns the vectors in body, the answer to an EmbeddingsCall in the
// format f, that of the Call, in the order of the texts. Beside them it takes a few
// KiB: they are at most twice as long as body and 48 KiB. The error matches
// ErrMalformed, for an answer that is not what the API documents, that has not one
// vector for each text of the call, or with a number that a float32 has no room
// for.
func (f Format) Vectors(body []byte) ([][]float32, error) {
	size := 0
	for v, err := range f.vectors(body) {
		if err != nil {
			return nil, err
		}
		size += bytes.Count(v.raw, []byte(",")) + 1
	}
	out, all := make([][]float32, f.texts), make([]float32, 0, size)
	for v := range f.vectors(body) { //nolint:errcheck // the loop above has read all of body without an error.
		from := len(all)
		for x, ok := range v.numbers() {
			if !ok {
				return nil, errNumber()
			}
			all = append(all, x)
		}
		out[v.index] = all[from:len(all):len(all)]
	}
	return out, nil
}

// embeddings translates the answer to a request for embeddings. What the
// dialects openai and ollama answer is that of OpenAI already, and what mistral
// does too, but for a client that wants base64.
func (t *Translator) embeddings(frame []byte, b *budget) ([]*Event, error) {
	f := t.in.format
	s := NewScanner(f, AnswerOptions{MaxCost: t.o.MaxCost})
	_, err := s.FeedWith(frame, b.memory)
	if err == nil {
		err = s.CloseWith(b.memory)
	}
	if t.in.Outcome = s.Outcome; err != nil {
		return nil, err
	}
	e := documentEvent(frame)
	switch {
	case s.Failure != nil:
		e.Hidden, e.Failure = true, s.Failure
	case f.Dialect == v1alpha1.AIDialectGemini, f.Dialect == v1alpha1.AIDialectMistral && f.base64:
		doc, err := t.written(b, func(w *writer) { t.vectors(w, frame) })
		if err != nil {
			return nil, err
		}
		e = documentEvent(doc)
	}
	return []*Event{e}, nil
}

// vectors writes the vectors in body as OpenAI does
// (https://github.com/openai/openai-python/blob/main/src/openai/types/create_embedding_response.py).
func (t *Translator) vectors(w *writer, body []byte) {
	f := t.in.format
	w.object(func() {
		w.field("object").string("list")
		w.field("data").array(func() {
			for v, err := range f.vectors(body) {
				if err != nil && w.err == nil {
					w.err = err
				}
				if w.err != nil {
					return
				}
				w.object(func() {
					w.field("object").string("embedding")
					w.field("index").int(int64(v.index))
					if w.field("embedding"); f.base64 {
						v.base64(w)
					} else {
						w.condense(v.raw)
					}
				})
			}
		})
		w.field("model").string(f.model)
		if u, state := t.in.Usage(); state != UsageNone {
			w.field("usage").object(func() {
				w.field("prompt_tokens").int(u.AllInput())
				w.field("total_tokens").int(u.Tokens())
			})
		}
	})
}
