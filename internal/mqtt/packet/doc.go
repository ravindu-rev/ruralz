// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package packet reads and writes the control packets of MQTT 3.1.1 and MQTT 5.0
// (docs/architecture/07-multi-protocol.md "Embedded MQTT broker mode").
//
// A Reader takes the packets that one side of a connection sends off an io.Reader, one
// after the other, and Append of a packet encodes it. Both know every packet, property and
// reason code of the two versions and which side sends it, so the package serves either end
// of a connection.
//
// # What a packet costs
//
// The other side is not trusted, so what it says takes no memory before it is there:
//
//   - A packet above Limits.Packet is refused by its length, before any more of it is read.
//   - A packet other than a PUBLISH, and what a PUBLISH has before its payload, is held up to
//     Limits.Head, in memory that grows with the bytes as they come and not with the length
//     that the packet has for them.
//   - The payload of a PUBLISH stays on the connection. Next returns the packet without it
//     and Unread its length, and the caller who has memory for it calls ReadPayload. Without
//     that the next Next drops it, through a buffer of 4 KiB.
//   - The strings of a packet are parts of the bytes that it came in, and lists that may be
//     long, the User Properties and the topic filters, stay encoded until they are read.
//
// # What is wrong with a packet
//
// Reader returns an *Error for a packet that its side may not send, with the reason code
// for the answer: MalformedPacket (0x81) for a packet that cannot be parsed, ProtocolError
// (0x82) for one that says what the protocol does not allow, and PacketTooLarge,
// TopicAliasInvalid or UnsupportedProtocolVersion where the standard has a reason of its
// own. MQTT 3.1.1 has no reasons, but the same rules. Nothing can be read behind such a
// packet: the connection has to end.
//
// The rules are the normative statements of the two standards, by whose numbers the tests
// and the comments name them, such as MQTT-1.5.5-1. A number without a version is one of
// MQTT 5.0. What depends on the connection, such as how many messages may be on their way
// or whether an identifier is in use, is not the business of this package.
package packet
