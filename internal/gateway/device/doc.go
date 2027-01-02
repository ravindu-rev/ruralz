// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package device serves the devices of a Node: the connections of its mqtt and mqtts listeners
// (docs/architecture/07-multi-protocol.md "MQTT listeners").
//
// A Server stands between three others. The listeners give it each connection (listener.Devices).
// internal/gateway/mqtt speaks the protocol on it. The request handler runs the Policy that signs a
// device in, as Gate, and each message as a request, as ingress.Runner. What is left for this package is
// what none of them knows:
//
//   - Who a device is, so that it has one connection over all listeners of the Node (key).
//   - Whether its sign-in still holds (link.judge): with each packet, for the snapshot that a message
//     has pinned, and for every connection as another snapshot becomes current (Server.Run).
//   - Which reason codes the answers of the handler become (refusal, answer).
//   - The memory of what a device sends, which is that of the buffer budget.
//   - The Drain, for which each connection is a member of the Registry of streams.
//   - The metrics of devices.
//
// # The goroutines of a connection
//
// The listener has one for each connection, which Serve keeps until nothing is left of it. Each message
// runs in one more, mqtt.receiveMaximum of them at most. Server.Run is one for all.
//
// # Whether a sign-in holds
//
// A connection outlives the snapshot that signed its device in. Nobody looks at a password hash or a
// signature again: what the sign-in left is compared with the snapshot in question, in this order.
//
//  1. Its listener is there and has the same Digest, so the same port, protocol, proxyProtocol, tls and
//     Policy.
//  2. The Filter of the Policy keeps the credential (filter.Keeper): it is not revoked, not withdrawn and
//     not expired, and stands for the same Consumer.
//  3. The Consumer has the same Digest.
//
// A revoked credential that a packet of the device comes upon ends the connection at once. All else ends
// it as a Drain does, so that the messages at work have their answers first.
//
// # Faults
//
// A panic over one device ends its connection, with reason code 0x80 and everything given back, and that of no
// other: internal/gateway/mqtt sees to the goroutines of the connection, and Server.Run to each look at it. A
// fault in the request of a message is the request handler's, and fails that message.
package device
