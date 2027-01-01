// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"maps"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

// service is one part of Ruralz Control beside a replica's core, such as
// the Git sources or the Control Stream: what it runs, what the leader
// answers its replicas and relays, and what it serves on 8091. The replica owns its
// goroutines: each function returns once its context ends.
type service struct {
	name string
	// run runs on every replica until the replica stops; nil runs nothing.
	run func(ctx context.Context)
	// lead runs on the leader for one term; nil runs nothing.
	lead func(ctx context.Context)
	// leave runs on the leader instead of lead once the deployment is
	// retired, and ends what the service has outside of it; nil runs nothing.
	leave func(ctx context.Context)
	// status is what the leader does with the status-forwarding kinds that the
	// service sends, on a replica and, where the kind says so, on a regional relay.
	status map[string]controlstore.StatusKind
	// stream serves path prefixes on 8091.
	stream map[string]http.Handler
	// drain ends what the service serves as the replica stops, without
	// waiting for it; nil does nothing.
	drain func()
}

// buildServices builds the services that a replica runs, in the order they
// start. It runs once the Control Store, the keys and the CAs are open and
// before anything serves, so no service meets a request early. A service
// that sets a field of the replica for others comes before them.
func (r *replica) buildServices() ([]service, error) {
	return build(
		r.revocationService,
		r.streamService,
		r.gitService,
		r.crdService,
		r.conversionService,
		r.rolloutService,
		r.relayService,
	)
}

// build builds services in their order.
func build(builders ...func() (service, error)) ([]service, error) {
	out := make([]service, 0, len(builders))
	for _, b := range builders {
		s, err := b()
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// startServices runs every service's replica half.
func (r *replica) startServices() {
	for _, s := range r.services {
		if s.run != nil {
			r.run(s.name, func() { s.run(r.ctx) })
		}
	}
}

// leadServices runs every service's leader half for one term and returns
// once each ended.
func (r *replica) leadServices(term context.Context) {
	halves, term := goroutine.NewGroup(term)
	for _, s := range r.services {
		if s.lead != nil {
			halves.Go(func() { s.lead(term) })
		}
	}
	halves.Wait()
}

// leaveServices has every service of a retired deployment end what it has
// outside of it, and returns once each did or the term ended.
func (r *replica) leaveServices(term context.Context) {
	halves, term := goroutine.NewGroup(term)
	for _, s := range r.services {
		if s.leave != nil {
			halves.Go(func() { s.leave(term) })
		}
	}
	halves.Wait()
}

// drainServices ends what the services serve, as the replica stops.
func (r *replica) drainServices() {
	for _, s := range r.services {
		if s.drain != nil {
			r.guarded(s.name, s.drain)
		}
	}
}

// statusKinds returns what the leader does with each status-forwarding kind of its
// replicas and regional relays: those of the replica itself, and those of its
// services. It is the one list of what a relay may send (StatusKind.Relays); the
// Control Store takes its own report beside them.
func (r *replica) statusKinds() map[string]controlstore.StatusKind {
	kinds := map[string]controlstore.StatusKind{
		statusCertificates:   {Answer: r.answerCertificates, Relays: true},
		statusConfigApplied:  {Answer: r.answerConfigApplied},
		join.StatusRelayJoin: {Answer: r.joiner.PassedOn},
	}
	for _, s := range r.services {
		maps.Copy(kinds, s.status)
	}
	return kinds
}

// streamMux is 8091: the services' path prefixes, and UNIMPLEMENTED for
// every other call.
func (r *replica) streamMux() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", unimplemented)
	for _, s := range r.services {
		for prefix, h := range s.stream {
			mux.Handle(prefix, h)
		}
	}
	return mux
}
