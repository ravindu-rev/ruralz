// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// The messages of errors in a result that no subgraph has worded.
const (
	messageReported = "a subgraph reported an error"
	messageNull     = "a field that cannot be null has no value"
	messageValue    = "a value from a subgraph does not fit its field"
)

// maxCauses is how many reasons a Result has for the log.
const maxCauses = 10

// reported adds the errors that a subgraph has sent with the answer to the
// request s, as the JSON list that they came in. For the request that opens a
// subscription these are the errors of an event, and those that end it.
//
// What a client sees of them is decided here and in entry, for all of these:
// the message, the path in the result with the client's own names, and the
// code among the extensions (docs/architecture/07-multi-protocol.md "Errors in
// a result"). Everything else that a service may add for its own people, such
// as a stack trace, and the name of the subgraph stay here.
func (h *held) reported(list []byte, s *source) {
	before := h.errors
	h.odd(faultsIn(list, func(f fault) error {
		if f.message == nil {
			f.message = quoted(messageReported)
		}
		h.entry(f.message, s, f.path, f.code)
		return h.err
	}))
	h.cause(fmt.Errorf("subgraph %q has sent %d errors", h.call.nameOf(s), h.errors-before))
}

// entry adds an error: the JSON text of its message, where it is, and the JSON
// text of its code, nil for none. path is the JSON list of a path in the
// answer to s, or in the result for nil. Without one, the error is about all
// that s has asked for. The errors for objects in a list are about the list,
// for the engine does not say which of them it has sent.
func (h *held) entry(message []byte, s *source, path, code []byte) {
	if h.errors++; h.errors > 1 {
		h.text(",")
	}
	h.text(`{"message":`)
	h.add(message)
	w := &way{to: h, at: h.root()}
	among := false
	for i := 0; s != nil && i < len(s.at) && !among; i++ {
		w.field(s.at[i].key)
		among = s.at[i].list
	}
	switch {
	case among:
	case path != nil:
		h.odd(w.follow(path, s != nil && s.entities))
	case s != nil && !s.entities && len(s.gives) == 1:
		w.field(s.gives[0])
	default:
	}
	if w.steps > 0 {
		h.text("]")
	}
	if code != nil {
		h.text(`,"extensions":{"code":`)
		h.add(code)
		h.text("}")
	}
	h.text("}")
}

// own adds an error in the words of Ruralz, about all that s has asked for,
// or about the path in the result with nil for s.
func (h *held) own(message, code string, s *source, path []byte) {
	h.entry(quoted(message), s, path, quoted(code))
}

// failure adds the error for a request that has no result.
func (h *held) failure(s *source, e *graphql.Error) {
	h.own(e.Message, e.Code, s, nil)
	h.cause(fmt.Errorf("subgraph %q: %w", h.call.nameOf(s), e.Cause))
}

// cause keeps err for the log, if it is one of the first.
func (h *held) cause(err error) {
	if len(h.causes) < maxCauses {
		h.causes = append(h.causes, err)
	}
}

// nameOf returns the name of the subgraph that s asks.
func (c *Call) nameOf(s *source) string { return c.planner.engine.of.Subgraphs[s.graph].Name }

// How the engine begins the errors that it writes for an answer that it cannot
// use, before the mark of the request, and for a null that cannot be there.
const (
	engineFetch = "Failed to fetch from Subgraph '"
	engineNull  = "Cannot return null for non-nullable field "
)

// engine adds the errors in list, which the engine has written: first those
// of the requests, and then those that it finds when it goes through the data.
// A mark stands for what a request came to. The others are the engine's own:
// their words quote what subgraphs have sent and name fields as the plan does,
// so the client gets others.
func (h *held) engine(list []byte) {
	h.odd(faultsIn(list, func(f fault) error {
		// The words can quote a value of a subgraph, however long that is.
		size := jsonval.StringSize(int64(len(f.message)))
		if !h.reserve(size) {
			return h.err
		}
		defer h.memory.Release(size)
		words := textOf(f.message)
		if s, rest := h.marked(words); s != nil && rest == "" {
			if a := h.of.answers[s.number]; a.failed != nil {
				h.failure(s, a.failed)
			} else {
				h.reported(a.errors, s)
			}
			return h.err
		}
		if after, ok := strings.CutPrefix(words, engineFetch); ok {
			if s, _ := h.marked(after); s != nil {
				_, why, _ := strings.Cut(after, "Reason: ")
				a := &h.of.answers[s.number]
				a.failed = &graphql.Error{
					Code: graphql.CodeResult, Message: messageNoResult, Cause: errors.New("the engine cannot use the answer: " + line(why)),
				}
				h.failure(s, a.failed)
				return h.err
			}
		}
		message := messageValue
		if strings.HasPrefix(words, engineNull) {
			if h.explained(f.path) {
				return nil
			}
			message = messageNull
		}
		h.own(message, graphql.CodeResult, nil, f.path)
		// What comes after a colon is a value.
		words, _, _ = strings.Cut(words, ": ")
		h.cause(fmt.Errorf("%s, at %s", line(words), line(string(f.path))))
		return h.err
	}))
}

