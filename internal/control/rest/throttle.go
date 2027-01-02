// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/netaddr"
)

// Sign-in throttling (targets): 10 failures within 10 minutes for one
// user or one source address lock that key for 10 minutes.
const (
	throttleFailures = 10
	throttleWindow   = 10 * time.Minute
	throttleLock     = 10 * time.Minute
	// throttleKeys bounds the keys held; beyond it, idle keys are pruned.
	throttleKeys = 4096
)

// throttle counts sign-in failures per key on the leader, which serves
// every sign-in, and the failures of the current minute for the
// session.failed audit entry.
type throttle struct {
	clk clock.Clock

	mu     sync.Mutex
	keys   map[string]*failures
	minute int
}

// failures is one key's recent failures and lock.
type failures struct {
	at          []time.Time
	lockedUntil time.Time
}

func newThrottle(clk clock.Clock) *throttle {
	return &throttle{clk: clk, keys: map[string]*failures{}}
}

// keysOf returns the throttle keys of a sign-in: the user and the source
// address, an IPv6 address by its /64.
func keysOf(user, source string) []string {
	return []string{"user:" + user, "source:" + string(netaddr.SourceOf(source))}
}

// locked reports whether any key is locked now.
func (t *throttle) locked(keys []string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.clk.Now()
	for _, k := range keys {
		if f := t.keys[k]; f != nil && now.Before(f.lockedUntil) {
			return true
		}
	}
	return false
}

// fail records a failure for each key, locking a key at its tenth
// failure within the window.
func (t *throttle) fail(keys []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.clk.Now()
	t.minute++
	if len(t.keys) >= throttleKeys {
		t.prune(now)
	}
	for _, k := range keys {
		f := t.keys[k]
		if f == nil {
			f = &failures{}
			t.keys[k] = f
		}
		recent := f.at[:0]
		for _, at := range f.at {
			if now.Sub(at) < throttleWindow {
				recent = append(recent, at)
			}
		}
		recent = append(recent, now)
		f.at = recent
		if len(f.at) >= throttleFailures {
			f.lockedUntil, f.at = now.Add(throttleLock), nil
		}
	}
}

// refused records an attempt refused while locked.
func (t *throttle) refused() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.minute++
}

// prune drops keys with no recent failure and no lock; t.mu is held.
func (t *throttle) prune(now time.Time) {
	for k, f := range t.keys {
		if !now.Before(f.lockedUntil) && (len(f.at) == 0 || now.Sub(f.at[len(f.at)-1]) >= throttleWindow) {
			delete(t.keys, k)
		}
	}
}

// takeMinute returns and resets the failures counted since the last
// call.
func (t *throttle) takeMinute() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := t.minute
	t.minute = 0
	return n
}
