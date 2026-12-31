// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package expr

import (
	"cmp"
	"slices"
)

// Part is a part of a request that holds what its client writes there.
type Part uint8

// The parts of a request.
const (
	// PartPath holds the parameters of the path: request.pathParams and
	// request.rawPathParams.
	PartPath Part = iota + 1
	// PartQuery is request.query.
	PartQuery
	// PartHeaders is request.headers.
	PartHeaders
	// PartBody is request.body.
	PartBody
)

// ReadAs is what a program does with what it reads.
type ReadAs uint8

// The uses of what a program reads.
const (
	// AsValue computes with it.
	AsValue ReadAs = iota + 1
	// AsResult makes it the result of the program, as it is.
	AsResult
	// AsInt, AsUint, AsDouble and AsBool convert it: int(x), uint(x), double(x) and
	// bool(x).
	AsInt
	AsUint
	AsDouble
	AsBool
	// AsPresence asks whether the request has it: has(x), and for a parameter or a
	// header field also in.
	AsPresence
	// AsObject asks for a member of it, so it is an object.
	AsObject
	// AsContainer looks for a constant in it, by in: the name of a member of an
	// object, or an element of a list. AsMember is that member, should it be one.
	AsContainer
	AsMember
)

// Read is one thing that a program reads of what the client writes into a request.
type Read struct {
	// Part is where the request has it.
	Part Part
	// Names are the constant names that lead to it there, the outermost first: one for
	// a parameter or a header field, any number for a member of the body. None is the
	// whole part, which a program also reads to look up a name that it computes.
	Names []string
	// As is what the program does with it.
	As ReadAs
	// Always is set when the program is known to read it whatever else the request has. It
	// fails then where the names lead to nothing. A whole part is always there: empty, or
	// null for the body.
	Always bool
}

// TakesValue reports whether the program takes the value itself, and not only its place in
// the request.
func (r *Read) TakesValue() bool {
	switch r.As {
	case AsPresence, AsObject, AsMember:
		return false
	default:
		return true
	}
}

// compareReads orders reads by their part, their names and their use.
func compareReads(a, b Read) int {
	return cmp.Or(cmp.Compare(a.Part, b.Part), slices.Compare(a.Names, b.Names), cmp.Compare(a.As, b.As))
}

// SortReads sorts reads by part, names and use, and joins those that differ in none of
// them into one, which is an Always when one of them is. It returns nil for none.
func SortReads(reads []Read) []Read {
	if len(reads) == 0 {
		return nil
	}
	slices.SortFunc(reads, compareReads)
	out := reads[:1]
	for _, r := range reads[1:] {
		if last := &out[len(out)-1]; compareReads(*last, r) == 0 {
			last.Always = last.Always || r.Always
			continue
		}
		out = append(out, r)
	}
	return out
}