// explained reports whether there is an error already for the null at path,
// the JSON list of a place in the result: GraphQL has one for each. There is
// where the request that was to give the innermost of the fields on the way
// has failed or came with errors, or one that it needs.
func (h *held) explained(path []byte) bool {
	if !h.blamed {
		h.blamed = true
		for _, s := range h.call.sources {
			h.root().blame(s, h.of.answers[s.number].bad() || h.of.short(s))
		}
		if o := h.call.opening; o != nil {
			h.root().blame(o.from, h.of.event)
		}
	}
	at, out := h.root(), false
	err := h.steps(path, func(key string, index []byte) bool {
		if index != nil {
			at = at.item()
		} else if at = at.field(key); at != nil && at.given {
			out = at.blamed
		}
		return at != nil
	})
	return err == nil && at != nil && out
}

// marked returns the request whose mark text begins with, and what is after
// that, or nil.
func (h *held) marked(text string) (*source, string) {
	digits, ok := strings.CutPrefix(text, markSign)
	if !ok {
		return nil, ""
	}
	rest := strings.TrimLeft(digits, "0123456789")
	n, err := strconv.Atoi(digits[:len(digits)-len(rest)])
	if err != nil || h.of == nil || n >= len(h.of.answers) {
		return nil, ""
	}
	return h.call.sources[n], rest
}

// fault is a GraphQL error by the JSON texts of what a client may see of it,
// nil for what it does not have.
type fault struct{ message, path, code []byte }

// faultsIn calls each for the errors in list, the text of a JSON list that was
// read before, until that has an error.
func faultsIn(list []byte, each func(fault) error) error {
	s := jsonval.NewScanner(list, reading())
	if _, err := s.Next(); err != nil {
		return err
	}
	for {
		first, err := s.Next()
		if err != nil || first.Kind == jsonval.KindArrayEnd {
			return err
		}
		f, err := faultIn(s, list, first)
		if err != nil {
			return err
		}
		if err := each(f); err != nil {
			return err
		}
	}
}

// faultIn reads the error that begins with the token first of s, whose text is
// text. One that is no object has nothing.
func faultIn(s *jsonval.Scanner, text []byte, first jsonval.Token) (fault, error) {
	if first.Kind != jsonval.KindObjectStart {
		_, err := valueOf(s, text, first)
		return fault{}, err
	}
	var f fault
	err := members(s, func(name, first jsonval.Token) error {
		if first.Kind == jsonval.KindObjectStart && isName(s, name, "extensions") {
			return members(s, func(name, first jsonval.Token) error {
				value, err := valueOf(s, text, first)
				if (first.Kind == jsonval.KindString || first.Kind == jsonval.KindNumber) && isName(s, name, "code") {
					f.code = value
				}
				return err
			})
		}
		value, err := valueOf(s, text, first)
		switch {
		case first.Kind == jsonval.KindString && isName(s, name, "message"):
			f.message = value
		case first.Kind == jsonval.KindArrayStart && isName(s, name, "path") && len(within(value)) > 0:
			f.path = value
		default:
		}
		return err
	})
	return f, err
}

// members calls each for the members of the object whose bracket s has read
// last, with the first token of the value, which each has s read to its end.
func members(s *jsonval.Scanner, each func(name, first jsonval.Token) error) error {
	for {
		name, err := s.Next()
		if err != nil || name.Kind == jsonval.KindObjectEnd {
			return err
		}
		first, err := s.Next()
		if err != nil {
			return err
		}
		if err := each(name, first); err != nil {
			return err
		}
	}
}

// quoted returns fixed words, which have nothing to escape, as a JSON text.
func quoted(words string) []byte { return []byte(`"` + words + `"`) }

// textOf returns the string of a JSON text, and nothing for nil.
func textOf(text []byte) string {
	s := jsonval.NewScanner(text, reading())
	t, err := s.Next()
	if err != nil {
		return ""
	}
	return s.Text(t)
}

// spot is a place in the results of a plan, by the values that can stand
// there. They differ by the types of the objects around them. There is none
// below nil.
type spot struct {
	// name is what the client calls the field of the place.
	name   []byte
	values []resolve.Node
	// fields are the places below it by the response keys of the plan, and
	// items that of the items of a list. Both are made once a path needs them.
	fields map[string]*spot
	items  *spot
	// given is set for a field that a request was to give, and blamed where
	// that has an error to which a missing value can be due.
	given, blamed bool
}

