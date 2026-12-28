// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/stream"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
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
// replica learns of the record, and 9902 reports what happened.
type retirement struct {
	// kept is the record the data directory held at start, which the leader
	// has yet to commit; nil for none.
	kept *signed.Envelope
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

// retiredAtStart reports whether the replica must not serve 8090 and 8091 at
// all: its Control Store holds the retirement record of its deployment, or
// its data directory holds one a Node presented before the leader could
// commit it, which the leader is then given again. A record in the data
// directory that names this deployment no longer is without effect.
func (r *replica) retiredAtStart() (bool, error) {
	raw, held, err := r.dir.Retirement()
	if err != nil {
		return false, err
	}
	var record signed.Envelope
	if held {
		if record, err = signed.ParseEnvelope(raw); err != nil {
			return false, fmt.Errorf("the retirement record in %s: %w", r.dir.Root, err)
		}
	}
	var retired bool
	var readErr error
	if err := r.store.View(func(v controlstore.View) {
		if retired, readErr = stream.Retired(v); retired || readErr != nil || !held {
			return
		}
		if retired, readErr = stream.OwnRetirement(v, record); retired {
			r.retirement.kept = &record
		}
	}); err != nil {
		return false, err
	}
	return retired, readErr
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

// endService closes 8090 and 8091 for good. The requests in flight have
// retireBound to end.
func (r *replica) endService(ctx context.Context) {
	if r.retirement.over.Swap(true) {
		return
	}
	r.bound.Store(false)
	r.log.ErrorContext(ctx, "this deployment is retired: it serves neither 8090 nor 8091 any more", slog.String(catalog.KeyReason, detailRetired))
	if r.up.Load() { // Else the start sends it with READY=1.
		r.syncStatus(ctx)
	}
	bounded, cancel := context.WithTimeout(ctx, retireBound)
	defer cancel()
	var wg sync.WaitGroup
	for _, srv := range []*http.Server{r.api, r.stream} {
		wg.Go(func() {
			if err := srv.Shutdown(bounded); errors.Is(err, context.DeadlineExceeded) {
				_ = srv.Close()
			}
		})
	}
	wg.Wait()
}

// leadUntilRetired runs every service's leader half for one term, or until
// the Control Store holds the retirement record of this deployment: from
// then on nothing polls a Git source, builds, promotes or writes a status
// that the deployment in its place now writes, and each service only ends what
// it has outside of the deployment.
func (r *replica) leadUntilRetired(term context.Context) {
	ctx, cancel := context.WithCancel(term)
	defer cancel()
	var watch sync.WaitGroup
	watch.Go(func() {
		select {
		case <-r.retirement.committed:
			cancel()
		case <-ctx.Done():
		}
	})
	select {
	case <-r.retirement.committed:
	default:
		r.leadServices(ctx)
	}
	cancel()
	watch.Wait()
	select {
	case <-r.retirement.committed:
		r.leaveServices(term)
	default:
	}
}
