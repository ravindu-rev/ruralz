// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pdk

import (
	"strconv"

	"github.com/ravindu-rev/ruralz/sdk/go/abi"
)

// Error is a Host Function's negative result.
type Error struct {
	// Code is the ABI error.
	Code abi.Err
}

// Error describes the code.
func (e *Error) Error() string {
	switch e.Code {
	case abi.ErrAbsent:
		return "ruralz: absent"
	case abi.ErrPhase:
		return "ruralz: not valid in this Phase"
	case abi.ErrBudget:
		return "ruralz: budget exhausted"
	case abi.ErrLimit:
		return "ruralz: limit reached"
	case abi.ErrUnavailable:
		return "ruralz: unavailable"
	case abi.ErrInvalid:
		return "ruralz: invalid argument"
	case abi.ErrDenied:
		return "ruralz: Capability not granted"
	default:
		return "ruralz: error " + strconv.Itoa(int(e.Code))
	}
}

// Is matches two Errors of one code, so errors.Is(err, ErrAbsent) holds.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	return ok && t.Code == e.Code
}

// Sticky reports whether the error ends the Phase call: after ErrPhase,
// ErrBudget or ErrDenied the host fails it with RZ-PLG-006 whatever the
// guest returns.
func (e *Error) Sticky() bool {
	return e.Code == abi.ErrPhase || e.Code == abi.ErrBudget || e.Code == abi.ErrDenied
}

// The ABI errors, for errors.Is.
var (
	ErrAbsent      = &Error{Code: abi.ErrAbsent}
	ErrPhase       = &Error{Code: abi.ErrPhase}
	ErrBudget      = &Error{Code: abi.ErrBudget}
	ErrLimit       = &Error{Code: abi.ErrLimit}
	ErrUnavailable = &Error{Code: abi.ErrUnavailable}
	ErrInvalid     = &Error{Code: abi.ErrInvalid}
	ErrDenied      = &Error{Code: abi.ErrDenied}
)

// errOf returns the Error of a negative result, nil otherwise.
func errOf(r int32) error {
	if r >= 0 {
		return nil
	}
	return &Error{Code: abi.Err(r)}
}
