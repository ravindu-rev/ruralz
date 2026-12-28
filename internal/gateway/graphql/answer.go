// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"errors"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
)

// codeFault is a request that a fault of the Node keeps from being served.
const codeFault = "RZ-RT-025"

// Refusal returns the response to a request that err, met before a leg starts,
// keeps from its Upstream. An *Error of internal/graphql is a GraphQL result with
// that one error, in the media type that a client with these Accept fields takes
// (docs/architecture/07-multi-protocol.md "Depth, complexity and persisted
// queries"). Any other says nothing about the operation and gets a problem
// document: RZ-RT-004 for a spent buffer budget, else that of a fault.
func Refusal(accept []string, err error) *filter.Response {
	var e *gql.Error
	if errors.As(err, &e) {
		status, h, b := e.Answer(accept)
		return &filter.Response{Status: status, Header: h, Body: b, Code: e.Registered()}
	}
	if errors.Is(err, filter.ErrBudget) {
		return &filter.Response{Status: http.StatusServiceUnavailable, Code: body.CodeBudget}
	}
	return &filter.Response{Status: http.StatusInternalServerError, Code: codeFault}
}
