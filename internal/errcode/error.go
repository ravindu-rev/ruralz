// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package errcode

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// Error is an error that carries a registered RZ code. Every layer wraps
// client-facing failures in it (directly or through %w), so the code
// survives to the problem writer, the diagnostics and the metrics.
type Error struct {
	// Code is a registered RZ-<AREA>-<NNN> code.
	Code string
	// Err is the cause; it is logged and never sent to a client.
	Err error
}

// Error returns "<code>: <cause>".
func (e *Error) Error() string {
	if e.Err == nil {
		return e.Code
	}
	return e.Code + ": " + e.Err.Error()
}

// Unwrap returns the cause.
func (e *Error) Unwrap() error { return e.Err }

// Is matches the target of Has. errors.Is calls it for every other target too, on
// paths that must not allocate, as errors.As would.
func (e *Error) Is(target error) bool {
	c, ok := target.(hasCode)
	return ok && string(c) == e.Code
}

// hasCode is an error that every Error of its code matches.
type hasCode string

// Error returns the code.
func (c hasCode) Error() string { return string(c) }

// Wrap annotates err with code. A nil err still yields an error, so callers
// can report a code without a cause.
func Wrap(code string, err error) error { return &Error{Code: code, Err: err} }

// Errorf returns an Error whose cause is fmt.Errorf(format, args...).
func Errorf(code, format string, args ...any) error {
	return &Error{Code: code, Err: fmt.Errorf(format, args...)}
}

// CodeOf returns the code of the outermost Error in err's chain.
func CodeOf(err error) (string, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e.Code, true
	}
	return "", false
}

// Has reports whether any Error that err wraps has code. CodeOf returns the
// outermost one alone, and a cause may have a code of its own under it.
func Has(err error, code string) bool { return errors.Is(err, hasCode(code)) }

// Status returns the registered HTTP status of code, or 0 when the code
// has none or is unknown. Callers on the request path resolve statuses at
// snapshot compile time, or once with Statuses, because Lookup builds the
// registry per call.
func Status(code string) int {
	c, ok := Lookup(code)
	if !ok {
		return 0
	}
	return c.Status
}

// beforeCommit follows the status in the registered note of a code whose
// status holds only before commit, as in "503 before commit; stream ended
// after".
const beforeCommit = " before commit"

// Statuses returns the HTTP status of a response with each registered code: its
// registered one, the one its row names before commit, or 502 for a code without
// either, such as RZ-UP-009, which only says that an Upstream's response did not
// pass. It builds the registry, so whoever answers requests calls it once.
func Statuses() map[string]int {
	all := All()
	m := make(map[string]int, len(all))
	for _, c := range all {
		m[c.ID] = http.StatusBadGateway
		if c.Status != 0 {
			m[c.ID] = c.Status
		} else if note, _, ok := strings.Cut(c.StatusNote, beforeCommit); ok {
			if s, err := strconv.Atoi(note); err == nil {
				m[c.ID] = s
			}
		}
	}
	return m
}
