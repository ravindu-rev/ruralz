// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package raft

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// TestAwaitLeadershipWaitsForTheVersion: on a new store AwaitLeadership
// returns only once the first leader committed the Control Store version,
// so the caller's first proposal is accepted.
func TestAwaitLeadershipWaitsForTheVersion(t *testing.T) {
	c := newCluster(t)
	reached, release := make(chan struct{}), make(chan struct{})
	var reachOnce, releaseOnce sync.Once
	c.tweak = func(cfg *Config) {
		cfg.beforeInitVersion = func() {
			reachOnce.Do(func() { close(reached) })
			<-release
		}
	}
	free := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(free)
	r := c.bootstrap()
	select {
	case <-reached:
	case <-boundedCtx(t).Done():
		t.Fatal("the first leader never proposed the version")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := r.store.AwaitLeadership(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("AwaitLeadership before the version = %v, want it to wait", err)
	}
	free()
	if _, err := r.store.AwaitLeadership(boundedCtx(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.Propose(boundedCtx(t), controlstore.Proposal{Ops: []controlstore.Op{controlstore.Put{Bucket: "b", Key: "k"}}}); err != nil {
		t.Errorf("the first proposal after AwaitLeadership = %v", err)
	}
}

// TestSendStatusWithoutTargets: a replica knowing no leader, peer or
// member fails a status request with RZ-CP-004 naming why.
func TestSendStatusWithoutTargets(t *testing.T) {
	c := newCluster(t)
	r := c.startOn("solo", listen(t, ""), false)
	_, err := r.store.SendStatus(boundedCtx(t), "kind", nil)
	if controlstore.CodeOf(err) != controlstore.CodeNoLeader || strings.Contains(err.Error(), "%!") || !strings.Contains(err.Error(), "no leader is known") {
		t.Errorf("SendStatus = %v", err)
	}
}
