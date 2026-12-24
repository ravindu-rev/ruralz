// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstream

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
)

// The RZ-CP codes of Enroll and Stream errors.
const (
	// CodeToken is RZ-CP-001: the Enrollment token is rejected, for any
	// reason.
	CodeToken = "RZ-CP-001" //nolint:gosec // G101: an error code.
	// CodeNodeTaken is RZ-CP-002: node.id taken, since it is enrolled
	// already or a newer stream of it superseded this one.
	CodeNodeTaken = "RZ-CP-002"
	// CodeIdentity is RZ-CP-003: the Node identity is unknown, revoked or
	// expired; the Node enrolls again.
	CodeIdentity = "RZ-CP-003"
	// CodeNoLeader is RZ-CP-004: no quorum, leader or lease.
	CodeNoLeader = "RZ-CP-004"
	// CodeShed is RZ-CP-010: shed; retry later.
	CodeShed = "RZ-CP-010"
)

// grpcCode returns the one gRPC code of an RZ-CP code.
func grpcCode(code string) connect.Code {
	switch code {
	case CodeToken:
		return connect.CodeUnauthenticated
	case CodeNodeTaken:
		return connect.CodeAlreadyExists
	case CodeIdentity:
		return connect.CodePermissionDenied
	case CodeNoLeader, CodeShed:
		return connect.CodeUnavailable
	}
	return connect.CodeInternal
}

// StatusOf returns the name of the gRPC status code that a Handler's error
// reaches the Node with, OK for none.
func StatusOf(err error) string {
	if err == nil {
		return "OK"
	}
	code := connect.CodeOf(toWire(err))
	if code == connect.CodeCanceled {
		return "CANCELLED" //nolint:misspell // gRPC spells it with two letters l.
	}
	return strings.ToUpper(code.String())
}

// toWire returns the connect error of a Handler's error: its RZ code's gRPC
// code with an ErrorDetail, or InvalidArgument for ErrMalformed, a message
// that does not have its documented form. Any other error without a code
// keeps its text on this side: that of a context that ended, as when the
// Node went away, reads as canceled or as a deadline exceeded, the rest as
// an internal error. One that is a connect error already passes unchanged.
func toWire(err error) error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return err
	}
	code, ok := errcode.CodeOf(err)
	if !ok {
		switch {
		case errors.Is(err, ErrMalformed):
			return connect.NewError(connect.CodeInvalidArgument, err)
		case errors.Is(err, context.Canceled):
			return connect.NewError(connect.CodeCanceled, context.Canceled)
		case errors.Is(err, context.DeadlineExceeded):
			return connect.NewError(connect.CodeDeadlineExceeded, context.DeadlineExceeded)
		}
		return connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
	ce = connect.NewError(grpcCode(code), err)
	if d, derr := connect.NewErrorDetail(&controlv1.ErrorDetail{Code: code, Detail: detailOf(err)}); derr == nil {
		ce.AddDetail(d)
	}
	return ce
}

// detailOf returns an error's text without the code errcode writes first.
func detailOf(err error) string {
	var e *errcode.Error
	if errors.As(err, &e) && e.Err != nil {
		return e.Err.Error()
	}
	return err.Error()
}

// fromWire returns a call's error as a Node reads it: an ErrorDetail with a
// registered RZ code becomes that code's error, any other error stays.
func fromWire(err error) error {
	var ce *connect.Error
	if !errors.As(err, &ce) {
		return err
	}
	for _, d := range ce.Details() {
		v, derr := d.Value()
		if derr != nil {
			continue
		}
		detail, ok := v.(*controlv1.ErrorDetail)
		if !ok {
			continue
		}
		if _, known := errcode.Lookup(detail.GetCode()); known {
			return errcode.Wrap(detail.GetCode(), errors.New(detail.GetDetail()))
		}
	}
	return fmt.Errorf("controlstream: %w", err)
}
