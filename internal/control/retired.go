// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/stream"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// retireBound bounds how long the requests in flight on 8090 and 8091 have
// to end once this replica's deployment is retired (target).
const retireBound = 10 * time.Second

// detailRetired is the detail of the listeners_unbound reason of /readyz on
// a retired replica.
const detailRetired = "a retirement record names this deployment, which a restored one replaced"

// retirement ends a deployment for good, once a deployment restored from
// its backup took its place
// (docs/architecture/04-control-plane-and-gitops.md "Backup, restore and
// postgres"): a retirement record its trust root signed names it, which a
// Node presented to this replica or the Control Store holds. The replica
// then serves neither 8090 nor 8091 and takes no forwarded request and no
// joining replica, while 8092 keeps the Control Store going, so every other
// replica learns of the record, and 9902 reports what happened. A regional relay
// ends its 8091 alike, by the record that a Node gave it or that the home Region
// sent.
type retirement struct {
	// told is closed when a Node presented the record, committed when the
	// Control Store holds it.
	told, committed chan struct{}
	once            sync.Once
	// over is set once this replica serves no more.
	over atomic.Bool
}

// newRetirement returns the state of a replica that serves.
func newRetirement() *retirement {
	return &retirement{told: make(chan struct{}), committed: make(chan struct{})}
}

// heldRetirement returns the retirement record that the data directory keeps,
// one that a Node presented before the leader could commit it, if there is any.
func (r *replica) heldRetirement() (record signed.Envelope, held bool, err error) {
	raw, held, err := r.dir.Retirement()
	if err != nil || !held {
		return signed.Envelope{}, false, err
	}
	if record, err = signed.ParseEnvelope(raw); err != nil {
		return signed.Envelope{}, false, fmt.Errorf("the retirement record in %s: %w", r.dir.Root, err)
	}
	return record, true, nil
}

// retiredAtStart reports whether the replica must not serve 8090 and 8091 at
// all: its Control Store holds the retirement record of its deployment, or
// its data directory does, which the Control Stream then gives the leader
// again. A record in the data directory that names this deployment no longer is
// without effect.
func (r *replica) retiredAtStart() (bool, error) {
	record, held, err := r.heldRetirement()
	if err != nil {
		return false, err
	}
	var retired, kept bool
	var readErr error
	if err := r.store.View(func(v controlstore.View) {
		if retired, readErr = stream.Retired(v); retired || readErr != nil || !held {
			return
		}
		kept, readErr = stream.OwnRetirement(v, record)
	}); err != nil {
		return false, err
	}
	if kept {
		r.nodes.Retire(record)
	}
	return retired || kept, readErr
}

// onRetired takes the retirement record a Node presented, which names this
// deployment: the data directory keeps it first, so a replica that stops
// before the leader committed the record, as in a minority without a
// leader, serves no more after its next start either.
func (r *replica) onRetired(record signed.Envelope) {
	raw, err := json.Marshal(record)
	if err == nil {
		err = r.dir.SetRetirement(raw)
	}
	if err != nil {
		r.log.Error("keep the retirement record", slog.String(catalog.KeyError, err.Error()))
	}
	r.retirement.once.Do(func() { close(r.retirement.told) })
}

// watchRetirement ends the service of this replica once a Node presented
// the retirement record of its deployment or the Control Store holds it,
// and the services of its leader terms once the Control Store does.
func (r *replica) watchRetirement(ctx context.Context) {
	told := r.retirement.told
	for {
		// The next change is taken before the state is read, so none is
		// missed.
		changed := r.store.Changed()
		held, err := r.holdsRetirement()
		if errors.Is(err, controlstore.ErrClosed) {
			return
		}
		if err != nil {
			r.log.ErrorContext(ctx, "read the retirement records", slog.String(catalog.KeyError, err.Error()))
		}
		if held {
			close(r.retirement.committed)
			r.endService(ctx)
			return
		}
		select {
		case <-told:
			told = nil
			r.endService(ctx)
		case <-changed:
		case <-ctx.Done():
			return
		}
	}
}

// holdsRetirement reports whether the Control Store holds the retirement
// record of this deployment.
func (r *replica) holdsRetirement() (bool, error) {
	var held bool
	var readErr error
	if err := r.store.View(func(v controlstore.View) { held, readErr = stream.Retired(v) }); err != nil {
		return false, err
	}
	return held, readErr
}

// endService closes 8090 and 8091 for good, a relay its 8091. The requests in
// flight have retireBound to end.
func (r *replica) endService(ctx context.Context) {
	if r.retirement.over.Swap(true) {
		return
	}
	r.bound.Store(false)
	if r.isRelay() {
		r.log.ErrorContext(ctx, "this deployment is retired: its relay serves 8091 no more", slog.String(catalog.KeyReason, detailRetired))
	} else {
		r.log.ErrorContext(ctx, "this deployment is retired: it serves neither 8090 nor 8091 any more", slog.String(catalog.KeyReason, detailRetired))
	}
	if r.up.Load() { // Else it follows once the replica began.
		r.syncStatus(ctx)
	}
	bounded, cancel := context.WithTimeout(ctx, retireBound)
	defer cancel()
	closeServers(bounded, r.api, r.stream)
}

// leadUntilRetired runs every service's leader half for one term, or until
// the Control Store holds the retirement record of this deployment: from
// then on nothing polls a Git source, builds, promotes or writes a status
// that the deployment in its place now writes, and each service only ends what
// it has outside of the deployment.
func (r *replica) leadUntilRetired(term context.Context) {
	r.leadUntil(term, r.retirement.committed)
	select {
	case <-r.retirement.committed:
		r.leaveServices(term)
	default:
	}
}

// leadUntil runs every service's leader half until term ends or over is closed.
func (r *replica) leadUntil(term context.Context, over <-chan struct{}) {
	ctx, cancel := context.WithCancel(term)
	var watch goroutine.Group
	defer watch.Wait()
	defer cancel()
	watch.Go(func() {
		select {
		case <-over:
			cancel()
		case <-ctx.Done():
		}
	})
	select {
	case <-over:
	default:
		r.leadServices(ctx)
	}
}
