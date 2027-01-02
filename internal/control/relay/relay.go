// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package relay is the Plugin pull relay of Ruralz Control
// (docs/architecture/04-control-plane-and-gitops.md "Plugin pull relay"):
// a read-only OCI distribution pull API on 8091 that serves an enrolled
// Node the artifacts the recorded Revisions of its Environment name, with
// their signatures, by digest.
//
// Each object is fetched once per replica, from a registry of the
// registries[] allowlist, into a disk cache keyed by digest, so the pulls
// of a fleet end at Ruralz Control; what no recorded Revision names any
// more is evicted. The files those Revisions pin by digest come from no
// registry but from the content store, through the same cache. The relay
// checks every digest and no signature: a Node verifies both, as it verifies
// a registry pull, so a replica that serves other content only makes the pull
// fail.
package relay

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/relayref"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Prefix is the path prefix of the API on 8091.
const Prefix = relayref.Base

// Limits (target values of docs/architecture/04-control-plane-and-gitops.md
// "Plugin pull relay"); an object is bounded as a Node's own pull bounds
// it.
const (
	// MaxFetches is how many registry requests a replica has in flight.
	MaxFetches = 8
	// MaxReads is how many pinned files a replica reads from the content
	// store at once, each whole in memory.
	MaxReads = 2
	// ListingAge is how long a listing of an artifact's signatures answers
	// before the registry is asked again.
	ListingAge = time.Minute
	// FailureHold is how long a failed fetch answers every request for its
	// object before the registry is asked again.
	FailureHold = 5 * time.Second
	// SweepInterval is how often the cache is swept beside the sweep after
	// every change of what the recorded Revisions name.
	SweepInterval = time.Hour
)

// Errors of a pull.
var (
	// errUnknown reports a name or digest no recorded Revision of the
	// Node's Environment leads to.
	errUnknown = errors.New("relay: no recorded Revision of the Node's Environment names it")
	// errNotAllowed reports a registry the allowlist does not hold, or one
	// whose credentials cannot be read.
	errNotAllowed = errors.New("relay: the registry is not usable")
	// errStopped reports a relay that stopped.
	errStopped = errors.New("relay: stopped")
	// errPanicked reports a fetch that panicked.
	errPanicked = errors.New("relay: the fetch panicked")
)

// Store is what the relay reads of the Control Store.
type Store interface {
	View(fn func(controlstore.View)) error
	Changed() <-chan struct{}
	Content(ctx context.Context, d controlstore.Digest) (controlstore.Object, error)
}

// Meter is what the relay needs of the replica's metric registry.
type Meter interface {
	Counter(name string, values ...string) (emit.Counter, error)
	GaugeFunc(name string, values []string, f func() int64) error
}

// Options configure a Relay.
type Options struct {
	// Store holds the recorded Revisions with the files they pin, and the
	// enrolled Nodes. Required.
	Store Store
	// Admit returns the enrolled Node a request's client certificate
	// names, or why it is refused: the Control Stream's own check.
	// Required.
	Admit func(v controlstore.View, p controlstream.Peer) (fleet.Node, error)
	// Serving says why the replica would not keep a Control Stream of a Node
	// now, nil while it would. The base path answers with it, so a Node asks
	// there before it leaves the address it uses for this one. nil is a
	// replica that always would.
	Serving func() error
	// Registry opens a repository of the registries[] allowlist with the
	// credentials bound to its host, and fails for every other host.
	// Required.
	Registry func(registry, repository string) (*signing.Repository, error)
	// Dir is the cache's directory. Required.
	Dir string
	// Meter holds the ruralz_control_relay_* series. Required.
	Meter Meter
	// Clock ages listings and failures; nil is clock.Real().
	Clock clock.Clock
	// Logger takes failed fetches; nil discards them.
	Logger *slog.Logger
}

// Relay is a replica's Plugin pull relay: the handler of Prefix, and Run,
// which evicts. It is safe for concurrent use.
type Relay struct {
	o        Options
	clk      clock.Clock
	log      *slog.Logger
	cache    *cache
	retained *retained
	met      metrics
	// slots holds one entry per registry request in flight, and reads one
	// per pinned file being read from the content store.
	slots, reads chan struct{}

	mu        sync.Mutex
	artifacts map[string]*artifact
	flights   map[string]*flight
	stopped   bool
	// fetches are the goroutines of the flights.
	fetches goroutine.Group
}

