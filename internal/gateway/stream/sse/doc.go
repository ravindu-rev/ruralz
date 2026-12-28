// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package sse reads and writes the text/event-stream format
// (https://html.spec.whatwg.org/multipage/server-sent-events.html) for the
// streams of internal/gateway/stream.
//
//   - Splitter cuts a stream into its events as the bytes arrive, whatever
//     line endings they use and wherever a read cuts them. A chunk is an
//     event's own bytes, from its first field line to the blank line that
//     ends it, comments between its lines included. The byte order mark,
//     comments and blank lines between events are plain pieces, forwarded as
//     soon as they arrive, so a comment that keeps the connection busy does.
//     A line that ends in CR ends the event there and then: an LF that
//     arrives later belongs to it and follows as a plain piece.
//   - Source passes the events of an Upstream's response through
//     (docs/architecture/07-multi-protocol.md "Server-Sent Events").
//   - Parse reads the fields of an event and Event.Append writes one, for a
//     protocol that carries its messages in events: a model provider's
//     dialect, or the events of a GraphQL subscription.
//   - Position follows a stream that is copied without being read, only far
//     enough to end it: AppendError and Position.AppendRetry write the error
//     event and the retry hint of "Termination per protocol" there.
//
// An event is only complete with its blank line, and a client drops what it
// has of an incomplete one when the stream ends. So nothing here ever adds a
// blank line behind a cut event: its client would take the cut data for
// whole. An error event needs a place between two events, and a stream cut
// anywhere else is cut for the client too; a retry field is read line by
// line and needs none.
package sse
