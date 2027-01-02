// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package nats publishes the messages of a Node to NATS, and reads the streams of
// its event sources (docs/architecture/07-multi-protocol.md "Kafka, NATS JetStream
// and MQTT"). It is the only package that imports the libraries of NATS.
//
// # Connection
//
// A client, one that publishes as well as one that reads, has one connection, with
// the name ruralz-<node.id>, to one server of the cluster. The library nats.go
// signs in on it, reads it and answers its pings. What the Node sends goes out
// beneath the library, over package wire, which also decides when to connect again;
// the library never does. A request for messages alone goes out through the library,
// behind the subscription that brings them.
//
// A server says its INFO before TLS begins, or takes TLS from the first byte
// (handshake_first). The client sends the beginning of TLS at once, which suits
// both. Anybody on the way can have written an INFO that came before TLS, so the
// client takes no addresses from it.
//
// A server that shuts down says so some time before it closes its connections
// (lame duck mode, 10 seconds). The client connects to another server then, sends
// the next messages there, and leaves the old one after the last message that is under
// way at it. One that reads asks there for messages once its request at the old one has
// ended. Nobody hears of that, unless no other server is there in time.
//
// # Permissions
//
// The user of a Node needs these permissions and no others. To publish:
//
//	publish     the subjects of the messages
//	subscribe   _INBOX.ruralz.>, where the confirmations come; nothing with acks none
//
// To read the stream S with the durable consumer G:
//
//	publish     $JS.API.CONSUMER.INFO.S.G       what the consumer is
//	            $JS.API.CONSUMER.MSG.NEXT.S.G   requests for messages
//	            $JS.ACK.S.G.>                   what became of a message
//	subscribe   _INBOX.ruralz.>                 where messages and answers come
//
// and for a Node that has to create the consumer one of these besides:
//
//	publish     $JS.API.CONSUMER.CREATE.S.G.T   with the one subject T
//	            $JS.API.CONSUMER.CREATE.S.G     with several subjects
//
// A server with the feature flag js_ack_fc_v2 asks for $JS.ACK.*.*.S.G.> beside
// $JS.ACK.S.G.>.
//
// A client that may not subscribe to _INBOX.ruralz.> counts as one whose sign-in is
// refused. The error of a source that may not publish to one of these subjects names
// it. A server without permissions for the user allows all.
//
// # How a publish fails
//
// With acks all, the stream of the subject answers each message. This is what
// the answer means, by the error code (err_code) of the JetStream API:
//
//	10060                            another stream takes this subject
//	10054, 10097                     the message is larger than the broker takes
//	10077 message too large          the same
//	10002, 10023, 10028, 10047,
//	10120                            a quota of the broker is used up
//	10077 maximum ... exceeded       the same: the stream is full and has discard new
//	10158, other 10077, and others
//	of class 429 or 5xx              the broker cannot do this now
//	10111, and others of class 4xx   the broker takes no such message
//	503 no responders                no stream takes this subject
//
// A PubAck without an error is a success, also for a message that the stream has
// already. An answer that no stream wrote counts for nothing, since anybody who
// listens on a subject can answer its messages.
//
// Only the leader of a stream listens on its subjects, so nobody does while the
// stream elects one. The client sends a message that nobody took twice more, 250
// ms apart, and then says that no stream takes the subject; for a minute after it
// lost a stream that took messages of this subject before, it says that the
// broker cannot do this now.
//
// The client itself refuses a message that has more bytes, with its headers,
// than the max_payload of its server, and one with headers for a server before
// NATS 2.2, as one that the broker takes no such message of.
//
// This is what the errors of a server mean (-ERR), and what they end:
//
//	Permissions Violation for Publish      the Node may not publish to this topic;
//	                                       ends the messages to that subject alone
//	Permissions Violation for Subscription,
//	maximum subscriptions exceeded         the sign-in is refused
//	Authorization Violation,
//	User Authentication Expired or Revoked,
//	Account Authentication Expired         the sign-in is refused
//	maximum connections exceeded,
//	maximum account active connections
//	exceeded                               a quota of the broker is used up
//	Connection throttling is active        the broker cannot do this now
//	Secure Connection - TLS Required       an error of kind tls
//	any other                              an error of kind connect before the
//	                                       client is signed in, else of kind reset
//
// A message under way on a connection that ends has an error of kind reset, and
// goes out on the next connection when nothing of it had gone out yet. One whose
// confirmation does not come ends with its context: a stream with no_ack never
// confirms, and neither does one whose replicas have no majority.
//
// # How a source reads
//
// The Nodes with one group share a durable pull consumer that has the name of the
// group. A Node creates it where the stream has none, and never changes one that is
// there. One request for messages is open at a time, for as many as Work can begin
// with, and it lasts a second. After 30 of them in a row without a message one asks for
// a single message, and waits 30 seconds for it.
//
// No client can take a request back. It ends with its last message, with its time, or
// once nobody listens where its messages come. In a cluster the leader of the durable
// consumer may have sent a message by then to the server of the client, which drops it:
// it comes again only after the AckWait. So a source that closes, pauses or leaves its
// server listens until its request has ended, and then gives back what came for it, in the
// order of the stream. Only the one of 30 seconds it gives up at once.
//
// The first request over a connection says whether the source may read. Where no message
// waits it is one that the server answers at once (no_wait). Such a request has no time
// with which it ends, and a durable consumer that has as many messages without an
// acknowledgment as it may have keeps it open. So it asks for a single message, and where
// messages wait the first request is one like those after it.
//
// The client tells the consumer what becomes of a message: that Work has it still,
// every third of the AckWait, and then that it is done or that another Node may have
// it at once. The server answers each of these words. The client repeats that a
// message is done until it has the answer, for an AckWait at most, and over the next
// connection where this one is gone. Once no word that Work has a message still has
// reached the server for an AckWait, another Node may have it, and Work stops.
//
// A message whose headers the library cannot read comes without them.
//
// # How many messages wait
//
// Lag is what the durable consumer has not delivered yet (num_pending), and what it has
// delivered without a confirmation (num_ack_pending) to any Node of the group. So all of
// these say the same number, but for what one of them has not heard yet.
//
// A message says in its reply subject how many the consumer has not delivered yet, and the
// client counts what it gets and confirms itself. Nothing says what the other Nodes have
// confirmed, so each client asks for both numbers every ingress.LagPace, with the request
// that looks at the consumer, unless it has just looked. An answer without the numbers is no
// news of the source. The client says no number while the source takes no messages, and once
// the last answer with the numbers is older than ingress.LagAge.
//
// # Why a source gets no messages
//
// This is what the answers of the JetStream API mean to a source, by the error code:
//
//	10039, 10059, 10076, and nobody
//	listens on its subjects            there is no such stream, or no JetStream
//	10093                              the stream does not have the subject
//	10002, 10023, 10026, 10028,
//	10047, 10120                       a quota of the broker is used up
//	10013, 10014, 10105, 10148, and
//	others of class 429 or 5xx         the broker has no consumer for the source now
//	others of class 4xx, such as
//	10099, 10100 and 10101 of a
//	stream that is a work queue        the source cannot use the consumer
//
// Only a server before NATS 2.10 answers 10093. A later one has a consumer then that
// gives no messages until the stream has the subject.
//
// A consumer that is there and does not fit is one that the source cannot use, too,
// and the error says what does not. This is what ends a request for messages:
//
//	404, 408, 409 Batch Completed       there is no message for the Node
//	409 Message Size Exceeds MaxBytes   the next message is larger than those that
//	                                    the Node has room for, so it asks for that
//	                                    one alone
//	409 Exceeded MaxWaiting             a quota of the broker is used up
//	other 409, 503                      the consumer is gone, or has another leader or
//	                                    other limits, so the Node looks at it again
//	others                              the source cannot use the consumer
//
// A 503 answers also a word of the client that no consumer hears. A consumer that is
// gone for a moment, or that changes its leader, is news only after the ConnectTimeout
// of the source.
//
// The errors of a server (-ERR) mean to a source what they mean to a client that
// publishes, but that it may not read where it may not publish to one of its subjects.
//
// # Bounds
//
// A line of a server has at most 64 KiB. So has a message of it to a client that
// publishes, which gets confirmations alone; to one that reads it has at most 64 MiB,
// as much as a server can be told to take, and 64 KiB for the headers of the server.
// At most 128 KiB of it are headers: the 64 KiB that a stream takes, and those of the
// server. The client closes a connection that brings more. The library keeps up to 16,384
// confirmations, or 4 MiB of them, that the client has not read yet. Of the addresses
// that a cluster tells the client keeps 64, and of the subjects that a stream took the
// last 1,024 to 2,048.
//
// A request for messages asks for no more bytes than Work has room for: for each
// message that it can begin with, the largest value and the largest header section of a
// request, and 4 KiB. A message that is larger comes alone, and another one of those
// only once Work has returned the first. While the server has not answered what became
// of 1,024 messages, the client asks for no more.
//
// The library makes a list of all headers of a message before the client gets it. That
// takes some 50 times their bytes for a moment where the names are short and all
// different: up to 4 MiB for what a stream takes, and 8 MiB for the 128 KiB. Work gets the
// first ingress.MaxHeaders of them, in the order of their names. A message in Work keeps
// nothing of the others but their bytes, and its header block once more before the value.
//
// The client pings a server every 15 seconds, and ends the connection when it
// hears nothing for 15 seconds after that.
//
// A client that publishes has 6 goroutines, 5 with acks none, and twice as many and
// one more while a server shuts down: one that holds the connection, one that writes
// and four of the library, of which one reads, one takes the confirmations and two
// wait. One that reads has 5, up to 10 while a server shuts down, and one more for
// each message in Work.
//
// # FIPS 140-3
//
// NKeys are keys of Ed25519, and the library nkeys signs with crypto/ed25519 of
// the standard library. All ways to sign in work in the FIPS 140-3 mode of Go.
package nats
