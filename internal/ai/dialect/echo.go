// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"errors"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// echoRoom is what the first event of a stream has at the most beside the echo of its
// request, unless the name of the model is a long one.
const echoRoom = 1 << 10

// echoed returns what echo writes, as Attempt.body does, for the attempt a.
func (f *form) echoed(a Attempt) ([]byte, error) {
	room := a.MaxEvent - echoRoom
	if a.MaxEvent <= 0 || !f.to.Stream || a.MaxBody > 0 && a.MaxBody <= room {
		return a.body(f.echo)
	}
	a.MaxBody = max(room, 1)
	echo, err := a.body(f.echo)
	var over *SizeError
	if errors.As(err, &over) {
		return nil, refuse("stream", "asks for events that repeat the request, and this one is longer than an event may be")
	}
	return echo, err
}

// echo writes the members of a response that repeat its request, in the place of the
// provider, which knows no such request: what the client has sent, or what is so where
// it has sent nothing. A temperature and the like are null then, since nobody knows what
// the provider takes in their place, and so are the programs that OpenAI alone gives
// access to. The Node keeps no answer, so store is false
// (docs/architecture/06-ai-llm-gateway.md "Façade answers of Responses").
//
// It writes the members of an object without the braces. A line of a stream has no room
// for a line break, so nothing keeps the space that the client has between its tokens.
func (f *form) echo(w *writer) {
	w.field("access_programs").null()
	w.field("background").bool(false)
	f.repeat(w, "instructions")
	if w.field("max_output_tokens"); f.limit != nil {
		w.int(*f.limit)
	} else {
		w.null()
	}
	f.repeat(w, "max_tool_calls")
	if w.field("metadata"); f.metadata != 0 {
		w.condense(f.x.Raw(f.metadata))
	} else {
		w.object(func() {})
	}
	w.field("parallel_tool_calls").bool(!f.serial)
	w.field("previous_response_id").null()
	f.repeat(w, "prompt_cache_key")
	w.field("reasoning").object(func() {
		f.repeated(w, "effort", f.effort)
		f.repeated(w, "summary", f.summary)
	})
	f.repeat(w, "safety_identifier")
	w.field("store").bool(false)
	f.repeated(w, "temperature", f.temperature)
	w.field("text").object(func() {
		w.field("format")
		if at := f.answer.at; at != 0 {
			w.condense(f.x.Raw(at))
		} else {
			w.object(func() { w.field("type").string("text") })
		}
		w.field("verbosity").string("medium")
	})
	if v := f.x.Get(0, "tool_choice"); f.present(v) {
		w.field("tool_choice").condense(f.x.Raw(v))
	} else {
		w.field("tool_choice").string("auto")
	}
	w.field("tools").array(func() {
		for i := 0; f.more(w, i, len(f.tools)); i++ {
			d := &f.tools[i]
			w.object(func() {
				w.field("type").string("function")
				f.repeated(w, "name", d.name)
				f.repeated(w, "description", d.description)
				f.repeated(w, "parameters", d.parameters)
				w.field("strict").bool(d.strict)
			})
		}
	})
	if w.field("top_logprobs"); f.topLogprobs != nil {
		w.int(*f.topLogprobs)
	} else {
		w.int(0)
	}
	f.repeated(w, "top_p", f.topP)
	w.field("truncation").string("disabled")
	f.repeat(w, "user")
	w.someArray("input_transformations", func() { f.withheld(w) })
}

// repeat writes the member name of the body as the client has sent it, or null.
func (f *form) repeat(w *writer, name string) {
	v := f.x.Get(0, name)
	if !f.present(v) {
		v = 0
	}
	f.repeated(w, name, v)
}

// repeated writes the value at p as the member name, or null for 0.
func (f *form) repeated(w *writer, name string, p jsonval.Pos) {
	if w.field(name); p != 0 {
		w.condense(f.x.Raw(p))
	} else {
		w.null()
	}
}

// withheld writes what became of the reasoning that the provider does not get, in the
// words that OpenAI has for it.
func (f *form) withheld(w *writer) {
	for i := 0; f.more(w, i, len(f.pieces)); i++ {
		c, reason := &f.pieces[i], ""
		switch c.kind {
		case pieceForeign:
			reason = "model_mismatch"
		case pieceChanged:
			reason = "prefix_mismatch"
		case pieceCut:
			reason = "turn_boundary"
		default:
			continue
		}
		id := f.x.Get(c.at, "id")
		if !f.string(id) {
			continue
		}
		w.object(func() {
			w.field("id").raw(f.x.Raw(id))
			w.field("type").string("reasoning")
			w.field("action").string("removed")
			w.field("reason").string(reason)
		})
	}
}
