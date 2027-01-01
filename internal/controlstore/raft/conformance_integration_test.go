// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package raft

import (
	"testing"

	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
)

// TestClusterConformance holds the driver to the contract of every Control
// Store driver, with three voters.
func TestClusterConformance(t *testing.T) {
	controlstoretest.RunClusterConformance(t, func(t *testing.T, run func(*testing.T, controlstoretest.Deployment)) {
		run(t, &conformed{c: newGroup(t)})
	})
}
