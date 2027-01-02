// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package client is a device that publishes one message to an MQTT server. Exchange has it
// sign in, publish, hear what the server answers and say goodbye. ruralz test run sends its
// mqtt cases with it (docs/reference/01-cli-and-api-surface.md "Device cases"), and the tests
// of the MQTT listeners hold its answers to the tables of
// docs/architecture/07-multi-protocol.md "MQTT listeners".
//
// The device trusts its server no more than a server trusts a device: it holds a bounded part of
// what comes, and a packet that the protocol does not allow ends the exchange. The packets
// are those of internal/mqtt/packet, which the server reads and writes too.
package client
