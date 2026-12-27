// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"encoding/json"
	"fmt"
	"strings"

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
// other, so all this is there for one of them at a time. Beside that it copies the text
// of a number to check and to hash it, of one number at a time (numberSize).
const (
	// textBytes is the header of a string, which stands in an interface.
	textBytes = 16
	// containerBytes is an ast.Array, or an object without its members.
	containerBytes = 64
	// termBytes is an ast.Term, and entryBytes what an object keeps of a member.
	termBytes, entryBytes = 24, 24
	// pointerBytes is a pointer or a hash, and slotBytes a hash with a pointer.
	pointerBytes, slotBytes = 8, 16
	// shortNumber is the longest text of a number that takes nothing that counts
	// beside its value.
	shortNumber = 64
)

// bodyOf returns the decoded request body of the base variables in as JSON
// (expr.BaseJSON), and nil where they have none.
func bodyOf(in map[string]any) any {
	request, _ := in["request"].(map[string]any)
	return request["body"]
}

// inputSize returns what ast.InterfaceToValue takes at most to convert v, which is a
// decoded JSON value.
func inputSize(v any) int64 {
	var s size
	s.add(v)
	return s.values + s.beside + s.number
}

// size adds up what values take that ast.InterfaceToValue converts.
type size struct {
	// values is what the OPA values hold, beside the most that is there for a
	// moment beside them for an object, and number the same for a number.
	values, beside, number int64
}

// add counts v and all that is in it. It panics for a type that no decoded JSON value
// has, of which it cannot say what it takes.
func (s *size) add(v any) {
	switch x := v.(type) {
	case nil, bool:
	case string:
		s.text(x)
	case json.Number:
		if ast.InternedIntNumberTermFromString(string(x)) == nil {
			s.values += textBytes
			s.number = max(s.number, numberSize(string(x)))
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

// numberSize returns what OPA takes at most, for a moment, beside the value of a
// number with the text. Its hash is that of a double, and the error for a number out of
// the range of one holds a copy of the text. Of a number with an exponent OPA may read
// all digits first (big.Float): those before the exponent as an integer in an array that
// grows by a few words at a time, each time into a new one, and those of the exponent
// into another that grows, then a string, then the copy of an error.
func numberSize(text string) int64 {
	if len(text) <= shortNumber {
		return 0
	}
	copied := jsonval.AllocSize(int64(len(text)), false)
	i := strings.IndexAny(text, "eE")
	if i < 0 {
		return copied
	}
	// A digit takes log2(10) bits, less than 5/12 of a byte.
	integer := jsonval.AllocSize(int64(i)*5/12+64, false)
	n := int64(len(text) - i)
	exponent := jsonval.AllocSize(n*5/4+192, false) + 2*jsonval.AllocSize(n, false)
	return max(copied, 2*integer, integer+exponent)
}

// text counts a string or a name.
func (s *size) text(text string) {
	if text != "" {
		s.values += textBytes
	}
}
