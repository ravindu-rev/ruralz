// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package session is a Control-mode Node's end of the Control Stream
// (docs/architecture/04-control-plane-and-gitops.md "Control Stream",
// docs/adr/0007-control-stream-protocol.md): the configuration source of
// RURALZ_CONFIG=ruralz-control://HOST:8091. It enrolls the Node, dials and
// redials, takes the Revisions, trust and revocations Ruralz Control sends,
// and answers and reports what became of them. The Node keeps serving, and
// stays ready, whatever the stream does.
//
// # Who dials
//
// Only the process that holds the data directory lock dials. The holder
// from start calls Start before it binds its admin port. A Zero-Downtime
// Upgrade's successor starts when the loader calls Run, once it took the
// lock: it reads the identity again, which the process before it may have
// renewed. A Session that has not started answers Load at once with
// source.ErrUnavailable, so a successor without a candidate boots
// Last-Known-Good.
//
// # Goroutines
//
// Serve owns every goroutine until its context ends or Stop:
//
//   - one dials, reads the stream it opened, and waits between dials;
//   - one per stream sends: the answers waiting in a bounded queue, a
//     Heartbeat every interval, and the certificate's renewal;
//   - one takes the latest TrustUpdate and the latest Snapshot or Delta to
//     the enrollment Store and the loader, one at a time;
//   - one applies revocation updates, so a Snapshot never delays them;
//   - one enrolls the Node, at first and whenever Ruralz Control refuses
//     its identity, while the others keep going.
//
// # Deliveries
//
// A Snapshot is assembled within the Node's source size limit, a Delta
// applied to the active content it names. The signed objects are verified
// and their sequences accepted before the content is hashed and offered to
// the loader, which answers with an Ack once the Revision is active, or a
// Nack. An answer goes to the stream the message arrived on, and to none
// once that ended: the next Hello names the active digest and its
// assignment, which is the same answer.
//
// # Detached
//
// The Node is attached from the first message Ruralz Control sends on a
// stream until that stream ends, and detached otherwise: a degraded state,
// raised once the boot wait of a starting Node ended, with its first
// delivery or without one.
package session