// root returns the place that all paths begin at.
func (h *held) root() *spot {
	if h.top == nil {
		h.top = &spot{values: []resolve.Node{h.call.response.Data}}
	}
	return h.top
}

// gives calls each for the places in the result s of the fields that the
// request r was to give.
func (s *spot) gives(r *source, each func(*spot)) {
	for _, p := range r.at {
		if s = s.field(p.key); p.list {
			s = s.item()
		}
	}
	for _, key := range r.gives {
		if f := s.field(key); f != nil {
			each(f)
		}
	}
}

// blame notes what the request r was to give in the result s, and whether it
// has an error.
func (s *spot) blame(r *source, bad bool) {
	s.gives(r, func(f *spot) { f.given, f.blamed = true, f.blamed || bad })
}

// fault returns how many bytes count for the error that the engine writes for
// each object in the result s that the request r has no value for: none, where
// all that r is to give there can be null.
func (s *spot) fault(r *source) int64 {
	path := 1
	for _, p := range r.at {
		if path++; p.list {
			path++
		}
	}
	bytes := int64(0)
	s.gives(r, func(f *spot) {
		if slices.ContainsFunc(f.values, func(n resolve.Node) bool { return !n.NodeNullable() }) {
			bytes = int64(faultBytes + path*stepBytes)
		}
	})
	return bytes
}

// field returns the place of the field with the response key key of the
// objects at s, or nil.
func (s *spot) field(key string) *spot {
	if s == nil {
		return nil
	}
	if s.fields != nil {
		return s.fields[key]
	}
	s.fields = map[string]*spot{}
	for _, v := range s.values {
		o, ok := v.(*resolve.Object)
		if !ok {
			continue
		}
		for _, f := range o.Fields {
			path := f.Value.NodePath()
			if len(path) == 0 {
				continue
			}
			to := s.fields[path[0]]
			if to == nil {
				to = &spot{name: f.Name}
				s.fields[path[0]] = to
			}
			to.values = append(to.values, f.Value)
		}
	}
	return s.fields[key]
}

// item returns the place of the items of the lists at s, or nil.
func (s *spot) item() *spot {
	if s == nil {
		return nil
	}
	if s.items != nil {
		return s.items
	}
	items := &spot{}
	for _, v := range s.values {
		if list, ok := v.(*resolve.Array); ok {
			items.values = append(items.values, list.Item)
		}
	}
	if len(items.values) == 0 {
		return nil
	}
	s.items = items
	return items
}

// way writes a path to a result, step by step, by the names that the client
// has. It ends before a step that leads nowhere in the result: a subgraph can
// have an error at a field that the client has not asked for, but Ruralz to
// find the object in another subgraph.
type way struct {
	to *held
	// at is where it has come to, nil once it has ended.
	at    *spot
	steps int
}

// step has the way go on to a place, and reports whether there is one.
func (w *way) step(to *spot) bool {
	if w.at = to; to == nil {
		return false
	}
	if w.steps++; w.steps == 1 {
		w.to.text(`,"path":[`)
	} else {
		w.to.text(",")
	}
	return true
}

func (w *way) field(key string) {
	if w.at != nil && w.step(w.at.field(key)) {
		w.to.text(`"`)
		w.to.add(w.at.name)
		w.to.text(`"`)
	}
}

func (w *way) index(n []byte) {
	if w.at != nil && w.step(w.at.item()) {
		w.to.add(n)
	}
}

// follow goes on by the steps of path, a JSON list. The first two of an answer
// for entities say which of them it is.
func (w *way) follow(path []byte, entities bool) error {
	n := 0
	return w.to.steps(path, func(key string, index []byte) bool {
		n++
		switch {
		case entities && n == 1:
			return key == "_entities"
		case entities && n == 2:
			return index != nil
		case index != nil:
			w.index(index)
		default:
			w.field(key)
		}
		return w.at != nil
	})
}

// steps calls each for the steps of path, the JSON list of a path in a result,
// until that is false or there is something else than a name or a whole number.
// index is the text of a number, and nil for a name.
func (h *held) steps(path []byte, each func(key string, index []byte) bool) error {
	s := jsonval.NewScanner(path, reading())
	if _, err := s.Next(); err != nil {
		return err
	}
	for {
		t, err := s.Next()
		if err != nil {
			return err
		}
		on := false
		switch {
		case t.Kind == jsonval.KindString:
			size := jsonval.StringSize(int64(t.End - t.Offset))
			if !h.reserve(size) {
				return h.err
			}
			on = each(s.Text(t), nil)
			h.memory.Release(size)
		case t.Kind == jsonval.KindNumber && len(bytes.TrimLeft(s.Bytes(t), "0123456789")) == 0:
			on = each("", s.Bytes(t))
		default:
		}
		if !on {
			return nil
		}
	}
}
