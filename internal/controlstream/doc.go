// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package controlstream is both ends of the Control Stream's transport
// (docs/architecture/04-control-plane-and-gitops.md "Control Stream",
// ADR-0007): ruralz.control.v1.ControlStream on connect in gRPC mode, over
// HTTP/2 and TLS 1.3 on port 8091.
//
// NewHandler serves it for Ruralz Control: it bounds messages, takes a
// Node's identity from its verified client certificate alone, and turns a
// Handler's RZ-CP errors into connect errors with an ErrorDetail. Client
// dials it for a Node: the server is trusted by the pinned server CA
// alone, every stream has a connection of its own, so a redial reaches
// whichever replica the address resolves to, and an error detail comes
// back as the RZ code it names.
//
// What the messages mean, Snapshots, Deltas, ACKs, fencing and heartbeats,
// belongs to the two sides that import this package. It holds the bounds
// they share, the redial backoff and the conversions between wire fields
// and signed objects.
package controlstream
