// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package mqtt publishes the messages of a Node to a broker of MQTT 5, and reads the
// topics of its event sources (docs/architecture/07-multi-protocol.md "Kafka, NATS
// JetStream and MQTT"). It is the only package that imports the library of an MQTT
// client, paho.golang, and of that the client alone, without its autopaho.
//
// # Connection
//
// A client, one that publishes as well as one that reads, has one connection, to one
// of the addresses of the Upstream. The library signs in on it and reads it. What the
// Node sends goes out beneath the library, over package wire, which also decides when
// to connect again and asks a quiet broker whether it is there.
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
// not gone out yet follow, or the source subscribes again. Nobody knows what became
// of the messages that had gone out.
//
// # Permissions
//
// To publish, the user of a Node may have to write to the topics of the messages, and
// with messaging.retain to retain there. It reads and subscribes to nothing.
//
// To read, it has to subscribe to the topic filters of the source, and to read the
// topics of the messages. Brokers know the filter as the client sends it, with
// $share/<group>/ before it, such as the dynamic security plugin of Mosquitto, or
// without that, such as its ACL file. That one refuses no SUBSCRIBE: a source that may
// not read a topic gets nothing, and never hears why.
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
// # How a source reads
//
// The client subscribes to $share/<group>/<topic filter> at QoS 1, with a packet for
// each filter. The source runs with all of them or not at all. The client confirms a
// message once Work is done with it, in the order in which the messages came: one that
// Work has still keeps the PUBACKs of later ones back. A message belongs to the
// connection that it came on, and goes back to the broker with that alone. So a source
// that is paused ends its subscriptions and keeps its connection, and Work may have
// nothing any more once that is gone.
//
// When Work gives a message back, the source ends its subscriptions, wants the other
// messages back as well, waits for them, confirms those that are done, and ends the
// connection. Those that come meanwhile go back as well, and Work does not get them. The
// next connection follows at the pace of messaging.Reconnect. No broker takes a message
// of QoS 0 back: one that Work does not do is lost, and the connection stays. So Work
// still gets one of QoS 0 that the client was reading when another message went back.
//
// A source that closes ends its subscriptions, too. What the broker has for it then
// goes to nobody else at some brokers, such as Mosquitto, so Work gets all that comes.
// The source is done once the broker has answered each UNSUBSCRIBE, Work has nothing,
// each PUBACK is out, and the broker has answered a ping that went out after the last
// PUBACK and after the last message: it sends what it has before that answer. The
// source ends earlier, and wants back what Work has, when its time is over, when it is
// paused at a message, when Work gives one back, and when the connection ends.
//
// # Why a source gets no messages
//
// This is what the reason codes mean with which a broker answers a SUBSCRIBE
// (SUBACK), and those of them with which it ends the connection (DISCONNECT):
//
//	0x01, 0x02           the broker gives the source the messages
//	0x00                 it gives them without a PUBACK alone, which counts as 0x9E
//	0x9E                 the broker has no shared subscriptions
//	0x87, 0x8F, 0xA2     the source may not read the topic
//	0x97                 a quota of the broker is used up
//	0x80, 0x83, others   the broker takes no subscription now
//
// A broker whose CONNACK has no shared subscriptions or a Maximum QoS of 0 is as one
// that answers 0x9E, and one without wildcards, or that takes no packet as large as
// the SUBSCRIBE, as one that answers 0xA2; the client sends these none. An answer to a
// SUBSCRIBE, to an UNSUBSCRIBE or to a ping that the source waits for, as it does before
// it leaves, is an error of kind timeout when it does not come within the
// ConnectTimeout. The time runs only while the client reads, and begins anew with each
// of these answers and each piece of a message.
//
// The client ends the connection to a broker that sends more messages of QoS 1 than
// the Receive Maximum (0x93), and to one that sends such a message without a Packet ID,
// a message without a topic, or an answer to nothing (0x82), or a message with a Topic
// Alias (0x94), of which the client allows none.
//
// # Bounds
//
// A broker says with its Receive Maximum how many messages may wait for their
// PUBACK. The client has as many under way, and 1,024 at most; the others wait
// for a place until their context ends. A message keeps its place until the
// broker has answered it, also when its context has ended.
//
// A source says with its own Receive Maximum how many messages Work takes at a time.
// That does not bound those of QoS 0, which have no PUBACK. So of any message the
// client reads the length alone, and the rest once Work has a place for it. The broker
// keeps or drops what comes meanwhile. The pings go out all the same, and their answers
// wait behind the messages.
//
// The client reads a message through a window of 64 KiB, and makes room for nothing but
// what Work gets, and for that once: the topic, the Content Type, the value and the first
// ingress.MaxHeaders of the user properties. It reads past the others, and past any other
// property, of which it looks for the end alone. So a message that no publisher may send,
// such as one with a text that is not UTF-8, comes to Work as it is where a broker passes
// it on. A client that ended the connection for it would get it again and again.
//
// A packet of the broker has at most 64 KiB, but for a message. A client that publishes
// says so in its CONNECT. The client closes a connection that brings more, or a packet
// that it has no use for.
//
// A message is a large one when its packet has more bytes than the largest value and the
// largest header section of a request and 64 KiB together. Work gets it whole as well,
// up to ingress.MaxMessageBytes, and has one of them at a time, whichever connection it
// came on: the next one waits in the connection, and with it all that comes after it.
//
// The client reads past a message that is larger still, of which it holds the topic and
// the window alone. It tells Subscription.Dropped, and confirms the message in its turn
// with 0x97 (quota exceeded), so that nobody gets it. It does not say how large a
// message it takes: a broker drops a larger one then, and Mosquitto counts it as one
// that waits for its PUBACK, so that it sends nothing more after as many as the Receive
// Maximum.
//
// The client pings a broker every 15 seconds, or twice within the Server Keep
// Alive where that is shorter than 30 seconds, and ends the connection when it
// hears nothing for as long after that.
//
// A client has 4 goroutines: one that holds the connection, one that writes and
// two of the library, of which one reads and one waits. A source has one more for
// each message in Work.
package mqtt
