// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"bytes"
	"errors"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Result is what a query, a mutation or one event of a subscription came to.
type Result struct {
	// Text is the result for the client, a JSON object without a line break:
	// the errors, if there are any, and then data. Its bytes are taken from
	// the Budget that it was made with, and it is in use until that is freed.
	Text []byte
	// Errors is how many errors there are. A result with some may be whole at
	// the next request.
	Errors int
	// Causes says for the log of the operator what is behind the first of the
	// errors, by the names of the subgraphs. A client never gets that.
	Causes []error
}

// schemaMark begins the constant that a plan has for the value of a field that
// reads the schema, before its response key. The engine writes no other piece
// that begins with a zero byte: a string has its quote first.
const schemaMark = "\x00"

// held is a result while it is made. The engine writes into it, so no client
// is waited for while there is work to do, and it has what the engine does
// not know: the values of __schema and __type, and the errors as a client may
// see them. The data has the names of the client already.
type held struct {
	call   *Call
	memory *graphql.Budget
	// of is what the engine makes it of, nil where Ruralz alone writes it.
	of *running
	// event is the list of the errors that came with an event, which go
	// before those of the engine, nil for none.
	event []byte

	// out is the text. Each piece counts toward the bound of memory before it is
	// written, and memory has the array that it is written into.
	out    jsonval.Buffer
	errors int
	causes []error
	// top is the place that all paths begin at, nil until one is needed, and
	// blamed is set once it says which requests have errors.
	top    *spot
	blamed bool
	// pieces is how many the engine has written. listed is set where one of
	// them is its errors, and quoted until the quote after a value that has
	// taken the place of a mark.
	pieces         int
	listed, quoted bool
	err            error
}

// newHeld returns a result of c without anything, in the memory of b.
func newHeld(c *Call, b *graphql.Budget) *held {
	h := &held{call: c, memory: b}
	h.out.Reset(b, 0)
	h.out.Grow(512)
	return h
}

// errPieces is for an engine that writes in another way than the one that
// Write reads.
var errPieces = errors.New("the engine writes a result in other pieces")

// Write implements io.Writer for the engine. The first of its pieces are
//
//	{ " errors " : [...] , " data
//
// or, without errors, { and " and data. The list of the errors is one piece,
// and so are the quotes around a string only where that is a constant of the
// plan.
func (h *held) Write(p []byte) (int, error) {
	if h.pieces++; h.pieces == 1 && h.of != nil && h.of.over() {
		h.fail(errOver)
	}
	switch {
	case h.quoted:
		h.quoted = false
	case h.pieces == 3 && string(h.out.Bytes()) == `{"` && string(p) == "errors":
		h.listed = true
		h.add(p)
	case h.pieces == 3 && string(h.out.Bytes()) == `{"` && string(p) == "data":
		if h.event != nil || h.of != nil && h.of.lists != nil {
			h.text(`errors":`)
			h.all(nil)
			h.text(`,"`)
		}
		h.add(p)
	case h.pieces == 3, h.pieces == 6 && h.listed && !isList(p):
		h.odd(errPieces)
	case h.pieces == 6 && h.listed:
		h.all(p)
	case bytes.HasPrefix(p, []byte(schemaMark)):
		value, ok := h.call.introspected[string(p[len(schemaMark):])]
		text := h.out.Bytes()
		if !ok || !bytes.HasSuffix(text, []byte(`"`)) || len(value) == 0 {
			h.odd(errPieces)
			break
		}
		// The value begins in the place of the quote before it.
		text[len(text)-1] = value[0]
		h.add(value[1:])
		h.quoted = true
	default:
		h.add(p)
	}
	if h.err != nil {
		return 0, h.err
	}
	return len(p), nil
}

// all writes the list of the errors: those of an event, then those in list, which the
// engine has written, nil for none, and then those of the lists that are null in others.
func (h *held) all(list []byte) {
	h.text("[")
	if h.event != nil {
		h.reported(h.event, h.call.opening.from)
	}
	if list != nil {
		h.engine(list)
	}
	if h.of != nil && h.of.lists != nil {
		h.engine(h.of.lists)
	}
	h.text("]")
}

// nothing writes a result that has the errors of an event and no data.
func (h *held) nothing() {
	h.text(`{"errors":`)
	h.all(nil)
	h.text(`,"data":null}`)
}

// fail keeps err, if it is one, as the reason why there is no result, unless
// there is another.
func (h *held) fail(err error) {
	if h.err == nil {
		h.err = err
	}
}

// odd fails for what is not in the form that the engine writes, if why is not
// nil.
func (h *held) odd(why error) {
	if why != nil {
		h.fail(&graphql.Error{Code: graphql.CodeResult, Message: messageMerge, Cause: why})
	}
}

// text adds s to the result, once there is room for it.
func (h *held) text(s string) {
	if h.counts(len(s)) {
		h.out.AppendText(s)
		h.fail(h.out.Err())
	}
}

// add is text for bytes.
func (h *held) add(p []byte) {
	if h.counts(len(p)) {
		h.out.Append(p)
		h.fail(h.out.Err())
	}
}

// counts counts n bytes of the result, and reports whether it may have them.
func (h *held) counts(n int) bool {
	if h.err == nil {
		h.err = h.memory.Count(int64(n))
	}
	return h.err == nil
}

// reserve holds n bytes for work on the result, which the caller gives back to
// memory, and reports whether there are as many.
func (h *held) reserve(n int64) bool {
	if h.err == nil {
		h.err = h.memory.Reserve(n)
	}
	return h.err == nil
}

// end returns the result once all of it is written, or why there is none.
func (h *held) end() (*Result, error) {
	if h.of != nil && h.pieces < 3 {
		h.odd(errPieces)
	}
	if h.err != nil {
		return nil, h.err
	}
	// It may be a while until the client has the text, which has an array of its own
	// length for that. The Budget gives back all that is held for it.
	text, _, err := h.out.Take()
	if err != nil {
		return nil, err
	}
	h.memory.Settle()
	return &Result{Text: text, Errors: h.errors, Causes: h.causes}, nil
}

// isList reports whether p is the text of a list.
func isList(p []byte) bool { return len(p) > 1 && p[0] == '[' && p[len(p)-1] == ']' }
