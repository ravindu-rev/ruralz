// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package httprule

import (
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
)

// Error says in one sentence why a google.api.http annotation cannot be used.
// This package returns it under [descriptor.CodeUnusable].
type Error struct {
	// Method is the full name of the method that carries the annotation, or
	// "" for a template that belongs to none.
	Method string
	// Msg is the sentence, in lower case and without a period. It names the
	// method.
	Msg string
	// Hint says how to repair the annotation, or is "".
	Hint string
}

// Error returns the sentence.
func (e *Error) Error() string { return e.Msg }

// where names the binding that a message is about.
type where struct {
	method *descriptor.Method
	// additional is the number of the entry of additional_bindings, from 1,
	// or 0 for the rule itself.
	additional int
}

// String returns the start of a sentence about the binding.
func (w where) String() string {
	name := descriptor.Quote(w.method.FullName())
	if w.additional > 0 {
		return fmt.Sprintf("entry %d of the additional_bindings of method %s", w.additional, name)
	}
	return "the google.api.http rule of method " + name
}

// fail returns the *Error of the binding under its code.
func (w where) fail(format string, args ...any) error {
	return w.failHint("", format, args...)
}

// failHint is fail with a hint.
func (w where) failHint(hint, format string, args ...any) error {
	return errcode.Wrap(descriptor.CodeUnusable, &Error{
		Method: w.method.FullName(),
		Msg:    w.String() + " " + fmt.Sprintf(format, args...),
		Hint:   hint,
	})
}
