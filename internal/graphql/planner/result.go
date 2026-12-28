// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"bytes"
	"errors"

	"github.com/ravindu-rev/ruralz/internal/graphql"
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

	out    []byte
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
	case h.pieces == 3 && string(h.out) == `{"` && string(p) == "errors":
		h.listed = true
		h.add(p)
	case h.pieces == 3 && string(h.out) == `{"` && string(p) == "data":
		if h.event != nil {
			h.text(`errors":[`)
			h.reported(h.event, h.call.opening.from)
			h.text(`],"`)
		}
		h.add(p)
	case h.pieces == 3, h.pieces == 6 && h.listed && !isList(p):
		h.odd(errPieces)
	case h.pieces == 6 && h.listed:
		h.text("[")
		if h.event != nil {
			h.reported(h.event, h.call.opening.from)
		}
		h.engine(p)
		h.text("]")
	case bytes.HasPrefix(p, []byte(schemaMark)):
		value, ok := h.call.introspected[string(p[len(schemaMark):])]
		before, quote := bytes.CutSuffix(h.out, []byte(`"`))
		if !ok || !quote || len(value) == 0 {
			h.odd(errPieces)
			break
		}
		// The value has the place of the quote before it, and its byte.
		if h.err = h.memory.Take(int64(len(value) - 1)); h.err == nil {
			h.out = append(h.out[:len(before)], value...)
			h.quoted = true
		}
	default:
		h.add(p)
	}
	if h.err != nil {
		return 0, h.err
	}
	return len(p), nil
}

// nothing writes a result that has the errors of an event and no data.
func (h *held) nothing() {
	h.text(`{"errors":[`)
	h.reported(h.event, h.call.opening.from)
	h.text(`],"data":null}`)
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

func (h *held) text(s string) { h.add([]byte(s)) }

// add adds p to the result, once there is memory for it.
func (h *held) add(p []byte) {
	if h.err != nil {
		return
	}
	if h.err = h.memory.Take(int64(len(p))); h.err == nil {
		h.out = append(h.out, p...)
	}
}

// end returns the result once all of it is written, or why there is none.
func (h *held) end() (*Result, error) {
	if h.of != nil && h.pieces < 3 {
		h.odd(errPieces)
	}
	if h.err != nil {
		return nil, h.err
	}
	return &Result{Text: h.out, Errors: h.errors, Causes: h.causes}, nil
}

// isList reports whether p is the text of a list.
func isList(p []byte) bool { return len(p) > 1 && p[0] == '[' && p[len(p)-1] == ']' }
