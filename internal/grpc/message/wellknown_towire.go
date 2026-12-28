// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message

import (
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// dynamic reads the value that begins with t as a google.protobuf.Value, which
// holds any JSON value.
func (r *reader) dynamic(m *descriptor.Message, t jsonval.Token) error {
	var n int32
	switch t.Kind {
	case jsonval.KindNumber:
		n = 2
	case jsonval.KindString:
		n = 3
	case jsonval.KindTrue, jsonval.KindFalse:
		n = 4
	case jsonval.KindObjectStart:
		n = 5
	case jsonval.KindArrayStart:
		n = 6
	default:
		n = 1
	}
	_, err := r.field(m.ByNumber(n), t, none)
	return err
}

// typeAt returns the member @type of the object at offset, if it has one.
func (r *reader) typeAt(offset int) (jsonval.Token, bool) {
	at := position(offset)
	for r.next < len(r.typed) && r.typed[r.next].object < at {
		r.next++
	}
	if r.next == len(r.typed) || r.typed[r.next].object != at {
		return jsonval.Token{}, false
	}
	o := r.typed[r.next]
	t := jsonval.Token{Offset: int(o.value), End: int(o.end), Escaped: o.escaped}
	if r.text[t.Offset] == '"' {
		t.Kind = jsonval.KindString
	}
	return t, true
}

// emptyName is the full name of the message type without fields.
const emptyName = "google.protobuf.Empty"

// any reads the object that begins with t as a google.protobuf.Any.
func (r *reader) any(t jsonval.Token) error {
	if t.Kind != jsonval.KindObjectStart {
		return r.mismatch(t, "is no object")
	}
	url, ok := r.typeAt(t.Offset)
	if !ok {
		if v := r.token(); v.Kind == jsonval.KindName {
			return r.mismatch(v, "is a google.protobuf.Any without the member @type")
		}
		return nil
	}
	if url.Kind != jsonval.KindString {
		return r.mismatch(url, "is a google.protobuf.Any whose member @type is no string")
	}
	name, err := r.string(url)
	if err != nil {
		return err
	}
	m := r.codec.typeOf(name)
	if len(name) > 0 {
		r.key(1, protowire.BytesType)
		if err := r.data(name, url.Offset); err != nil {
			return err
		}
	}
	before := r.size()
	r.key(2, protowire.BytesType)
	start := r.begin()
	r.boxes++
	switch {
	case m == nil, ownForm(m), m.Name() == emptyName:
		err = r.boxed(m, t)
	default:
		err = r.members(m, none, true)
	}
	if err != nil {
		return err
	}
	r.boxes--
	if r.size() == start+1 {
		r.cut(before)
		return r.out.Err()
	}
	r.end(start)
	return r.check(t.Offset)
}

// boxed reads the members of a google.protobuf.Any that holds its message as
// the member value: one of a type m with a JSON form of its own, or, with m
// nil, one of a type that no set declares, as the base64 text of its bytes.
func (r *reader) boxed(m *descriptor.Message, t jsonval.Token) error {
	found := m == nil || m.Name() == emptyName
	for {
		name := r.token()
		if name.Kind != jsonval.KindName {
			break
		}
		s, err := r.string(name)
		if err != nil {
			return err
		}
		isType, isValue := string(s) == typeMember, string(s) == valueMember
		v := r.token()
		switch {
		case isType:
			r.skip(v)
		case isValue && m != nil:
			found = true
			if err := r.message(m, v, none); err != nil {
				return err
			}
		case isValue:
			if v.Kind != jsonval.KindString {
				return r.mismatch(v, "is a google.protobuf.Any of a type that the descriptor set does not declare, whose value is no base64 text")
			}
			if err := r.bytes(v, false); err != nil {
				return err
			}
		case m == nil:
			// Nothing says what the member means, so it cannot be left out.
			return r.mismatch(name, "is a google.protobuf.Any of a type that the descriptor set does not declare, which has only the member value")
		case r.unknown == Refuse:
			return r.mismatch(name, "is a google.protobuf.Any of a type that has only the member value")
		default:
			r.skip(v)
		}
	}
	if !found {
		return r.mismatch(t, "is a google.protobuf.Any without the member value")
	}
	return nil
}
