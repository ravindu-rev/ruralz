// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"errors"
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/grpc/message"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
)

// RZ codes of what the Server itself answers a call with.
const (
	// codeNoProcedure is the answer to a call that nothing behind the Route can
	// serve: UNIMPLEMENTED.
	codeNoProcedure = "RZ-RT-001"
	// codeBudget is the answer to a call whose reply finds no room in the buffer
	// budget: UNAVAILABLE.
	codeBudget = "RZ-RT-004"
	// codeTimeout is the end of a call whose time was over before its leg began:
	// DEADLINE_EXCEEDED.
	codeTimeout = "RZ-RT-007"
	// codeUndecided is the answer when a Policy answers the call itself with what
	// is no message of its method: UNAVAILABLE.
	codeUndecided = "RZ-RT-011"
	// codeMalformed is the answer to a call that breaks its protocol:
	// INVALID_ARGUMENT.
	codeMalformed = "RZ-RT-017"
	// codeFault ends a stream after a fault of the Node: INTERNAL.
	codeFault = "RZ-RT-025"
	// codeUpstreamTimeout ends a stream whose time is over: DEADLINE_EXCEEDED.
	codeUpstreamTimeout = "RZ-UP-003"
)

// fault is an error with an RZ code that says to the client what is wrong with
// its call.
type fault struct {
	err    error
	detail string
}

var _ snapshot.Explained = (*fault)(nil)

// Error implements error.
func (f *fault) Error() string { return f.err.Error() }

// Unwrap returns the error with the code.
func (f *fault) Unwrap() error { return f.err }

// Detail implements snapshot.Explained.
func (f *fault) Detail() string { return f.detail }

// refusal returns the fault of a call that ends with code and detail.
func refusal(code, detail string) error {
	return &fault{errcode.Errorf(code, "grpc: %s", detail), detail}
}

// unserved is the fault of a call that no procedure behind the Route takes.
func unserved(detail string) error { return refusal(codeNoProcedure, detail) }

// explained returns err, that of a conversion between a message and one of its other
// forms, as whoever converts reports it: under the RZ code that coded puts it under,
// and with what the client may read of it, since neither error of the conversions
// holds a value of the message. That of a result over its limit wraps
// filter.ErrTooLarge as well. Any other error comes back as it is.
func explained(err error, coded func(error) error) error {
	var of *message.Error
	if errors.As(err, &of) {
		err = coded(err)
		if of.Kind == message.TooLarge {
			code, _ := errcode.CodeOf(err)
			err = errcode.Wrap(code, fmt.Errorf("%w: %w", filter.ErrTooLarge, of))
		}
		return &fault{err, of.Error()}
	}
	var misfit *transcode.Error
	if errors.As(err, &misfit) {
		return &fault{coded(err), misfit.Error()}
	}
	return err
}

// malformed is the fault of a call that breaks its protocol.
func malformed(detail string) error { return refusal(codeMalformed, detail) }

// detailOf returns what err says for the client to read, "" when it says nothing
// for it.
func detailOf(err error) string {
	var e snapshot.Explained
	if errors.As(err, &e) {
		return e.Detail()
	}
	return ""
}

// Why the time of a stream ends before that of its request.
var (
	// errAway is the cause for a stream that the Node asks to end.
	errAway = errors.New("grpc: the stream has to go away")
	// errBroken is the cause for a stream whose client broke its request off.
	errBroken = errors.New("grpc: the client broke its request off")
	// errOver is the cause for a stream that is over.
	errOver = errors.New("grpc: the call is over")
	// errPanic is the cause for a stream whose pump panicked.
	errPanic = errors.New("grpc: a panic ended the stream")
	// errUnsent is the end of a stream whose client takes no more.
	errUnsent = errors.New("grpc: the client takes no more messages")
)

// broken returns the cause for a request whose body failed with err.
func broken(err error) error { return fmt.Errorf("%w: %w", errBroken, err) }
