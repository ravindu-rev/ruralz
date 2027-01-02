// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package mqtt is the server to which devices publish over MQTT 3.1.1 and MQTT 5.0
// (docs/architecture/07-multi-protocol.md "Embedded MQTT broker mode").
//
// It is no broker. A device publishes with QoS 0 or 1, and each message goes to the Session that the
// Handler gave its connection. Nobody gets a message: a SUBSCRIBE is refused, nothing is retained,
// and nothing of a device outlives its connection. Listeners, TLS and the PROXY protocol are the
// caller's, who gives Serve each connection that it accepted.
//
// # The life of a connection
//
//  1. The CONNECT comes, at most Limits.MaxHeaderBytes of it and within 10 s. One that the protocol
//     does not allow, or that asks for what there is not, is refused here. The Handler decides
//     about every other.
//  2. The connection that had the Key of the Answer before ends, and the device is told that it is
//     connected, with everything that it has to keep to (MQTT 5.0).
//  3. Every PUBLISH runs as a call of Session.Publish, up to the receive maximum of them at once.
//     The connection is read meanwhile. The PUBACKs leave in the order of the messages.
//  4. Something ends the connection, as End says. An MQTT 5.0 device gets a DISCONNECT with the
//     reason, and the network connection closes. The messages that run go on to their end, then the
//     Will Message follows if it runs, and then the Session hears of it.
//
// A panic goes no further than the connection. It fails one message where Session.Publish had it, and
// ends the connection as Faulted anywhere else. Hooks.Panicked tells of it, and everything that the
// connection held comes back as at any other end.
//
// # What signed the device in
//
// A credential can expire or be revoked while the connection is open, and a device can take its time
// with a message. So Session.Check and the time of Answer.Until decide for each message again, at
// its start, every second while it waits and once it is whole. A message for which they fail does
// not run, and gives back what it holds. Session.Check ends the connection at once. The time of
// Answer.Until ends it as a Drain does, once the messages that run already have their answers.
//
// # The Will Message
//
// It tells that a device is gone. It runs as the last message of the device, where the Answer asked
// for it and the device may still go on by what signed it in:
//
//	How the connection ended                                       The Will Message
//	DISCONNECT 0x00                                                The device took it back
//	Another DISCONNECT, such as 0x04                               Runs
//	The network lost it, the keep alive passed, a packet stalled,  Runs
//	the device did not read, or it connected again
//	The Node ended it: Session.Check failed, Answer.Until came,    Is dropped
//	Drain, Shutdown, a packet that is not allowed, a message of
//	3.1.1 that has to come again, or a panic
//
// # What a device can hold
//
// What a device sends is never trusted. It gets memory for what has come, never for what it says
// will come:
//
//   - The codec holds up to Limits.MaxHeaderBytes of a packet on its own, for one packet at a time
//     (package packet).
//   - Session.Reserve grants the memory of every message, its topic and its properties included,
//     before its payload is read, in steps that grow with the bytes that came. Without a grant the
//     rest of the payload is read and dropped.
//   - No more than the receive maximum of messages run, and no more wait for their PUBACK. A
//     message beyond that stays on the network until another ended, unless it is one of QoS 1 of a
//     device with MQTT 5.0, which was told the maximum and has to keep to it.
//   - Answers are written one after the other, each within 30 s. The reader waits for that of a
//     PINGREQ or a SUBSCRIBE, so a device that reads nothing has nothing more of it read.
//   - A packet that began has 10 s for each next byte and 30 s for each 32 KiB, and between two
//     packets a device has one and a half times its keep alive.
//
// # What a device is told
//
//	What happens                          MQTT 5.0                   MQTT 3.1.1
//	A CONNECT is refused                  CONNACK, reason code       CONNACK, return code, or none
//	A packet is not allowed               DISCONNECT, reason code    The connection closes
//	QoS 2                                 DISCONNECT 0x9B            The connection closes
//	The retain flag                       DISCONNECT 0x9A            It is ignored
//	A topic alias                         DISCONNECT 0x94            There is none
//	QoS 1 beyond the receive maximum      DISCONNECT 0x93            It waits
//	A packet identifier in use            PUBACK 0x91                Ignored with DUP, else a close
//	No memory for a message               PUBACK 0x97                The connection closes
//	A payload above its limit             PUBACK 0x83                PUBACK
//	The Session fails a message           PUBACK, reason code        PUBACK or a close, as Result says
//	A SUBSCRIBE                           SUBACK, a code for each    SUBACK, 0x80 for each
//	An UNSUBSCRIBE                        UNSUBACK, 0x11 for each    UNSUBACK
//	A PUBREL                              PUBCOMP 0x92               PUBCOMP
//	A packet above its limit              DISCONNECT 0x95            The connection closes
//	No packet in time                     DISCONNECT 0x8D            The connection closes
//	The rest of a packet not in time      DISCONNECT 0x80            The connection closes
//	Another connection of the Key         DISCONNECT 0x8E            The connection closes
//	Session.Check fails, Drain, Shutdown  DISCONNECT, its code       The connection closes
//	The time of Answer.Until comes        DISCONNECT 0xA0            The connection closes
//	A panic, but for one in Publish       DISCONNECT 0x80            The connection closes
//
// A message with QoS 0 has no answer: Hooks.Message alone tells what became of it.
//
// All of it is for one Node: two connections of one Key to two Nodes live side by side.
package mqtt
