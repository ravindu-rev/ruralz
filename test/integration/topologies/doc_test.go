// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

// Package topologies_test is the topology suite
// (docs/engineering/03-testing-and-quality-strategy.md "Topology suite"): the
// built ruralzd, ruralz-control and ruralz, brought up and operated through
// the documented steps of the deployment topologies with Ruralz Control or a
// registry mirror (docs/operations/01-deployment-topologies.md): T3, T5 in
// Control mode, T6, T7, T8, a Region of T9 with a regional relay, and T10; and
// the upgrade of a deployment from the previous release.
//
// Every scenario is one test that runs again in a network and a PID
// namespace of its own, where the process harness
// (internal/testkit/topology) gives each replica and Node a host. Its
// subtests are the steps of one story in their order: each starts where the
// one before it ended, so the first that fails ends the scenario.
package topologies_test
