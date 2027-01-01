// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package mqtt publishes the messages of a Node to a broker of MQTT 5
// (docs/architecture/07-multi-protocol.md "Kafka, NATS JetStream and MQTT"). It
// is the only package that imports the library of an MQTT client, paho.golang,
// and of that the client alone, without its autopaho.
//
// # Connection
//
// A client has one connection, to one of the addresses of the Upstream. The
// library signs in on it and reads it. The messages go out beneath the library,
// over package wire, which also decides when to connect again and asks a quiet
// broker whether it is there.
//
// Each connection begins a new session, which ends with it, so a broker keeps
// nothing of a Node that is gone. Its Client ID is ruralz-<node.id>-<random>, 47
// characters with another random part each time: a broker ends the older of two
// connections with one ID. An ID that the broker assigns in its place changes
// nothing. A broker that takes no ID as long as this one, which MQTT allows from
// 24 characters on, refuses the sign-in (0x85).
//
// A broker of MQTT 3.1.1 refuses the sign-in too, since it tells of no refused
// message. The client follows no broker that names another one (0x9C, 0x9D): the
// log says which, and that one has to be an address of the Upstream.
//
// A broker that shuts down says so (0x8B) and ends the connection at once. The
// client goes to the next address without a pause, where the messages that had
// not gone out yet follow. Nobody knows what became of those that had.
//
// # Permissions
//
// The user of a Node may have to write to the topics of the messages, and with
// messaging.retain to retain there. It reads and subscribes to nothing.
//
// # How a publish fails
//
// With acks all a message has QoS 1, and this is what the reason code of its
// PUBACK means:
//
//	0x00, 0x10               the broker has the message, which nobody may get
//	0x87                     the Node may not publish to this topic
//	0x90, 0x99               the broker takes no such message
//	0x95                     the message is larger than the broker takes
//	0x9A, 0x9B               the broker has no retained messages or no QoS 1
//	0x97                     a quota of the broker is used up
//	0x80, 0x83, 0x91, others the broker cannot take the message now
//
// A broker ends the connection of a client that goes over its limits, so the
// client keeps them: a message that needs a higher QoS than the Maximum QoS, a
// retained one where Retain Available is 0, and one over the Maximum Packet Size
// fail as with the codes 0x9B, 0x9A and 0x95, and never go out.
//
// With acks none a message has QoS 0 and is published when it is written. No
// broker tells what becomes of it.
//
// This is what the codes mean with which a broker refuses a connection (CONNACK)
// or ends it (DISCONNECT):
//
//	                CONNACK                       DISCONNECT
//	the sign-in     0x81, 0x82, 0x84, 0x85, 0x86, 0x87
//	is refused      0x87, 0x8A, 0x8C, 0x95
//	a quota of the  0x97, 0x9F                    0x96, 0x97, 0x9F
//	broker is used
//	up
//	the broker      0x80, 0x83, 0x88, 0x89, 0x9C, 0x89, 0x9C, 0x9D
//	cannot take     0x9D, others
//	the message now
//	an error of     none                          others
//	kind reset
//
// A message under way on a connection that ends has an error of kind reset,
// whatever the code, and goes out on the next connection when nothing of it had
// gone out yet. One whose PUBACK does not come ends with its context.
//
// # Bounds
//
// A broker says with its Receive Maximum how many messages may wait for their
// PUBACK. The client has as many under way, and 1,024 at most; the others wait
// for a place until their context ends. A message keeps its place until the
// broker has answered it, also when its context has ended.
//
// A packet of the broker has at most 64 KiB, which the client says in its
// CONNECT. It closes a connection that brings more, or a packet that a client
// that publishes never gets.
//
// The client pings a broker every 15 seconds, or twice within the Server Keep
// Alive where that is shorter than 30 seconds, and ends the connection when it
// hears nothing for as long after that.
//
// A client has 4 goroutines: one that holds the connection, one that writes and
// two of the library, of which one reads and one waits.
package mqtt
