// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstreamcred

import (
	"errors"
	"net"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// failure is an error of a Source with the reason that its fetch counts as.
type failure struct {
	error
	reason int
}

// Unwrap returns the error itself.
func (f *failure) Unwrap() error { return f.error }

// Failure returns err as the failure of a fetch for reason, an emit.Refresh*
// value (Holder.Reasons). It reads as err does.
func Failure(reason int, err error) error { return &failure{error: err, reason: reason} }

// ReasonOfStatus returns the reason of a fetch that an endpoint answered with
// status, any but the 200 that the Sources ask for: denied for a client error,
// unavailable for a server error and where the endpoint asks for another try
// later, and invalid for a status that answers no such request.
func ReasonOfStatus(status int) int {
	switch {
	case status == http.StatusRequestTimeout, status == http.StatusTooManyRequests, status >= http.StatusInternalServerError:
		return emit.RefreshUnavailable
	case status >= http.StatusBadRequest:
		return emit.RefreshDenied
	default:
		return emit.RefreshInvalid
	}
}

// reasonOf returns the reason of a failed fetch: the one that its Source gave
// (Failure), or what kept the request from its answer. Without either it is
// connect, as for an address that does not resolve or that the egress guard
// refuses, a certificate that does not verify and a connection that breaks.
func reasonOf(err error) int {
	if f, ok := errors.AsType[*failure](err); ok {
		return f.reason
	}
	if errors.Is(err, egress.ErrRedirect) || errors.Is(err, egress.ErrBodyTooLarge) {
		return emit.RefreshInvalid
	}
	if t, ok := errors.AsType[net.Error](err); ok && t.Timeout() {
		return emit.RefreshTimeout
	}
	return emit.RefreshConnect
}
