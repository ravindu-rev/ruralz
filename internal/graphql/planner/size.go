// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"iter"
	"math"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// What the parts of a plan take in memory, in bytes, beside the texts in
// them. The largest are close to their real sizes, and the others above.
const (
	planBytes  = 1024
	fetchBytes = 1280
	partBytes  = 160
	fieldBytes = 176
	nodeBytes  = 176
	nameBytes  = 48
	// typeBytes is for the name of a type that a field is for, whose text is
	// that of the schema.
	typeBytes = 24
	// numberBytes is for the number of a request.
	numberBytes = 8
)

// names adds the names that only the plan has.
func (f *finisher) names(names iter.Seq[string]) {
	for name := range names {
		f.size += nameBytes + int64(len(name))
	}
}

// What the engine takes in memory while it makes a result, in bytes. They are
// some more than their real sizes.
const (
	// The first three are for the data of an answer beside a copy of its text:
	// for an object, a list, a string and a number, for a member of an object
	// beside its value, and for null, true and false.
	valueBytes  = 96
	memberBytes = 48
	wordBytes   = 16
	// entityBytes is for an object that a request asks for, beside the texts
	// that say which it is.
	entityBytes = 320
	// faultBytes is what an error about a value that is missing where none can be
	// counts toward the bound of the values, and stepBytes for each step of the path
	// to it. The memory of these errors is held apart from that, by a lookout.
	faultBytes = 128
	stepBytes  = 128
)

// weightOf returns what the engine takes for a part of a value beside its
// text, by the first token of it. It has a string without its escapes in an
// array of its own.
func weightOf(t jsonval.Token) int64 {
	own := int64(0)
	if t.Escaped {
		n := int64(t.End - t.Offset)
		own = jsonval.AllocSize(n, false) - n
	}
	switch t.Kind {
	case jsonval.KindObjectStart, jsonval.KindArrayStart, jsonval.KindString, jsonval.KindNumber:
		return valueBytes + own
	case jsonval.KindName:
		return memberBytes + own
	case jsonval.KindNull, jsonval.KindTrue, jsonval.KindFalse:
		return wordBytes
	default:
		return 0
	}
}

// adding returns sum with n times as many bytes, or the most that there can be.
func adding(sum, n, bytes int64) int64 {
	if n > 0 && bytes > (math.MaxInt64-sum)/n {
		return math.MaxInt64
	}
	return sum + n*bytes
}
