// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"iter"
	"math"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// translateEmbeddings writes the body of an embeddings request for the
// operation to.
func (r *Request) translateEmbeddings(to Endpoint, a Attempt, c *Call) error {
	if err := embeds(to.Dialect); err != nil {
		return err
	}
	f, err := newForm(r, to, a)
	if err != nil {
		return err
	}
	e := f.embeddings()
	if f.err != nil {
		return f.err
	}
	return e.call(to, a, c)
}

// embeds returns the refusal of a dialect that has no embeddings, and nil for
// any other one.
func embeds(d v1alpha1.AIDialect) error {
	if d == v1alpha1.AIDialectAnthropic || d == v1alpha1.AIDialectBedrock {
		return refuse("path", "asks for embeddings, which dialect "+string(d)+" does not have")
	}
	return nil
}

// embeddings is an embeddings request in the terms that the dialects share.
type embeddings struct {
	// texts are what the Node itself wants the vectors of. For a client it is
	// the input of its body, a string or an array of them, which f reads at the
	// position input.
	texts []string
	f     *form
	input jsonval.Pos
	// dimensions is the length of a vector, or 0 for that of the model.
	dimensions int64
	base64     bool
	// whole asks a provider that would embed no more than the start of a text which
	// is too long for its model to refuse it instead, as the others do.
	whole bool
}

// embedText is one text to embed: a string, or a JSON string of a body.
type embedText struct {
	s   string
	raw []byte
}

// write writes the text.
func (t embedText) write(w *writer) {
	if t.raw != nil {
		w.raw(t.raw)
	} else {
		w.string(t.s)
	}
}

// all yields the texts.
func (e *embeddings) all() iter.Seq[embedText] {
	return func(yield func(embedText) bool) {
		for _, s := range e.texts {
			if !yield(embedText{s: s}) {
				return
			}
		}
		switch {
		case e.f == nil:
		case e.f.x.Kind(e.input) == jsonval.KindString:
			yield(embedText{raw: e.f.x.Raw(e.input)})
		default:
			for _, s := range e.f.elements(e.input) {
				if !yield(embedText{raw: e.f.x.Raw(s)}) {
					return
				}
			}
		}
	}
}

// together writes all texts as one value.
func (e *embeddings) together(w *writer) {
	if e.f != nil {
		w.raw(e.f.x.Raw(e.input))
		return
	}
	w.array(func() {
		for t := range e.all() {
			if t.write(w); w.err != nil {
				return
			}
		}
	})
}

// maxEmbeddingTexts is the number of texts that OpenAI takes in one request
// (https://github.com/openai/openai-python/blob/main/src/openai/types/embedding_create_params.py).
// It bounds what a dialect says beside each of them.
const maxEmbeddingTexts = 2048

// The reasons to refuse a request for embeddings, whoever asks for them.
const (
	manyTexts    = "has more texts than OpenAI takes in one request"
	noDimensions = "is no number of dimensions"
)

// embeddings reads the body of an embeddings request.
func (f *form) embeddings() embeddings {
	e := embeddings{f: f}
	for k, v := range f.members(0) {
		if !f.present(v) {
			continue
		}
		switch string(f.word(k)) {
		case "model", "user":
			// The Attempt names the model, and the user of the client is
			// nothing for another provider to know.
		case "input":
			if e.input = v; f.x.Kind(v) == jsonval.KindString {
				break
			}
			if f.array(v) {
				for i, s := range f.elements(v) {
					if i == maxEmbeddingTexts {
						f.refuse(v, manyTexts)
					} else if f.x.Kind(s) != jsonval.KindString {
						// Token IDs are those of the tokenizer of one provider.
						f.cannot(s)
					}
				}
			}
		case "dimensions":
			var ok bool
			if e.dimensions, ok = f.integer(v, false); ok && (e.dimensions < 1 || e.dimensions > math.MaxInt32) {
				f.refuse(v, noDimensions)
			}
		case "encoding_format":
			if e.base64 = f.x.Is(v, "base64"); !e.base64 && !f.x.Is(v, "float") {
				f.refuse(v, "is no format that OpenAI defines")
			}
		default:
			f.cannot(k)
		}
	}
	if e.input == 0 {
		f.missing("input", "is missing")
	}
	return e
}

