// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package rollout is the Rollout engine of Ruralz Control
// (docs/architecture/04-control-plane-and-gitops.md "Rollout plan, batches
// and gates"): on the leader it promotes the Revisions the builder
// recorded, delivers each to its Clusters batch by batch, watches the
// gates and reverts what fails, and sweeps for Drift.
//
// The state machine is Step, a pure function of a Rollout's committed
// records, what the Nodes report and the time. Everything around it only
// gathers that input and commits the answer, with its audit entries, in
// one proposal, so a new leader continues every Rollout from committed
// state.
package rollout
