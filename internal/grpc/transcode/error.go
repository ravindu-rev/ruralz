// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transcode

import (
	"errors"
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/grpc/message"
)

// The errors of a call that no rule maps. They carry no RZ code: a method that
// cannot be called this way is not there for the client.
var (
	// ErrStreams is the error of a method that is not unary.
	ErrStreams = errors.New("the method streams, and only a unary call has an HTTP form")
	// ErrNoRule is the error of a method that has no rule to be sent by, and of
	// a rule of another descriptor set.
	ErrNoRule = errors.New("the descriptor set has no google.api.http rule for the call")
)

// Error says in one sentence why an HTTP message does not fit its rule, where
// no field of the protobuf message is at fault. It never holds a value of the
// message.
type Error struct {
	// Msg is the sentence.
	Msg string
}

// Error returns the sentence.
func (e *Error) Error() string { return e.Msg }

// fault returns an [Error].
func fault(format string, args ...any) error { return &Error{Msg: fmt.Sprintf(format, args...)} }

// RequestError puts err, the [message.Error] or the [Error] of the message of a
// request, under the code that the client gets for it: RZ-RT-028 for a text
// that is not strict JSON, RZ-RT-003 for a message over the limit, and
// RZ-RT-029 for all else that keeps the request from being the message of the
// call, in either direction. Another error, such as [message.Unplaced], for
// which a Policy is at fault, and one that has a code come back as they are.
func RequestError(err error) error {
	return coded(err, "RZ-RT-028", "RZ-RT-003", "RZ-RT-029")
}

// ReplyError puts err, the [message.Error] or the [Error] of the message of a
// reply, under the code that the client gets for it: RZ-UP-010 for a message
// over the limit, and RZ-UP-004 for all else, an Upstream that breaks the
// protocol. Other errors are those of [RequestError].
func ReplyError(err error) error {
	return coded(err, "RZ-UP-004", "RZ-UP-010", "RZ-UP-004")
}

// coded puts err under the code for its kind.
func coded(err error, notJSON, tooLarge, other string) error {
	if err == nil {
		return nil
	}
	if _, ok := errcode.CodeOf(err); ok {
		return err
	}
	var of *message.Error
	if errors.As(err, &of) {
		switch of.Kind {
		case message.NotJSON:
			return errcode.Wrap(notJSON, err)
		case message.TooLarge:
			return errcode.Wrap(tooLarge, err)
		case message.Unplaced:
			return err
		default:
			return errcode.Wrap(other, err)
		}
	}
	if own := (*Error)(nil); errors.As(err, &own) {
		return errcode.Wrap(other, err)
	}
	return err
}
