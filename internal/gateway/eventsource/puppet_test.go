// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package eventsource

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

// puppets open consumers that have no broker: a test says what becomes of each.
type puppets struct {
	t *testing.T

	mu  sync.Mutex
	all []*puppet
	// opens is called for each one before it is there, and may say why there is none.
	opens func() error
	// lingers has those that are opened from now on close only once the test lets them.
	lingers bool
	// open counts those whose Close has not returned, and most is how many there were at
	// a time.
	open, most int
}

// puppet is one of those consumers.
type puppet struct {
	ingress.Subscription
	set *puppets
	// let is closed once Close may return.
	let chan struct{}

	mu sync.Mutex
	// closes is set by Close, cut once the context of that has ended, and fault is what it
	// panics with.
	closes, cut bool
	fault       any
	// lag is what Lag says where counts is set, and parts what Partitions says. broken is
	// what each of them panics with.
	lag    int64
	counts bool
	parts  []ingress.Partition
	broken any
}

// withPuppets has the rig open puppets from now on.
func (r *rig) withPuppets() *puppets {
	p := &puppets{t: r.t}
	open := ingress.Open(p.openOne)
	r.opens.Store(&open)
	return p
}

// openOne is an ingress.Open.
func (s *puppets) openOne(sub ingress.Subscription) (ingress.Consumer, error) {
	s.mu.Lock()
	opens := s.opens
	s.mu.Unlock()
	if opens != nil {
		if err := opens(); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := &puppet{Subscription: sub, set: s, let: make(chan struct{})}
	if !s.lingers {
		close(p.let)
	}
	s.all = append(s.all, p)
	s.open++
	s.most = max(s.most, s.open)
	return p, nil
}

// next says what becomes of those that are opened from now on.
func (s *puppets) next(lingers bool, opens func() error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lingers, s.opens = lingers, opens
}

// opened returns the consumers that were opened so far, oldest first.
func (s *puppets) opened() []*puppet {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.all)
}

// await returns consumer n, from 1, once it is open.
func (s *puppets) await(n int) *puppet {
	s.t.Helper()
	for over := time.After(patience); ; {
		if all := s.opened(); len(all) >= n {
			return all[n-1]
		}
		select {
		case <-over:
			s.t.Fatalf("no consumer %d was opened", n)
		case <-time.After(time.Millisecond):
		}
	}
}

// Lag implements ingress.Consumer.
func (p *puppet) Lag() (messages int64, known bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.broken != nil {
		panic(p.broken)
	}
	return p.lag, p.counts
}

// knows has the consumer say that so many messages wait at its broker, and less than none
// that it does not know that.
func (p *puppet) knows(messages int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lag, p.counts = max(messages, 0), messages >= 0
}

// Partitions implements ingress.Consumer.
func (p *puppet) Partitions() []ingress.Partition {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.broken != nil {
		panic(p.broken)
	}
	return slices.Clone(p.parts)
}

// has gives the consumer these partitions.
func (p *puppet) has(parts ...ingress.Partition) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.parts = parts
}

// mutes has Lag and Partitions panic.
func (p *puppet) mutes() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.broken = errors.New("no such map")
}

// Close implements ingress.Consumer.
func (p *puppet) Close(ctx context.Context) {
	p.mu.Lock()
	p.closes = true
	fault := p.fault
	p.mu.Unlock()
	defer func() {
		p.set.mu.Lock()
		defer p.set.mu.Unlock()
		p.set.open--
	}()
	select {
	case <-p.let:
	case <-ctx.Done():
		p.mu.Lock()
		p.cut = true
		p.mu.Unlock()
		<-p.let
	}
	if fault != nil {
		panic(fault)
	}
}

// closing reports whether Close was called.
func (p *puppet) closing() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closes
}

// isCut reports whether the context of Close has ended before the test let it return.
func (p *puppet) isCut() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cut
}

// breaks has Close panic.
func (p *puppet) breaks() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.fault = errors.New("closed twice")
}

// takes says that the consumer takes messages, and lost why it takes none.
func (p *puppet) takes()                    { p.OnState(messaging.State{Connected: true}) }
func (p *puppet) lost(why *messaging.Error) { p.OnState(messaging.State{Err: why}) }

// Causes for which a consumer takes no messages.
func away() *messaging.Error {
	return &messaging.Error{Kind: resilience.KindConnect, Err: errors.New("connection refused")}
}

func signInRefused() *messaging.Error {
	return messaging.Refused(messaging.ReasonSignIn, errors.New("no such user"))
}

// settled returns once the source has done all that follows from what happened so far, so
// that it does nothing more by itself.
func (r *rig) settled() {
	r.t.Helper()
	s := r.orders()
	if s == nil {
		return
	}
	// What the source does may end a consumer, and another one may start once that is gone.
	r.looked(s)
	r.await("the consumers that end to know that", func() bool {
		// Each has a goroutine of its own, as the source has.
		return !slices.ContainsFunc(strings.Split(stacks(), "\n\n"), func(stack string) bool {
			return strings.Contains(stack, "created by "+starter) && !strings.Contains(stack, pkg+".(*source).run(") && !strings.Contains(stack, pkg+".(*puppet).Close(")
		})
	})
	r.looked(s)
}

// pkg is the path of this package in a stack, and starter what starts the goroutines of an
// Engine.
const (
	pkg     = "github.com/ravindu-rev/ruralz/internal/gateway/eventsource"
	starter = "github.com/ravindu-rev/ruralz/internal/goroutine.(*Group).Go"
)

// looked returns once s has looked at what there was before.
func (r *rig) looked(s *source) {
	r.t.Helper()
	// It takes the second token once it is done with the first one.
	for range 2 {
		r.await("the source to look", func() bool {
			select {
			case s.looks <- struct{}{}:
				return true
			default:
				return r.orders() != s
			}
		})
	}
	r.await("the source to look", func() bool { return len(s.looks) == 0 || r.orders() != s })
}
