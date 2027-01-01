// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"errors"
	"fmt"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// errSourceLeft is a lease of a snapshot that is gone.
var errSourceLeft = errors.New("upstream: the snapshot of the event source is closed")

// sourceWay is the way to the brokers of an Upstream that an event source reads, as one
// snapshot has it. A consumer has connections of its own, also where the Node publishes
// to the same Upstream, and nothing but the way in common with the client that does
// (docs/architecture/07-multi-protocol.md "Topic ingress").
type sourceWay struct {
	way *way
	rt  *runtime
	// lends is what the snapshot lends the consumers.
	lends *access

	mu sync.Mutex
	// leases are those that belong to the snapshot.
	leases map[*lease]struct{}
}

var _ snapshot.BrokerWay = (*sourceWay)(nil)

// read adds the way of the event sources to u, compiled for a snapshot with the settings
// st, and follows the secrets from here on. Manager.mu is held.
func (b *broker) read(u *Upstream, st *settings, secrets secret.Store) error {
	a, err := b.rt.m.lend(st, secrets, u.handles.Credential)
	if err != nil {
		return err
	}
	w := &sourceWay{way: &st.broker.way, rt: b.rt, lends: a, leases: map[*lease]struct{}{}}
	a.follow(b.rt, w.rotated)
	u.sources = w
	return nil
}

// SourceWay returns the way to the brokers of the Upstream upstream for the event sources
// that read it (Config.Read).
func (s *Set) SourceWay(upstream string) (snapshot.BrokerWay, bool) {
	u, ok := s.ups[upstream]
	if !ok || u.sources == nil {
		return nil, false
	}
	return u.sources, true
}

// Lease implements snapshot.BrokerWay.
func (w *sourceWay) Lease(changed func()) (snapshot.BrokerLease, error) {
	l := &lease{way: w.way, changed: changed, of: w}
	if err := w.add(l, nil); err != nil {
		return nil, fmt.Errorf("upstream %q: %w", w.rt.name, err)
	}
	w.rt.m.ends.opened()
	return l, nil
}

// Keep implements snapshot.BrokerWay.
func (w *sourceWay) Keep(b snapshot.BrokerLease) bool {
	l, ok := b.(*lease)
	if !ok || l.way.route != w.way.route {
		return false
	}
	from := l.holder()
	if from == w {
		with, err := w.lends.material()
		return err == nil && l.with.equal(&with)
	}
	if w.add(l, &l.with) != nil {
		return false
	}
	l.moveTo(w)
	from.remove(l)
	return true
}

// errRotated is a lease whose values the secrets do not have any more.
var errRotated = errors.New("upstream: the secrets have other values")

// add makes l a lease of w with the values that the secrets have now, which have to be
// those of kept when that is not nil. A value that comes afterwards calls l.changed.
func (w *sourceWay) add(l *lease, kept *material) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	with, err := w.lends.material()
	switch {
	case err != nil:
		return err
	case kept != nil && !kept.equal(&with):
		return errRotated
	case !w.lends.hold():
		return errSourceLeft
	case kept == nil:
		l.with = with
	}
	w.leases[l] = struct{}{}
	w.rt.broker.addOpen(1)
	return nil
}

// remove ends what add began. The last one of a runtime that no snapshot has any more
// ends that too.
func (w *sourceWay) remove(l *lease) {
	w.mu.Lock()
	delete(w.leases, l)
	w.mu.Unlock()
	w.lends.close()
	w.rt.broker.addOpen(-1)
	w.rt.m.dropBroker(w.rt)
}

// rotated is told that a secret or a certificate has a new value, and tells the
// consumers that sign in with another one. The error is one of a value that no broker
// could take.
func (w *sourceWay) rotated() error {
	w.mu.Lock()
	with, err := w.lends.material()
	var tell []func()
	if err == nil {
		for l := range w.leases {
			if !l.with.equal(&with) {
				tell = append(tell, l.changed)
			}
		}
	}
	w.mu.Unlock()
	for _, f := range tell {
		f()
	}
	return err
}

// leave takes back what the snapshot lent, but for what its leases still have.
func (w *sourceWay) leave() {
	w.lends.unfollow()
	w.lends.close()
}

// lease is what one consumer has of a sourceWay: the values of the secrets that it signs
// in with for as long as it lives, and the certificates and the tokens as the snapshot has
// them that it belongs to.
type lease struct {
	way     *way
	with    material
	changed func()

	mu sync.Mutex
	// of is the way of that snapshot, and conns counts the connections that are open.
	of    *sourceWay
	conns int64
}

var (
	_ snapshot.BrokerLease = (*lease)(nil)
	_ owner                = (*lease)(nil)
)

// Connection implements snapshot.BrokerLease.
func (l *lease) Connection() messaging.Connection {
	return l.holder().rt.m.connection(l.way, &l.with, l)
}

// Release implements snapshot.BrokerLease.
func (l *lease) Release() {
	w := l.holder()
	w.remove(l)
	w.rt.m.ends.closed()
}

// holder returns the sourceWay that l belongs to.
func (l *lease) holder() *sourceWay {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.of
}

// moveTo makes l one of w. An Upstream of another name counts the open connections from
// then on.
func (l *lease) moveTo(w *sourceWay) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if from := l.of.rt; from != w.rt {
		from.poolAdd(emit.PoolActive, -l.conns)
		w.rt.poolAdd(emit.PoolActive, l.conns)
	}
	l.of = w
}

// lent implements owner.
func (l *lease) lent() *access { return l.holder().lends }

// count implements owner.
func (l *lease) count(d int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.conns += d
	l.of.rt.poolAdd(emit.PoolActive, d)
}

// refused implements owner.
func (l *lease) refused(e *messaging.Error) { l.holder().rt.broker.refused(e) }
