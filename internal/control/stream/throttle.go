// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"math"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/netaddr"
)

// Enroll limits per source address and Cluster (targets), so the Nodes of
// one Cluster behind one egress address never use up or lock another
// Cluster's.
const (
	// enrollRate and enrollBurst pace the requests: the leader enrolls about
	// 20 Nodes per second, and a batch of 90 Nodes behind one address fits
	// the burst.
	enrollRate  = 20
	enrollBurst = 100
	// lockFailures rejected tokens within lockWindow lock the key for
	// lockWindow.
	lockFailures = 10
	lockWindow   = 10 * time.Minute
	// maxSources bounds the keys held; the ones past it share one.
	maxSources = 4096
)

// openRate and openBurst pace the new streams of one replica (target): the
// 5,000 Nodes of a lost replica return within half a minute.
const (
	openRate  = 200
	openBurst = 500
)

// bucket is a token bucket. The zero value of tokens is empty.
type bucket struct {
	tokens float64
	at     time.Time
}

// refill adds what a bucket gained since it was last looked at, at rate per
// second up to burst.
func (b *bucket) refill(now time.Time, rate, burst float64) {
	b.tokens = min(burst, b.tokens+rate*max(0, now.Sub(b.at).Seconds()))
	b.at = now
}

// take takes a token of a bucket refilled at rate per second up to burst,
// or returns how long the next one takes.
func (b *bucket) take(now time.Time, rate, burst float64) (time.Duration, bool) {
	b.refill(now, rate, burst)
	if b.tokens >= 1 {
		b.tokens--
		return 0, true
	}
	return time.Duration(math.Ceil((1 - b.tokens) / rate * float64(time.Second))), false
}

// sourceKey names whom an Enroll limit counts: the source address, an IPv6
// address by its /64, and the Cluster the token names. A Cluster this
// deployment does not define is no Cluster, so made-up names share one key per
// source.
type sourceKey struct {
	from    netaddr.Source
	cluster string
}

// keyOf returns the key of a connection's remote address and a defined
// Cluster.
func keyOf(source, cluster string) sourceKey {
	return sourceKey{from: netaddr.SourceOf(source), cluster: cluster}
}

// enrollLimits is the rate limit and the lockout of Enroll.
type enrollLimits struct {
	clk clock.Clock

	mu   sync.Mutex
	keys map[sourceKey]*sourceState
}

// sourceState is one key's bucket, its recent rejected tokens and its
// lock.
type sourceState struct {
	bucket      bucket
	failures    []time.Time
	lockedUntil time.Time
}

func newEnrollLimits(clk clock.Clock) *enrollLimits {
	return &enrollLimits{clk: clk, keys: map[sourceKey]*sourceState{}}
}

// state returns a key's state; l.mu is held. Keys past maxSources share
// the zero key, once the ones that say nothing were dropped.
func (l *enrollLimits) state(k sourceKey, now time.Time) *sourceState {
	if st := l.keys[k]; st != nil {
		return st
	}
	if len(l.keys) >= maxSources {
		for key, st := range l.keys {
			if idle(st, now) {
				delete(l.keys, key)
			}
		}
	}
	if len(l.keys) >= maxSources {
		k = sourceKey{}
		if st := l.keys[k]; st != nil {
			return st
		}
	}
	st := &sourceState{bucket: bucket{tokens: enrollBurst, at: now}}
	l.keys[k] = st
	return st
}

// idle reports whether a state is that of a source never seen: a full
// bucket, no rejected token in the window and no lock.
func idle(st *sourceState, now time.Time) bool {
	return st.bucket.tokens+enrollRate*now.Sub(st.bucket.at).Seconds() >= enrollBurst &&
		!now.Before(st.lockedUntil) && (len(st.failures) == 0 || now.Sub(st.failures[len(st.failures)-1]) >= lockWindow)
}

// take admits a request of k, or returns how long until the next one is.
func (l *enrollLimits) take(k sourceKey) (time.Duration, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clk.Now()
	st := l.state(k, now)
	if now.Before(st.lockedUntil) {
		return st.lockedUntil.Sub(now), false
	}
	return st.bucket.take(now, enrollRate, enrollBurst)
}

// locked returns how long k stays locked, zero for a key that is not.
func (l *enrollLimits) locked(k sourceKey) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clk.Now()
	if st := l.state(k, now); now.Before(st.lockedUntil) {
		return st.lockedUntil.Sub(now)
	}
	return 0
}

// fail records a rejected token of k and locks it at the tenth within the
// window.
func (l *enrollLimits) fail(k sourceKey) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clk.Now()
	st := l.state(k, now)
	recent := st.failures[:0]
	for _, at := range st.failures {
		if now.Sub(at) < lockWindow {
			recent = append(recent, at)
		}
	}
	recent = append(recent, now)
	if st.failures = recent; len(recent) >= lockFailures {
		st.lockedUntil, st.failures = now.Add(lockWindow), nil
	}
}

// openLimits paces the new streams of a replica. What it sheds it counts,
// so each shed Node is told to come back later than the ones before it.
type openLimits struct {
	clk clock.Clock

	mu sync.Mutex
	b  bucket
	// shed is how many shed Nodes have not had the time to come back,
	// falling at openRate.
	shed   float64
	shedAt time.Time
}

func newOpenLimits(clk clock.Clock) *openLimits {
	return &openLimits{clk: clk, b: bucket{tokens: openBurst, at: clk.Now()}}
}

// open reports whether a new stream would be admitted now. It admits none.
func (l *openLimits) open() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.b.refill(l.clk.Now(), openRate, openBurst)
	return l.b.tokens >= 1
}

// take admits a new stream, or returns the retry_after of the Reconnect
// that sheds it: the time the backlog before it takes at openRate, to which
// the Node adds up to as much again, so the shed Nodes come back more
// slowly than the replica admits them. Zero says that the backlog is longer
// than the longest retry_after covers, controlstream.RedialCap.
func (l *openLimits) take() (time.Duration, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clk.Now()
	l.shed = max(0, l.shed-openRate*max(0, now.Sub(l.shedAt).Seconds()))
	l.shedAt = now
	if _, ok := l.b.take(now, openRate, openBurst); ok {
		return 0, true
	}
	after := time.Second + time.Duration(l.shed/openRate*float64(time.Second))
	if after > controlstream.RedialCap {
		return 0, false
	}
	l.shed++
	return after, false
}
