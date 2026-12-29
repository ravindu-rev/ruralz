// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"errors"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket/handshake"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/problem"
)

// dialect is one of the two protocols that the sessions of clients speak
// (docs/architecture/07-multi-protocol.md "Messages of a session").
type dialect struct {
	// start and stop are the types of the messages with which a client begins an
	// operation and lets go of it, and result is that of a message with a result.
	start, stop, result string
	// legacy is set for graphql-ws, the older one: it goes on where the other closes the
	// connection, and its error message has one error.
	legacy bool
}

// dialectOf returns the dialect of a session with this subprotocol. ok is false for one
// that is no protocol of GraphQL, or none.
func dialectOf(subprotocol string) (d dialect, ok bool) {
	switch subprotocol {
	case handshake.GraphQL:
		return dialect{start: gql.MessageSubscribe, stop: gql.MessageComplete, result: gql.MessageNext}, true
	case handshake.GraphQLLegacy:
		return dialect{start: gql.MessageStart, stop: gql.MessageStop, result: gql.MessageData, legacy: true}, true
	default:
		return dialect{}, false
	}
}

// spoken returns the first of the subprotocols that a client with the header section h
// offers and that the Node speaks, "" for none: a client names first what it likes most.
func spoken(h http.Header) string {
	for p := range handshake.Tokens(h, handshake.FieldProtocol) {
		if _, ok := dialectOf(p); ok {
			return p
		}
	}
	return ""
}

// words is one message to a client, in parts that lie one behind the other: a result is
// written from where it is.
type words [][]byte

// message returns the words of the type typ for the operation id, "" for none, whose
// payload has these parts.
func message(typ, id string, payload ...[]byte) words {
	w := make(words, 0, len(payload)+2)
	w = append(w, (&gql.Message{Type: typ, ID: id}).AppendHead(nil))
	return append(append(w, payload...), []byte(gql.MessageTail))
}

// complete returns the words that say that the operation id is over.
func (d dialect) complete(id string) words {
	return words{(&gql.Message{Type: gql.MessageComplete, ID: id}).Append(nil)}
}

// sign returns the message without content that a client gets in a silence.
func (d dialect) sign() words {
	typ := gql.MessagePing
	if d.legacy {
		typ = gql.MessageKeepAlive
	}
	return words{(&gql.Message{Type: typ}).Append(nil)}
}

// refused returns the messages that end the operation id for the reason r. The error of
// graphql-ws is for an operation that did not run or broke off, and has one error. What
// says that a service or the persisted queries protocol gave no data, and refuses
// nothing, is a result there.
func (d dialect) refused(id string, r refusal) []words {
	switch {
	case !d.legacy:
		return []words{message(gql.MessageError, id, r.list)}
	case r.code != "":
		return []words{message(gql.MessageError, id, gql.FirstOf(r.list))}
	default:
		return []words{message(d.result, id, []byte(`{"errors":`), r.list, []byte("}")), d.complete(id)}
	}
}

// size returns what the messages of the operation id take at the most that the Node may have at
// a time, each with the id in it: how a message with a result begins, and what refused
// returns.
func (d dialect) size(id string) int64 {
	messages := int64(2)
	if d.legacy {
		messages = 3
	}
	return messages * sizeOf(id)
}

// sizeOf returns what one message for the operation id takes at the most beside its payload.
func sizeOf(id string) int64 {
	// No type is longer that a message to a client may have.
	return (&gql.Message{Type: gql.MessageRefused, ID: id}).HeadSize()
}

// mistaken returns what a client of graphql-ws gets for a message that its protocol does
// not know, for the operation id or for none. The text of why is fixed.
func mistaken(id string, why error) words {
	typ := gql.MessageError
	if id == "" {
		typ = gql.MessageRefused
	}
	return message(typ, id, (&gql.Error{Message: why.Error()}).Append(nil))
}

// refusal is why an operation has no result, or none any more: what its client is told,
// and what the records of the Node say.
type refusal struct {
	// list is the JSON text of the errors, a list of one or more.
	list []byte
	// status is that of the response which the refusal would be before commit, and code its
	// RZ code, "" where nothing failed.
	status int
	code   string
}

// denied is the error of an operation that a Policy has refused in words of its own.
type denied struct{ refusal }

// Error implements error.
func (*denied) Error() string { return "graphql: a Policy has refused the operation" }

// refusing returns the refusal with the one error e.
func refusing(e *gql.Error, status int, code string) refusal {
	return refusal{list: append(e.Append([]byte("[")), ']'), status: status, code: code}
}

// refusal returns that of an operation that err has ended. An *Error of internal/graphql
// says what the client is told. Any other has the title of its code, and one without a
// code is a fault, but for a spent buffer budget.
func (f *feeds) refusal(err error) refusal {
	if d := (*denied)(nil); errors.As(err, &d) {
		return d.refusal
	}
	if e := (*gql.Error)(nil); errors.As(err, &e) {
		return refusing(e, e.Status(), e.Registered())
	}
	code, coded := errcode.CodeOf(err)
	switch {
	case coded:
	case errors.Is(err, filter.ErrBudget):
		code = body.CodeBudget
	default:
		code = codeFault
	}
	status := f.statusOf(code)
	return refusing(&gql.Error{Code: code, Message: problem.Title(code, status)}, status, code)
}

// answerOf returns what gen says to the client of an operation, the response with which a
// Policy has ended that: the result with data that it may have, or why there is none. The
// latter has the errors of a GraphQL result, else the title of the response and its
// detail. m is the memory to read it with.
func answerOf(gen *filter.Response, m gql.Memory) ([]byte, error) {
	o, err := gql.ReadOutcome(gen.Body, m)
	switch none := (*gql.Error)(nil); {
	case err == nil && o.Data:
		return gen.Body, nil
	case err == nil && o.Errors != nil:
		return nil, &denied{refusal{list: o.Errors, status: gen.Status, code: gen.Code}}
	case err != nil && !errors.As(err, &none):
		return nil, err
	}
	e := &gql.Error{Code: gen.Code, Message: problem.Title(gen.Code, gen.Status)}
	if gen.Status/100 == 2 {
		e.Message = "a Policy has answered with something else than a GraphQL result"
	}
	if gen.Detail != "" {
		e.Message += ": " + gen.Detail
	}
	return nil, &denied{refusing(e, gen.Status, gen.Code)}
}
