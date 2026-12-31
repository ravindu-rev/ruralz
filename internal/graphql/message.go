// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"bytes"
	"errors"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// The types of the messages of a session over WebSocket. The first ones are
// those of graphql-transport-ws
// (docs/architecture/07-multi-protocol.md "Subscriptions").
const (
	MessageInit      = "connection_init"
	MessageAck       = "connection_ack"
	MessagePing      = "ping"
	MessagePong      = "pong"
	MessageSubscribe = "subscribe"
	MessageNext      = "next"
	MessageError     = "error"
	MessageComplete  = "complete"
	// graphql-ws, the protocol from before it, has other names for some of them
	// and three that it leaves out.
	MessageStart     = "start"
	MessageStop      = "stop"
	MessageData      = "data"
	MessageRefused   = "connection_error"
	MessageTerminate = "connection_terminate"
	MessageKeepAlive = "ka"
)

// Misread says what is wrong with a message that ReadMessage does not take. The words are
// fixed, and the peer that has sent the message gets them.
type Misread string

// Error implements error.
func (m Misread) Error() string { return string(m) }

const (
	errMessageStrict Misread = "the message is not strict JSON"
	errMessageObject Misread = "the message is no JSON object"
	errMessageType   Misread = "the message has no type that is a string"
	errMessageID     Misread = "the id of the message is no string of one character or more"
)

// Message is one message of a session: a JSON object with a type, and by that
// with the id of an operation and a payload.
type Message struct {
	// Type is empty for one that neither protocol has.
	Type string
	// ID is empty for a message without one.
	ID string
	// Payload is the JSON text of the payload, nil for a message without one or
	// with null.
	Payload []byte
}

// typeOf returns the type that raw is, the text of a JSON string between its quotes, or ""
// for one that neither protocol has, however long that is.
func typeOf(raw []byte) string {
	for _, t := range [...]string{
		MessageInit, MessageAck, MessagePing, MessagePong, MessageSubscribe, MessageNext, MessageError, MessageComplete,
		MessageStart, MessageStop, MessageData, MessageRefused, MessageTerminate, MessageKeepAlive,
	} {
		if jsonval.TextIs(raw, t) {
			return t
		}
	}
	return ""
}

// ReadMessage reads the message in text, of which its Payload is a part. All of
// text is strict JSON, the payload too, so nobody else can find another message
// in it.
//
// What it takes beside text is reserved in m first, and what the ID takes of that stays
// reserved for whoever has the Message; a nil m reserves nothing. Its error is a Misread, or
// that of m as it is, and nothing stays reserved with one.
func ReadMessage(text []byte, m Memory) (Message, error) {
	var (
		got Message
		id  []byte
	)
	typed, named := false, true
	err := members(text, m, func(v *member) {
		null, isText := v.kind == jsonval.KindNull, v.kind == jsonval.KindString
		switch {
		case v.is("type"):
			if typed = isText; isText {
				got.Type = typeOf(within(v.value))
			}
		case v.is("id"):
			if named = null; isText {
				id = within(v.value)
				named = len(id) > 0
			}
		case v.is("payload") && !null:
			got.Payload = v.value
		default:
		}
	})
	switch {
	case errors.Is(err, errNoObject):
		return Message{}, errMessageObject
	case malformed(err):
		return Message{}, errMessageStrict
	case err != nil:
		return Message{}, err
	case !typed:
		return Message{}, errMessageType
	case !named:
		return Message{}, errMessageID
	}
	mem := account{memory: m}
	if err := mem.Reserve(jsonval.StringSize(int64(jsonval.UnescapedLen(id)))); err != nil {
		return Message{}, err
	}
	got.ID = jsonval.Unescaped(id)
	return got, nil
}

// malformed reports whether err is that of a text which is not strict JSON, and not the one
// of a Memory.
func malformed(err error) bool {
	var e *jsonval.Error
	return errors.As(err, &e)
}

// HasObject reports whether the payload is a JSON object.
func (m *Message) HasObject() bool { return len(m.Payload) > 0 && m.Payload[0] == '{' }

// HasErrors reports whether the payload is a list of one element or more, as the
// errors are that end an operation.
func (m *Message) HasErrors() bool {
	p := m.Payload
	return len(p) > 0 && p[0] == '[' && hasElement(p)
}

// hasElement reports whether list, the text of a JSON list, has one element or more.
func hasElement(list []byte) bool { return len(bytes.TrimSpace(within(list))) > 0 }

// within returns what raw, the text of a JSON string, list or object, has between its first
// character and its last.
func within(raw []byte) []byte { return raw[1 : len(raw)-1] }

// FirstOf returns the JSON text of the first element of list, a JSON list of one
// element or more that was read before, such as the Errors of an Outcome.
func FirstOf(list []byte) []byte {
	s := jsonval.NewScanner(list, readBefore())
	if _, err := s.Next(); err != nil {
		return nil
	}
	first, err := s.Next()
	if err == nil {
		err = skipValue(s, first)
	}
	if err != nil {
		return nil
	}
	return list[first.Offset:s.Offset()]
}