// call makes c the call that asks for the embeddings at to, an operation of the
// dialect
// (https://docs.mistral.ai/openapi.yaml,
// https://docs.ollama.com/api/openai-compatibility, and for whole texts
// https://docs.ollama.com/api/embed,
// https://ai.google.dev/api/embeddings#v1beta.models.embedContent, and for
// several texts https://ai.google.dev/api/embeddings#v1beta.models.batchEmbedContents).
func (e *embeddings) call(to Endpoint, a Attempt, c *Call) (err error) {
	write := func(w *writer) {
		w.object(func() {
			w.field("model").string(a.Model)
			e.together(w.field("input"))
			if e.base64 {
				w.field("encoding_format").string("base64")
			}
			if e.dimensions != 0 {
				w.field("dimensions").int(e.dimensions)
			}
		})
	}
	switch to.Dialect {
	case v1alpha1.AIDialectOllama:
		if e.whole {
			// Its surface in the format of OpenAI cuts a text without a word.
			to.API = APIOllama
			write = func(w *writer) {
				w.object(func() {
					w.field("model").string(a.Model)
					e.together(w.field("input"))
					w.field("truncate").bool(false)
					if e.dimensions != 0 {
						w.field("dimensions").int(e.dimensions)
					}
				})
			}
		}
	case v1alpha1.AIDialectGemini:
		// The answer for one text says what that has used, and the one for a batch
		// says nothing of it.
		to.batch = !e.single()
		model := geminiModels + a.Model
		write = func(w *writer) { e.contents(w, model, to.batch) }
	case v1alpha1.AIDialectMistral:
		// It does not say how it writes a vector in base64, so the Node asks
		// for numbers and does that itself.
		write = func(w *writer) {
			w.object(func() {
				w.field("model").string(a.Model)
				e.together(w.field("input"))
				w.field("encoding_format").string("float")
				if e.dimensions != 0 {
					w.field("output_dimension").int(e.dimensions)
				}
			})
		}
	default:
	}
	c.Path, c.Format.API, c.Format.base64 = to.Path(a.Model), to.API, e.base64
	if c.Body, err = written(nil, a.MaxBody, write); err != nil {
		return err
	}
	for range e.all() {
		c.Format.texts++
	}
	return nil
}

// single reports whether there is one text.
func (e *embeddings) single() bool {
	n := 0
	for range e.all() {
		if n++; n > 1 {
			break
		}
	}
	return n == 1
}

// contents writes the body of embedContent, a request with one text and the resource
// that the model is, and in a batch that of batchEmbedContents, which has such a
// request for every text.
func (e *embeddings) contents(w *writer, model string, batch bool) {
	each := func() {
		for t := range e.all() {
			w.object(func() {
				w.field("model").string(model)
				w.field("content").object(func() {
					w.field("parts").array(func() {
						w.object(func() { t.write(w.field("text")) })
					})
				})
				dimensions := func() {
					if e.dimensions != 0 {
						w.field("outputDimensionality").int(e.dimensions)
					}
				}
				if !e.whole {
					dimensions()
					return
				}
				w.field("embedContentConfig").object(func() {
					w.field("autoTruncate").bool(false)
					dimensions()
				})
			})
			if w.err != nil {
				return
			}
		}
	}
	if !batch {
		each()
		return
	}
	w.object(func() { w.field("requests").array(each) })
}

// EmbeddingsCall returns the call that asks the provider of a for the vectors
// of texts, each of so many dimensions, or as many as the model has where that
// is 0. Format.Vectors reads the answer. A text that is longer than the model reads
// has none: the provider answers with a failure, of the class FailureContextWindow
// where it says why, since the vector of the start of a text would be that of any
// other text which starts so. The error is a Refusal for a dialect
// without embeddings, for more than 2,048 texts and for a number of dimensions
// that is none, and a SizeError as that of Request.Call is. Beside the body,
// which takes its own length at once, a call takes a few KiB.
func EmbeddingsCall(a Attempt, texts []string, dimensions int64) (*Call, error) {
	if err := embeds(a.Provider.Dialect); err != nil {
		return nil, err
	}
	switch {
	case len(texts) > maxEmbeddingTexts:
		return nil, refuse("input", manyTexts)
	case dimensions < 0 || dimensions > math.MaxInt32:
		return nil, refuse("dimensions", noDimensions)
	}
	to := translated(Endpoint{Dialect: a.Provider.Dialect, Operation: OpEmbed})
	c := &Call{
		Method: to.Method(), Header: translatedHeader(to, http.Header{}, nil),
		Format: Format{Dialect: to.Dialect, API: to.API, Operation: to.Operation, model: a.Model},
	}
	e := embeddings{texts: texts, dimensions: dimensions, whole: true}
	if err := e.call(to, a, c); err != nil {
		return nil, err
	}
	return c, nil
}
