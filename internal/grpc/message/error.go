// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message

import (
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
)

// Kind says what keeps a conversion from having a result.
type Kind uint8

// The kinds of an [Error].
const (
	// NotJSON is a text that is not strict JSON: outside the grammar or UTF-8,
	// with an object that has a member twice, or nested deeper than 64 levels.
	NotJSON Kind = iota + 1
	// Mismatch is a JSON value or a parameter that does not fit the message.
	Mismatch
	// TooLarge is a result over the limit of the caller.
	TooLarge
	// NotMessage is data that is no encoded message.
	NotMessage
	// NoJSON is a message that has no JSON form, such as one with a
	// google.protobuf.Timestamp beyond the year 9999.
	NoJSON
	// NoRequest is a message that a request of a [Shape] cannot carry, such as
	// one with a map where every field is a parameter of the query.
	NoRequest
	// Unplaced is an edit of a message after which nothing says which message
	// has the records that its type does not declare.
	Unplaced
)

// String returns the name of the kind as metrics and tests write it.
func (k Kind) String() string {
	switch k {
	case NotJSON:
		return "not JSON"
	case Mismatch:
		return "mismatch"
	case TooLarge:
		return "too large"
	case NotMessage:
		return "not a message"
	case NoJSON:
		return "no JSON form"
	case NoRequest:
		return "no request"
	case Unplaced:
		return "unplaced"
	default:
		return "kind " + strconv.Itoa(int(k))
	}
}

// Error says in one sentence what keeps a conversion from having a result, and
// where. It never holds a value, a name or a key of what was converted: the
// place is a path of field names that the descriptor set declares.
type Error struct {
	// Kind is the kind of the error.
	Kind Kind
	// Field is the path of the field at fault, such as "books[2].title", or ""
	// for the message itself. An entry of a map is written as its position,
	// such as "labels{2}".
	Field string
	// Msg says what is wrong with the field, such as "is no integer".
	Msg string
	// Unknown is true for a member of a JSON text that the message does not
	// declare. Its name is at Offset.
	Unknown bool
	// Offset is the byte offset of the fault in the JSON text or in the encoded
	// message, or -1.
	Offset int
	// Param is which parameter of the query is at fault, from 1, or 0.
	Param int
}

// Error returns the sentence.
func (e *Error) Error() string {
	var b strings.Builder
	switch {
	case e.Kind == NotJSON:
		b.WriteString("the JSON text")
	case e.Field == "":
		b.WriteString("the message")
	default:
		b.WriteString("field " + descriptor.Quote(e.Field))
	}
	b.WriteString(" " + e.Msg)
	if e.Offset >= 0 {
		b.WriteString(" at byte " + strconv.Itoa(e.Offset))
	}
	if e.Param > 0 {
		b.WriteString(" in query parameter " + strconv.Itoa(e.Param))
	}
	return b.String()
}

// place is a step from a value to one inside it: to a field, or, when field is
// nil, to an element of a list or to an entry of a map.
type place struct {
	field *descriptor.Field
	index int
	entry bool
}

// render writes places as [Error.Field] has them.
func render(places []place) string {
	var b strings.Builder
	for i, p := range places {
		switch {
		case p.field == nil && p.entry:
			b.WriteString("{" + strconv.Itoa(p.index) + "}")
		case p.field == nil:
			b.WriteString("[" + strconv.Itoa(p.index) + "]")
		default:
			if i > 0 {
				b.WriteByte('.')
			}
			b.WriteString(p.field.Name())
		}
	}
	return b.String()
}
