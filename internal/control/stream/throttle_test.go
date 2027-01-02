// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"fmt"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
)

// TestEnrollRate: a source address may enroll a burst of 100 Nodes into a
// Cluster and 20 a second after it, whatever its port, and neither another
// address nor another Cluster counts against it.
func TestEnrollRate(t *testing.T) {
	clk := clocktest.New(testStart())
	l := newEnrollLimits(clk)
	for i := range enrollBurst {
		if d, ok := l.take(keyOf(fmt.Sprintf("192.0.2.1:%d", 1000+i), prod)); !ok {
			t.Fatalf("request %d waits %s", i, d)
		}
	}
	k := keyOf("192.0.2.1:9", prod)
	if d, ok := l.take(k); ok || d != 50*time.Millisecond {
		t.Errorf("request %d = %s, %v, want 50ms, false", enrollBurst, d, ok)
	}
	for name, k := range map[string]sourceKey{"another address": keyOf("192.0.2.2:9", prod), "another Cluster": keyOf("192.0.2.1:9", other)} {
		if _, ok := l.take(k); !ok {
			t.Errorf("%s waits", name)
		}
	}
	clk.Advance(time.Second)
	for i := range enrollRate {
		if _, ok := l.take(k); !ok {
			t.Errorf("request %d after a second waits", i)
		}
	}
	if _, ok := l.take(k); ok {
		t.Error("a second admits more than its rate")
	}
}

// TestEnrollLockout: ten rejected tokens within ten minutes lock their
// source and Cluster for ten minutes; nine do not, nor ten spread over
// longer, nor those of another Cluster.
func TestEnrollLockout(t *testing.T) {
	clk := clocktest.New(testStart())
	l := newEnrollLimits(clk)
	k := keyOf("192.0.2.1:9", prod)
	for range lockFailures - 1 {
		l.fail(k)
	}
	if d := l.locked(k); d != 0 {
		t.Fatalf("%d failures lock for %s", lockFailures-1, d)
	}
	clk.Advance(lockWindow)
	l.fail(k)
	if d := l.locked(k); d != 0 {
		t.Fatalf("failures of two windows lock for %s", d)
	}
	for range lockFailures - 1 {
		l.fail(k)
	}
	if d := l.locked(k); d != lockWindow {
		t.Fatalf("%d failures lock for %s, want %s", lockFailures, d, lockWindow)
	}
	if d, ok := l.take(k); ok || d != lockWindow {
		t.Errorf("a locked source = %s, %v", d, ok)
	}
	if d := l.locked(keyOf("192.0.2.1:9", other)); d != 0 {
		t.Errorf("another Cluster is locked for %s", d)
	}
	clk.Advance(lockWindow - time.Second)
	if d := l.locked(k); d != time.Second {
		t.Errorf("before its end the lock lasts %s", d)
	}
	clk.Advance(time.Second)
	if _, ok := l.take(k); !ok || l.locked(k) != 0 {
		t.Error("the lock outlives its window")
	}
}

// TestEnrollLimitsPerSource: the rate and the lockout of Enroll count all
// addresses of one /64 of IPv6 as one source, an IPv4 address and its IPv6
// notation too, and each link-local address as one of its own.
func TestEnrollLimitsPerSource(t *testing.T) {
	for _, tt := range []struct {
		name, a, b string
		one        bool
	}{
		{"two addresses of one /64", "[2001:db8:1:2::1]:50001", "[2001:db8:1:2:a:b:c:d]:50002", true},
		{"two /64s", "[2001:db8:1:2::1]:50001", "[2001:db8:1:3::1]:50001", false},
		{"an IPv4 address in both notations", "192.0.2.7:50001", "[::ffff:192.0.2.7]:50002", true},
		{"two hosts of one link", "[fe80::1%eth0]:50001", "[fe80::2%eth0]:50001", false},
	} {
		l := newEnrollLimits(clocktest.New(testStart()))
		a, b := keyOf(tt.a, prod), keyOf(tt.b, prod)
		for range enrollBurst {
			l.take(a)
		}
		if _, ok := l.take(b); ok == tt.one {
			t.Errorf("%s: after the burst of the first, a request of the second is admitted: %v", tt.name, ok)
		}
		for range lockFailures {
			l.fail(a)
		}
		if got := l.locked(b) > 0; got != tt.one {
			t.Errorf("%s: the lock of the first is that of the second: %v", tt.name, got)
		}
	}
}

// TestEnrollSourcesAreBounded: past maxSources, sources that would start
// anew are forgotten first, and the ones past it share one key, so a sender
// of many addresses cannot grow the table.
func TestEnrollSourcesAreBounded(t *testing.T) {
	clk := clocktest.New(testStart())
	l := newEnrollLimits(clk)
	locked := keyOf("192.0.2.1:9", prod)
	for range lockFailures {
		l.fail(locked)
	}
	address := func(i int) sourceKey { return keyOf(fmt.Sprintf("[2001:db8:0:%x::1]:443", i), prod) }
	for i := range maxSources + 50 {
		l.take(address(i))
	}
	if n := len(l.keys); n > maxSources+1 {
		t.Fatalf("%d sources held", n)
	}
	a, b := address(maxSources+100), address(maxSources+101)
	for range enrollBurst - 51 {
		l.take(a)
	}
	if _, ok := l.take(b); ok {
		t.Error("sources past the bound do not share one key")
	}
	clk.Advance(5 * time.Minute)
	if _, ok := l.take(a); !ok || len(l.keys) > 3 {
		t.Errorf("idle sources stay: %d held", len(l.keys))
	}
	if l.locked(locked) == 0 {
		t.Error("the bound forgot a lock")
	}
}

// TestOpenRate: a replica admits a burst of 500 new streams and 200 a second
// after it. Those it sheds are told to come back over the time the backlog
// takes, and past the longest retry_after they are refused.
func TestOpenRate(t *testing.T) {
	clk := clocktest.New(testStart())
	l := newOpenLimits(clk)
	for i := range openBurst {
		if !l.open() {
			t.Fatalf("stream %d would be shed", i)
		}
		if d, ok := l.take(); !ok {
			t.Fatalf("stream %d is shed for %s", i, d)
		}
	}
	if l.open() {
		t.Error("a stream past the burst would be admitted")
	}
	last := time.Duration(0)
	shed := 0
	for {
		d, ok := l.take()
		if ok {
			t.Fatal("a stream past the burst is admitted")
		}
		if d == 0 {
			break
		}
		if d < last || d < time.Second || d > controlstream.RedialCap {
			t.Fatalf("shed stream %d waits %s after %s", shed, d, last)
		}
		last = d
		shed++
	}
	if want := 59 * openRate; shed < want || shed > want+1 {
		t.Errorf("%d streams were told to come back within %s, want %d", shed, controlstream.RedialCap, want)
	}
	clk.Advance(time.Second)
	for i := range openRate {
		if !l.open() {
			t.Fatalf("stream %d a second later would be shed", i)
		}
		if _, ok := l.take(); !ok {
			t.Fatalf("stream %d a second later is shed", i)
		}
	}
	if d, ok := l.take(); ok || d == 0 {
		t.Errorf("after a second the backlog still refuses: %s, %v", d, ok)
	}
	clk.Advance(time.Hour)
	if d, ok := l.take(); !ok {
		t.Errorf("an hour later a stream is shed for %s", d)
	}
}
