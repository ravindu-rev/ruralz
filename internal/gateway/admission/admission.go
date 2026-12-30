// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package admission bounds what a Node admits before any routing work: the
// in-flight units every request (and every parallel composition step, request
// to a GraphQL subgraph and GraphQL operation on a session) holds, the share of
// them that streams and sessions may hold, the pre-routing responses written at
// once, and the client connections open across all client listeners
// (docs/architecture/03-data-plane.md "Bounded resources"). During an
// in-place handover each ceiling is lowered by the usage the other process
// reports ("In-place handover" in
// docs/operations/02-zero-downtime-upgrades-and-hot-reload.md).
//
// Every ceiling is fixed: there is no adaptive limiter.
// The request path uses only atomics; the connection limiter blocks the
// accept loop (never a request goroutine) behind a mutex, and only an
// accept loop holding a TCP connection waits for a slot: a QUIC connection
// takes its slots at once or is refused.
package admission

import (
	"errors"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// Ceilings (all target values of docs/architecture/03-data-plane.md
// "Bounded resources").
const (
	// DefaultUnits is the Node in-flight unit ceiling.
	DefaultUnits = 20_000
	// DefaultPreRouting is the number of pre-routing responses written at
	// once.
	DefaultPreRouting = 2_000
	// DefaultConnections is the Node-wide client connection ceiling across
	// all client listeners.
	DefaultConnections = 20_000
	// QUICSlots is how many slots of DefaultConnections one QUIC connection
	// takes. Its worst case is about 23 MiB, 40 × the 592 KiB of an HTTP/2
	// connection: 9.25 MiB of requests, and 14.5 MB of responses that its
	// client has not acknowledged. So at most 500 are open.
	QUICSlots = 40
	// AdminConnections is the admin listener's own connection ceiling; the
	// admin listener is not counted against DefaultConnections.
	AdminConnections = 256
	// PreRoutingWriteTimeout is the write deadline of a pre-routing
	// response.
	PreRoutingWriteTimeout = 5 * time.Second
	// PreRoutingReadTimeout is how long a pre-routing response lets the
	// client send the rest of its request. It is the shorter of the two, so
	// that a client too slow for it still gets the response.
	PreRoutingReadTimeout = 4 * time.Second
)

// CodeFull is the RZ code of a request rejected because the in-flight
// ceiling, or for a long-lived operation its share of it, is full: 503,
// written at once and never queued.
const CodeFull = "RZ-RT-005"

// ErrFull reports a full in-flight ceiling; errcode.CodeOf returns CodeFull.
// Callers that take units for parallel composition steps, or for requests to
// GraphQL subgraphs, return it.
var ErrFull = errcode.Wrap(CodeFull, errors.New("admission: in-flight ceiling is full"))

// effective returns limit lowered by external, never below zero.
func effective(limit, external int64) int64 {
	return max(0, limit-max(0, external))
}
