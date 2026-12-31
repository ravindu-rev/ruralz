// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"errors"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
)

// codeFault is a request that a fault of the Node keeps from being served.
const codeFault = "RZ-RT-025"

// Refusal returns the response to a request that err, met before a leg starts,
// keeps from its Upstream. An *Error of internal/graphql is a GraphQL result with
// that one error, in the media type that a client with these Accept fields takes
// (docs/architecture/07-multi-protocol.md "Depth, complexity and persisted
// queries"), and goes out in an event stream to one that takes nothing else (InEvents).
// Any other says nothing about the operation and gets a problem document: RZ-RT-004 for
// a spent buffer budget, else that of a fault.
func Refusal(accept []string, err error) *filter.Response {
	var e *gql.Error
	if errors.As(err, &e) {
		status, h, b := e.Answer(accept)
		return &filter.Response{Status: status, Header: h, Body: b, Code: e.Registered(), Words: true}
	}
	if errors.Is(err, filter.ErrBudget) {
		return &filter.Response{Status: http.StatusServiceUnavailable, Code: body.CodeBudget}
	}
	return &filter.Response{Status: http.StatusInternalServerError, Code: codeFault}
}

// inWords returns the response to the request of o in the place of the result that err
// keeps from it: in the words of GraphQL for an *Error of internal/graphql, beside what the
// access record says of the leg that has failed. Any other error is returned with its code,
// for the problem document of that.
func inWords(o *snapshot.Outbound, err error) (*snapshot.UpstreamResponse, error) {
	if e := (*gql.Error)(nil); !errors.As(err, &e) {
		return nil, coded(err)
	}
	refused := Refusal(o.X.Header()["Accept"], err)
	u := &snapshot.UpstreamResponse{Status: refused.Status, Generated: refused}
	if le := (*upstream.LegError)(nil); errors.As(err, &le) {
		u.Upstream, u.Endpoint, u.Attempts = le.Upstream, le.Endpoint, le.Attempts
	}
	return u, nil
}
