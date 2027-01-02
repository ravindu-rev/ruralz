// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

// Package statestore is the State Store Node integration suite
// (docs/engineering/03-testing-and-quality-strategy.md "Integration
// tests", the statestore row): the controllable-clock ruralzd build
// serving real requests over loopback through the process harness
// (internal/testkit/topology), against every kind
// internal/statestore/statestoretest/redisserver selects, counting the
// commands the Node sends through the counting RESP proxy or by INFO
// commandstats deltas. It covers the round trip of
// docs/adr/0008-rate-limiting-local-bucket-and-gcra.md for every M1 State
// Store Policy type, the required State Store scenarios and the State
// client behaviors a Node shows
// (docs/architecture/11-scalability-and-distributed-state.md "State client
// and RZ-STS error codes"). It calls the Token Budget operations of the
// drivers in process: the redis driver of each kind and the memory driver
// answer one history alike, and streams that run side by side stay within
// the overshoot bound (docs/architecture/06-ai-llm-gateway.md "Overshoot
// bound"). The ai.token-budget Filter runs in process too, on the redis
// driver of each kind: what it reserves, settles, denies and gives back is
// read from the servers, also when one is slow, full, a replica or gone. So
// does the storage of the Semantic Cache, through the Manager of a Node
// (docs/architecture/11-scalability-and-distributed-state.md "Semantic Cache
// layout").
//
// Token Budgets are followed end to end as well, through Nodes that serve AI
// Routes with the AI provider mock behind them: what every end of a request
// charges, which requests share a counter, what a request costs in calls of
// the State Store on every kind, how one that is full is told to the client,
// two Nodes that spend one budget, and the scenario of SM-10. A release build
// serves no AI Route before their track exits, so these cases skip it.
//
// The Quota patterns of several Regions
// (docs/architecture/11-scalability-and-distributed-state.md "Regional versus
// global quotas") run on a redis-server for each Region, in process with the
// quota Filter and through two Nodes for each Region with a Bundle of their own.
package statestore

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
)

// buildTimeout bounds the build of the ruralzd under test.
const buildTimeout = 10 * time.Minute

// The ruralzd under test and what names the Revision of a Bundle for it
// (revisionDigest), built once per test binary on first use, so a run whose
// every case skips builds nothing.
var (
	binDir     string
	buildOnce  sync.Once
	built      binaries.Set
	revisionOf func([]byte) (string, error)
	buildErr   error
)

// TestMain owns the directory the ruralzd under test is built into and
// removes it when the tests end.
func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

func runTests(m *testing.M) int {
	dir, err := os.MkdirTemp("", "ruralz-statestore-bin-")
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "statestore: %v\n", err)
		return 2
	}
	defer func() { _ = os.RemoveAll(dir) }()
	binDir = dir
	return m.Run()
}

// ruralzd returns the ruralzd under test: the controllable-clock build of
// this commit, with the release flags, which serves the whole milestone in
// progress, or the build RURALZ_TEST_BIN_DIR names. The suite asserts
// timeouts, TTLs and refresh intervals in controlled time, so it skips
// against a build without the controllable clock
// (docs/engineering/03-testing-and-quality-strategy.md "Hermetic rule scope").
func ruralzd(t *testing.T) binaries.Set {
	t.Helper()
	buildOnce.Do(func() {
		root, err := binaries.RepoRoot(".")
		if err != nil {
			buildErr = err
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), buildTimeout)
		defer cancel()
		if built, buildErr = binaries.Build(ctx, root, binDir, binaries.BuildOptions{TestClock: true, Preview: true, Commands: []string{binaries.Ruralzd}}); buildErr == nil {
			revisionOf, buildErr = revisionDigest(built)
		}
	})
	if buildErr != nil {
		t.Fatalf("statestore: build ruralzd: %v", buildErr)
	}
	if !built.TestClock {
		t.Skipf("statestore: %s names a ruralzd without the controllable clock; the suite runs in controlled time", binaries.EnvBinDir)
	}
	return built
}
