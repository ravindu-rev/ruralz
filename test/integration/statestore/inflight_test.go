// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package statestore

import (
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/mockup"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
)

// inFlightCeiling is the Node's ceiling on State Store calls in flight,
// 8,192 (target), which every driver shares
// (docs/architecture/11-scalability-and-distributed-state.md "State client
// and RZ-STS error codes").
const inFlightCeiling = 8192

// The burst's deadlines, above the time a loaded runner takes to answer
// its 8,448 requests once the replies pass, the Upstream's connections
// opened as they go: the default 15 s Route timeout would reset the
// slowest ones there.
const (
	inFlightRouteTimeout = "60s"
	inFlightBurstTimeout = 90 * time.Second
)

// TestInFlightCeiling checks the 8,192-call ceiling: with the counting
// proxy holding every EVALSHA reply, the calls of a burst of requests take
// the ceiling's slots and wait, and every call past it is skipped without
// touching the network, RZ-STS-004 under failureMode closed, counted as a
// skipped call; once the replies pass, the held calls complete.
func TestInFlightCeiling(t *testing.T) {
	answer := []byte("admitted")
	e := newEnv(t, envOptions{upstream: mockup.Behavior{Body: answer}})
	// The Upstream's bulkhead takes the whole burst once the replies
	// pass.
	e.start(bundle{
		stateStore:   redisStore("standalone", urlRef),
		upstream:     e.up.Addr(),
		upstreamSpec: []string{"circuitBreaker: {maxConnections: 16384, maxPendingRequests: 16384}"},
		docs:         []string{rateLimit("rl", 1000000, "1s", "", "closed"), route("limited", "/limited", "rl") + "  timeout: " + inFlightRouteTimeout + "\n"},
	}.render(), mainURLs())
	e.warmUp("/limited", "x-client", "hot")
	m := e.meter("main")
	before := e.metrics()

	const over = 256
	total := inFlightCeiling + over
	b := openBurst(e, total, inFlightBurstTimeout)
	b.admitted = answer
	release := m.hold(queueHold)
	defer release()
	start := time.Now()
	b.send("/limited", "x-client", "hot")
	e.waitFor("the calls past the ceiling to be skipped", func() bool { return b.skipped.Load() >= over || b.failed.Load() != nil })
	if since := time.Since(start); since > queueHold-time.Second {
		t.Fatalf("the burst took %v, too long for the held replies", since)
	}
	if got := b.passed.Load(); got != 0 {
		t.Errorf("%d requests completed while their replies were held", got)
	}
	release()
	b.readers.Wait()
	if err := b.failed.Load(); err != nil {
		t.Fatalf("a request failed: %v", *err)
	}
	if skipped, admitted := b.skipped.Load(), b.passed.Load(); skipped != over || admitted != inFlightCeiling {
		t.Errorf("%d requests skipped and %d admitted, want %d past the ceiling and %d within it", skipped, admitted, over, inFlightCeiling)
	}
	d := promtext.Delta(before, e.metrics(), "ruralz_state_calls_total", promtext.L("op", "gcra", "result", "skipped"))
	if d != over {
		t.Errorf("ruralz_state_calls_total{op=\"gcra\",result=\"skipped\"} rose by %v, want %d", d, over)
	}
}
