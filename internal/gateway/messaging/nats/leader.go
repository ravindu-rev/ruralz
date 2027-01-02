// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"errors"
	"hash/maphash"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
)

const (
	// leaderless is how long a stream that took messages before may be without a
	// leader until the client takes it for gone (target).
	leaderless = time.Minute
	// mostKnown is how many subjects each half of subjects remembers (target).
	mostKnown = 1024
)

// errNoLeader is the cause for a subject on which nobody listens, although a
// stream took messages for it before.
var errNoLeader = errors.New("503 no responders available for the subject, which a stream took before: it may have no leader")

// subjects remembers, of the subjects that the client published to lately, which
// ones a stream takes. Only the leader of a stream listens on its subjects, so a
// server answers alike for a stream without a leader and for none at all. It
// forgets the older half of what it knows when it is full.
type subjects struct {
	clk  clock.Clock
	seed maphash.Seed

	mu sync.Mutex
	// known has, for the hash of a subject, since when nobody takes it; zero
	// while a stream does.
	known, before map[uint64]time.Time
}

func newSubjects(clk clock.Clock) *subjects {
	return &subjects{clk: clk, seed: maphash.MakeSeed(), known: map[uint64]time.Time{}}
}

// taken says that a stream took a message for subject.
func (s *subjects) taken(subject string) { s.set(maphash.String(s.seed, subject), time.Time{}) }

func (s *subjects) set(h uint64, since time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.known[h]; !ok && len(s.known) >= mostKnown {
		s.known, s.before = map[uint64]time.Time{}, s.known
	}
	s.known[h] = since
}

// lost returns the error for a message to subject that nobody took.
func (s *subjects) lost(subject string) *messaging.Error {
	h := maphash.String(s.seed, subject)
	s.mu.Lock()
	since, ok := s.known[h]
	if !ok {
		since, ok = s.before[h]
	}
	s.mu.Unlock()
	now := s.clk.Now()
	if ok && since.IsZero() {
		since = now
		s.set(h, since)
	}
	if ok && now.Sub(since) < leaderless {
		return messaging.Refused(messaging.ReasonBusy, errNoLeader)
	}
	return messaging.Refused(messaging.ReasonNoStream, errNobody)
}
