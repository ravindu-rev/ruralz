// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package eventsource keeps the event sources of a Node
// (docs/architecture/07-multi-protocol.md "Topic ingress"). Its Engine has one
// consumer for each source of the active Revision, and does everything for a message
// that lies between its broker and the request which the message becomes:
//
//   - The source (source.go) decides which consumer there is: what a Hot Reload, a
//     secret with a new value, a broker that is away, a lack of memory and the Drain
//     mean for it. One goroutine for each source does that beside the activation of a
//     Revision, which waits for none of them.
//   - A consumer (consumer.go) is a client of a broker with what it has of the Node: a
//     lease of the way to the brokers, and for Kafka the memory that it fetches into.
//     All of that goes back when it has closed.
//   - The message (message.go) is tried as often as its source says. It waits while the
//     Node or an Upstream has no room for it, and ends confirmed, as a dead letter,
//     skipped, or back at its broker.
//   - Who asks from outside gets what these three leave for that: how many messages wait
//     at each broker (measure.go), and a view of each source with the message at which it
//     stands still (view.go). Neither asks a broker, nor makes a message wait.
//
// A consumer is an ingress.Consumer of the client of its broker, an attempt is a request
// that the ingress.Runner runs, and a dead letter a publish by ingress.Letters.
package eventsource
