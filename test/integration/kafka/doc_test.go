// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package kafka is the integration suite of the Kafka client
// (docs/engineering/03-testing-and-quality-strategy.md "Kafka suite"):
// under the integration build tag it runs internal/gateway/messaging/kafka
// against clusters of three real brokers, one of the newest release and one of
// the newest 3.9. It shows what the client's own tests, whose cluster is a fake
// one, cannot: that a broker takes every way to sign in and wants another
// sign-in after a while, which permissions a Node needs, that the partitions are
// those of Kafka's own producer, how a broker words its refusals, and that no
// message is lost or stored twice while partitions get other leaders and brokers
// go away under load.
//
// The brokers run in containers, so the suite needs Docker and runs with the
// container flavor of RURALZ_TEST_STATESTORE alone. They keep the time of their
// host, so the suite does too: no test expects anything earlier than a broker
// may take.
package kafka