// messagePayload is what stands before the payload of a message.
const messagePayload = `,"payload":`

// MessageTail ends a message that AppendHead has begun.
const MessageTail = "}"

// Append appends the text of m.
func (m *Message) Append(dst []byte) []byte {
	if m.Payload == nil {
		return append(m.appendStart(dst, len(MessageTail)), MessageTail...)
	}
	return append(append(m.appendHead(dst, len(m.Payload)+len(MessageTail)), m.Payload...), MessageTail...)
}

// AppendHead appends the text of m up to its payload, for one that is written
// from where it is. MessageTail comes after that.
func (m *Message) AppendHead(dst []byte) []byte { return m.appendHead(dst, 0) }

// HeadSize returns what the text of m takes in memory up to its payload, or to its end where
// it has none, once Append or AppendHead has written it into an array of its own.
func (m *Message) HeadSize() int64 {
	return jsonval.AllocSize(int64(m.startLen()+len(messagePayload)), false)
}

// appendHead is AppendHead with room for more bytes behind.
func (m *Message) appendHead(dst []byte, more int) []byte {
	return append(m.appendStart(dst, len(messagePayload)+more), messagePayload...)
}

// startLen returns the length of the text of m without its payload and its end.
func (m *Message) startLen() int {
	return len(`{"id":"","type":""`) + jsonval.EscapedLen(m.ID) + len(m.Type)
}

// appendStart appends the text of m without its payload and its end, and makes room for more
// bytes behind that: a message with a long ID is written into one array, and for a nil dst
// no other one is made.
func (m *Message) appendStart(dst []byte, more int) []byte {
	more += m.startLen()
	if dst == nil {
		dst = make([]byte, 0, more)
	}
	dst = append(slices.Grow(dst, more), '{')
	if m.ID != "" {
		dst = append(dst, `"id":`...)
		dst = append(appendJSON(dst, m.ID), ',')
	}
	return appendJSON(append(dst, `"type":`...), m.Type)
}

// Outcome is what a GraphQL result says of its operation.
type Outcome struct {
	// Data is set for a result that has data, or null in its place: the
	// operation has run.
	Data bool
	// Errors is the JSON text of the list of its errors, nil where it has none.
	Errors []byte
}

// ReadOutcome reads the GraphQL result in text, which is one event of a
// subscription, or the answer to an operation of a session. Its data is an
// object or null and its errors are a list or null, and it has one of the two.
// Its error is an *Error of CodeResult for a text that is none.
//
// What it takes beside text is reserved in m first and given back, and the error of m is
// returned as it is; a nil m reserves nothing.
func ReadOutcome(text []byte, m Memory) (Outcome, error) {
	var o Outcome
	found, odd := false, false
	err := members(text, m, func(v *member) {
		switch null := v.kind == jsonval.KindNull; {
		case v.is("data"):
			found, o.Data = true, true
			odd = odd || !null && v.kind != jsonval.KindObjectStart
		case !v.is("errors"):
		case v.kind == jsonval.KindArrayStart:
			found = true
			if hasElement(v.value) {
				o.Errors = v.value
			}
		default:
			odd = odd || !null
		}
	})
	switch {
	case errors.Is(err, errNoObject) || err == nil && (odd || !found):
		return Outcome{}, &Error{Code: CodeResult, Message: messageNoResult}
	case malformed(err):
		return Outcome{}, &Error{Code: CodeResult, Message: messageResultStrict, Cause: err}
	case err != nil:
		return Outcome{}, err
	default:
		return o, nil
	}
}

var errNoObject = errors.New("the text is no JSON object")

// member is a member of a JSON object: its name as it is written between the quotes, and the
// text of its value with the kind that this begins with.
type member struct {
	name, value []byte
	kind        jsonval.Kind
}

// is reports whether the member is called name. A name can be as long as the text that it
// stands in, so none is copied.
func (m *member) is(name string) bool { return jsonval.TextIs(m.name, name) }

// members calls each for the members of the JSON object in text. Its error is
// errNoObject for another value than an object, that of the scanner, or that of m, which
// holds the names that the scanner has in mind while it reads.
func members(text []byte, m Memory, each func(v *member)) error {
	s := jsonval.NewScanner(text, jsonval.ScanOptions{Budget: m})
	defer s.Reset(nil, jsonval.ScanOptions{})
	open, err := s.Next()
	if err != nil {
		return err
	}
	if open.Kind != jsonval.KindObjectStart {
		return errNoObject
	}
	for {
		name, err := s.Next()
		if err != nil {
			return err
		}
		if name.Kind == jsonval.KindObjectEnd {
			return afterEnd(s)
		}
		first, err := s.Next()
		if err == nil {
			err = skipValue(s, first)
		}
		if err != nil {
			return err
		}
		each(&member{name: within(text[name.Offset:name.End]), value: text[first.Offset:s.Offset()], kind: first.Kind})
	}
}
