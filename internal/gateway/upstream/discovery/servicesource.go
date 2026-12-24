// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package discovery

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// ServiceSource owns the Endpoint set of one Upstream with kubernetes
// discovery: the Endpoints one port of a Service has in the EndpointSlices
// that the Node's shared watch of the Service keeps (Services). It is safe
// for concurrent use: Current never blocks, and SetMetrics and Close never
// wait for a request in flight.
type ServiceSource struct {
	reporter
	spec  Spec
	key   string
	host  string // of its Endpoints
	watch *serviceWatch
	hub   *Services

	cur atomic.Pointer[Set]

	// update serializes apply and guards the state below.
	update  sync.Mutex
	version uint64
	// applied and edition are the versions of the watch's state that the
	// published Set and its Endpoints come from; reason is what
	// serviceEndpoints said of them.
	applied, edition uint64
	reason           error
}

// NewServiceSource returns a ServiceSource for spec, which has
// discovery.type kubernetes, on the shared watch of its Service in
// o.Services. It makes no request and writes no gauge: Refresh lists the
// Service, unless the Node follows it already, and Run follows it.
func NewServiceSource(spec Spec, o Options) (*ServiceSource, error) {
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	if spec.Kubernetes == nil || o.Services == nil {
		return nil, fmt.Errorf("%w: a ServiceSource has kubernetes discovery and the Node's Services", ErrInvalidSpec)
	}
	// The Node's own namespace, written out or left out, is one Service.
	k := *spec.Kubernetes
	if k.Namespace == "" {
		k.Namespace = o.Services.namespace()
	}
	name := serviceName{namespace: k.Namespace, name: k.Service}
	s := &ServiceSource{
		spec:  spec,
		key:   Spec{Kubernetes: &k}.key(),
		host:  k.Service + "." + k.Namespace + ".svc",
		watch: o.Services.acquire(name),
		hub:   o.Services,
	}
	s.attach(&o)
	first := &Set{Status: Status{Type: spec.Type()}, key: s.key, owner: &s.reporter}
	if p := o.Previous; p != nil && p.key == s.key && len(p.Endpoints) > 0 {
		s.version = 1
		first.Endpoints, first.Version = p.Endpoints, 1
	}
	s.cur.Store(first)
	return s, nil
}

// Spec implements Provider.
func (s *ServiceSource) Spec() Spec { return s.spec }

// Dynamic implements Provider: a Service's Endpoints always can change.
func (s *ServiceSource) Dynamic() bool { return true }

// Current implements Provider.
func (s *ServiceSource) Current() *Set { return s.cur.Load() }

// Refresh implements Provider: it lists the Service when the Node knows
// nothing of it yet, and publishes the Set of what the Node knows. The
// delay is 0, as the watch tells every later change.
func (s *ServiceSource) Refresh(ctx context.Context) (*Set, time.Duration) {
	if s.isClosed() {
		return s.Current(), 0
	}
	s.watch.load(ctx)
	st, _ := s.watch.snapshot()
	return s.apply(&st), 0
}

// Run implements Provider: it publishes a new Set at each change the watch
// tells, the last of several at once.
func (s *ServiceSource) Run(ctx context.Context, onChange func(*Set)) {
	s.watch.begin()
	seen := s.Current().Version
	for {
		st, changed := s.watch.snapshot()
		set := s.apply(&st)
		if ctx.Err() != nil {
			return
		}
		if onChange != nil && set.Version != seen {
			seen = set.Version
			onChange(set)
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
		}
	}
}

// apply publishes the Set of st, unless it is of the state published or
// before it. While the watch fails, or its answer without an EndpointSlice
// is not accepted yet, the Endpoints stay the last good ones, with
// discovery_stale raised.
func (s *ServiceSource) apply(st *serviceState) *Set {
	s.update.Lock()
	defer s.update.Unlock()
	cur := s.cur.Load()
	if st.version <= s.applied {
		return cur
	}
	s.applied = st.version
	eps := cur.Endpoints
	if st.usable() && st.edition != s.edition {
		s.edition = st.edition
		next, reason := serviceEndpoints(st.slices, st.more, s.spec.Kubernetes, s.watch.name, s.host)
		s.reason = reason
		if next = normalize(next); !sameEndpoints(next, eps) {
			s.version++
			eps = next
		}
	}
	status := Status{Type: s.spec.Type(), LastRefresh: st.at, Failures: st.failures, Err: s.watch.describe(st)}
	switch {
	case st.err != nil:
		status.Stale = true
	case !st.usable():
		status.Stale, status.Failures = true, st.missing
	case status.Err == nil:
		status.Err = s.reason
	}
	set := &Set{Endpoints: eps, Version: s.version, Status: status, key: s.key, owner: &s.reporter}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return cur
	}
	s.cur.Store(set)
	s.setStaleLocked(status.Stale)
	return set
}

// Close clears the discovery_stale Node reason the source holds and gives
// up its use of the Service's watch, which ends with the last one. The
// owner stops Run (by canceling its context) before or after.
func (s *ServiceSource) Close() {
	if s.close() {
		s.hub.release(s.watch)
	}
}