// New opens the cache in o.Dir and returns the relay.
func New(o Options) (*Relay, error) {
	if o.Store == nil || o.Admit == nil || o.Registry == nil || o.Dir == "" || o.Meter == nil {
		return nil, errors.New("relay: New needs a store, an admission check, a registry client, a directory and a meter")
	}
	r := &Relay{
		o: o, clk: o.Clock, log: o.Logger, retained: newRetained(), slots: make(chan struct{}, MaxFetches), reads: make(chan struct{}, MaxReads),
		artifacts: map[string]*artifact{}, flights: map[string]*flight{},
	}
	if r.clk == nil {
		r.clk = clock.Real()
	}
	if r.log == nil {
		r.log = slog.New(slog.DiscardHandler)
	}
	var err error
	if r.cache, err = openCache(o.Dir); err != nil {
		return nil, err
	}
	if r.met, err = newMetrics(o.Meter, r.cache); err != nil {
		return nil, err
	}
	return r, nil
}

// Run evicts what the recorded Revisions no longer name, after each change
// of them and every SweepInterval, until ctx ends; it then ends the
// fetches in flight and returns once they did. A panic where the result of a
// fetch is recorded goes on in Run.
func (r *Relay) Run(ctx context.Context) {
	defer r.stop()
	t := r.clk.NewTimer(SweepInterval)
	defer t.Stop()
	var swept uint64
	due := true
	for {
		changed := r.o.Store.Changed()
		if gen, err := r.generation(); err != nil {
			r.log.WarnContext(ctx, "recorded Revisions not read; the Plugin pull relay evicts nothing", catalog.KeyError, err.Error())
		} else if due || gen != swept {
			if err := r.evict(); err != nil {
				r.log.WarnContext(ctx, "Plugin pull relay cache not swept", catalog.KeyError, err.Error())
			}
			swept, due = gen, false
		}
		select {
		case <-ctx.Done():
			return
		case <-r.fetches.Faulted():
			return
		case <-changed:
		case <-t.C():
			due = true
			t.Reset(SweepInterval)
		}
	}
}

// generation returns a number that changes with the artifacts the recorded
// Revisions name and the files they pin.
func (r *Relay) generation() (uint64, error) {
	_, gen, err := r.names()
	return gen, err
}

// names returns every artifact a recorded Revision names, and every file one
// pins.
func (r *Relay) names() (offer, uint64, error) {
	var all offer
	var gen uint64
	var rerr error
	if err := r.o.Store.View(func(v controlstore.View) { all, gen, rerr = r.retained.all(v) }); err != nil {
		return offer{}, 0, fmt.Errorf("relay: read the Control Store: %w", err)
	}
	return all, gen, rerr
}

// evict removes from the cache what no recorded Revision leads to: every
// object that is neither an artifact's, nor one of its signatures', nor a
// pinned file. An object evicted while a request needs it is fetched again.
func (r *Relay) evict() error {
	all, _, err := r.names()
	if err != nil {
		return err
	}
	keep, listings := all.files, map[string]bool{}
	for _, ref := range all.artifacts {
		a := r.artifact(ref)
		listings[a.name] = true
		a.objects(func(d revision.Digest) { keep[d] = true })
	}
	now := r.clk.Now()
	r.mu.Lock()
	for name := range r.artifacts {
		if !listings[name] {
			delete(r.artifacts, name)
		}
	}
	for key, f := range r.flights {
		if f.ended && !now.Before(f.until) {
			delete(r.flights, key)
		}
	}
	r.mu.Unlock()
	return r.cache.sweep(keep, listings)
}

// stop refuses new fetches, ends those in flight and waits for them.
func (r *Relay) stop() {
	r.mu.Lock()
	r.stopped = true
	for _, f := range r.flights {
		f.cancel()
	}
	r.mu.Unlock()
	r.fetches.Wait()
}
