// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package control is the integration suite of Ruralz Control and its Nodes
// (docs/engineering/03-testing-and-quality-strategy.md "Ruralz Control
// suite"): under the integration build tag it runs deployments of three
// Ruralz Control replicas and the Nodes of their Clusters in the test
// process, each instance with its own data directory, telemetry providers
// and logger, over loopback mutual TLS. Neither side is a mock: a replica is
// what internal/control runs for ruralz-control and a Node what
// internal/gateway runs for ruralzd, through control.RunWith and
// gateway.RunWith. A test brings a deployment up as an operator does, from
// the first replica on an empty Control Store to the first delivery, and
// drives it through its REST API, the ruralz CLI, commits to a Git server
// and requests to the Nodes' listeners. All instances share one fake clock,
// which moves once the process is idle and no deployment waits for a leader;
// hashicorp/raft runs on the real one.
package control
