// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"encoding/json"
	"fmt"

	"github.com/open-policy-agent/opa/v1/ast"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// The memory of a body as Rego reads it. ast.InterfaceToValue makes a second tree of
// the decoded one, which shares the text of its names, strings and numbers. A value
// takes there, in allocations of the sizes that Go 1.27 has on a 64-bit machine:
//
//   - null, true, false, the empty string and an integer that OPA keeps ready:
//     nothing;
//   - any other string or number: textBytes for its header;
//   - an array: containerBytes, and for each element a term, a pointer to it and a
//     hash;
//   - an object: containerBytes, and for each member its name as a string, two
//     terms, an entry, a pointer to that, and a slot of the map that finds it.
//
// While OPA makes an object, it holds a list of the pairs of its terms beside it, and
// the table of the map that is being replaced. The objects are made one after the
// other, so all this is there for one of them at a time. The copy of a number that it
// makes to hash one that is out of the range of a double does not count: there is one at
// a time, of at most maxDigits.
const (
	// textBytes is the header of a string, which stands in an interface.
	textBytes = 16
	// containerBytes is an ast.Array, or an object without its members.
	containerBytes = 64
	// termBytes is an ast.Term, and entryBytes what an object keeps of a member.
	termBytes, entryBytes = 24, 24
	// pointerBytes is a pointer or a hash, and slotBytes a hash with a pointer.
	pointerBytes, slotBytes = 8, 16
)

// inputSize returns what ast.InterfaceToValue takes at most to convert the request body
// of the base variables in as JSON (expr.BaseJSON), 0 where they have none, or the error
// of values that take OPA too long (work), of which secret is the secret number.
func inputSize(in map[string]any, secret uint64) (int64, error) {
	s := size{work: work{secret: secret}}
	request, _ := in["request"].(map[string]any)
	s.add(request["body"])
	body := s.values + s.beside
	for name, v := range request {
		if name != "body" {
			s.add(v)
		}
	}
	for name, v := range in {
		if name != "request" {
			s.add(v)
		}
	}
	return body, s.err()
}

// size adds up what values take that ast.InterfaceToValue converts.
type size struct {
	// values is what the OPA values hold, and beside the most that is there for a
	// moment beside them.
	values, beside int64
	work
}

// add counts v and all that is in it. It panics for a type that no decoded JSON value
// has, of which it cannot say what it takes.
func (s *size) add(v any) {
	switch x := v.(type) {
	case nil, bool:
	case string:
		s.text(x)
	case json.Number:
		s.number(string(x))
		if ast.InternedIntNumberTermFromString(string(x)) == nil {
			s.values += textBytes
		}
	case []any:
		n := int64(len(x))
		s.values += containerBytes + jsonval.AllocSize(n*termBytes, true) +
			jsonval.AllocSize(n*pointerBytes, true) + jsonval.AllocSize(n*pointerBytes, false)
		for _, e := range x {
			s.add(e)
		}
	case map[string]any:
		n := int64(len(x))
		s.values += containerBytes + jsonval.MapSizeOf(n, slotBytes) + jsonval.AllocSize(2*n*termBytes, true) +
			jsonval.AllocSize(n*entryBytes, true) + jsonval.AllocSize(n*pointerBytes, true)
		s.beside = max(s.beside, jsonval.AllocSize(2*n*pointerBytes, true)+jsonval.MapSpare(n, slotBytes))
		for name, e := range x {
			s.text(name)
			s.add(e)
		}
	default:
		panic(fmt.Errorf("authz.opa: a %T in a decoded body", v))
	}
}

// text counts a string or a name.
func (s *size) text(text string) {
	s.work.text(text)
	if text != "" {
		s.values += textBytes
	}
}
