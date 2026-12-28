// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"errors"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// codeInvalid is the code of every request the decoder, the editor and the
// façade refuse (docs/architecture/06-ai-llm-gateway.md "RZ-AI error
// codes").
const codeInvalid = "RZ-AI-002"

// Refusal is a request the Node sends to no provider, because it is
// invalid, ambiguous, not allowed or not translatable. errcode.CodeOf finds
// its code, RZ-AI-002.
type Refusal struct {
	// Field says what the refusal is about: a path into the body such as
	// messages[2].content[0].image_url, or path, method, query or
	// header.<name>. It holds names of the API and positions only, and * for
	// a member name that is not plain, so it is safe to log.
	Field string
	// Reason completes the sentence "<field> ...". It is fixed text and
	// never quotes the request.
	Reason string
	// Err is the cause, or nil.
	Err error
}

// Error returns the code, the sentence of Detail and the cause.
func (r *Refusal) Error() string {
	s := codeInvalid + ": " + r.Detail()
	if r.Err != nil {
		s += ": " + r.Err.Error()
	}
	return s
}

// Detail returns the sentence that Field and Reason make, for the client: it is
// the detail of the problem document that answers the request.
func (r *Refusal) Detail() string {
	if r.Field == "" {
		return "the body " + r.Reason
	}
	return r.Field + " " + r.Reason
}

// Unwrap returns the refusal's code around its cause.
func (r *Refusal) Unwrap() error { return errcode.Wrap(codeInvalid, r.Err) }

// refuse returns a Refusal without a cause.
func refuse(field, reason string) error { return &Refusal{Field: field, Reason: reason} }

// Refuse returns the Refusal of a request whose field a provider cannot be
// asked for. Reason completes the sentence "<field> ...", is fixed text and
// never quotes the request.
func Refuse(field, reason string) error { return refuse(field, reason) }

// refuseBody turns a failure to read a body into a Refusal. A body over
// its cost budget is no refusal: the error matches jsonval.ErrTooLarge, and
// the caller answers it as any body that is too large.
func refuseBody(err error) error {
	if errors.Is(err, jsonval.ErrTooLarge) {
		return err
	}
	return &Refusal{Reason: "is not strict JSON", Err: err}
}
