// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package resolver

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// maxConcurrentReads bounds the remote reads one Resolve runs at once.
const maxConcurrentReads = 8

// Failures of remote references; their messages carry no value.
var (
	// errNoKey is a kubernetes or vault reference without a key, which the
	// schema refuses offline (RZ-CFG-005).
	errNoKey = errors.New("a kubernetes or vault reference needs a key")
	// errNoEntry is a key the secret does not hold, or for vault holds as
	// no string.
	errNoEntry = errors.New("the secret holds no such key")
	// errMoved is a remote secret that stopped being followed while
	// Resolve read others: ResolveWithRetry tries again.
	errMoved = errors.New("the secret stopped being followed while the Revision resolved; resolving again")
)

// groupKey identifies a remote secret: one Kubernetes Secret or Vault
// path, whose keys several references may name.
type groupKey struct {
	provider string
	name     string
}

func compareGroups(a, b groupKey) int {
	return cmp.Or(cmp.Compare(a.provider, b.provider), cmp.Compare(a.name, b.name))
}

// remoteRefs is the references of one Store to one remote secret.
type remoteRefs struct {
	key  groupKey
	refs []secret.Ref // sorted
}

// remoteGroup is a remote secret the active Store references: the latest
// state its provider gave, read or observed, and the follower that keeps
// it current. Guarded by Resolver.mu.
type remoteGroup struct {
	key groupKey
	// entries is the latest state; its values serve new references of the
	// secret without another read (a second read of a dynamic Vault secret
	// would give other credentials).
	entries secret.Entries
	// cancel stops the follower; nil until Run starts it.
	cancel context.CancelFunc
}

// readResult is one remote read of a Resolve.
type readResult struct {
	entries secret.Entries
	err     error
}

// planReads returns the remote secrets Resolve must read: those of
// references the active Store does not hold whose secret is not followed.
func (r *Resolver) planReads(refs []secret.Ref) []groupKey {
	r.mu.Lock()
	defer r.mu.Unlock()
	active := r.active.Load()
	need := map[groupKey]bool{}
	for _, ref := range refs {
		p := string(ref.Provider)
		if p != providerKubernetes && p != providerVault || ref.Key == "" {
			continue
		}
		if _, ok := active.cells[ref]; ok {
			continue
		}
		key := groupKey{provider: p, name: ref.Name}
		if _, ok := r.groups[key]; !ok {
			need[key] = true
		}
	}
	return slices.SortedFunc(maps.Keys(need), compareGroups)
}

// readRemote reads keys, at most maxConcurrentReads at once, with no lock
// held: a provider without a client fails each of its secrets with the
// reason the Node has none. A panic of a read ends the others and goes on in
// readRemote (docs/architecture/03-data-plane.md "Goroutines").
func (r *Resolver) readRemote(ctx context.Context, keys []groupKey) map[groupKey]readResult {
	var mu sync.Mutex
	out := make(map[groupKey]readResult, len(keys))
	put := func(key groupKey, res readResult) {
		mu.Lock()
		defer mu.Unlock()
		out[key] = res
	}
	reads, ctx := goroutine.NewGroup(ctx)
	sem := make(chan struct{}, maxConcurrentReads)
	for _, key := range keys {
		remote := r.remotes[key.provider]
		if remote == nil {
			put(key, readResult{err: r.unavailable[key.provider]})
			continue
		}
		reads.Go(func() {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				put(key, readResult{err: errCanceled})
				return
			}
			defer func() { <-sem }()
			e, err := remote.Read(ctx, key.name)
			put(key, readResult{entries: e, err: err})
		})
	}
	reads.Wait()
	return out
}

// resolveRemote adds the remote reference ref to st: its value from the
// followed secret's latest state, or from this Resolve's read, which st
// then hands to Activate.
func (rs *resolution) resolveRemote(ref secret.Ref, st *store, reads map[groupKey]readResult) {
	if ref.Key == "" {
		rs.failRef(ref, errNoKey)
		return
	}
	key := groupKey{provider: string(ref.Provider), name: ref.Name}
	var e secret.Entries
	if g, ok := rs.r.groups[key]; ok {
		e = g.entries
	} else if res, ok := reads[key]; ok {
		if res.err != nil {
			rs.failRef(ref, res.err)
			return
		}
		e = res.entries
		st.reads[key] = e
	} else {
		rs.failRef(ref, errMoved)
		return
	}
	val, ok := e.Values[ref.Key]
	if !ok {
		rs.failRef(ref, fmt.Errorf("%w %q", errNoEntry, ref.Key))
		return
	}
	if c := rs.newCell(ref, val); c != nil {
		st.cells[ref] = c
		st.checked[ref] = c.load().version
	}
}

// remoteGroups groups the remote references of refs by secret.
func remoteGroups(refs []secret.Ref) []remoteRefs {
	by := map[groupKey][]secret.Ref{}
	for _, ref := range refs {
		if p := string(ref.Provider); p == providerKubernetes || p == providerVault {
			key := groupKey{provider: p, name: ref.Name}
			by[key] = append(by[key], ref)
		}
	}
	out := make([]remoteRefs, 0, len(by))
	for _, key := range slices.SortedFunc(maps.Keys(by), compareGroups) {
		out = append(out, remoteRefs{key: key, refs: by[key]})
	}
	return out
}

// adoptLocked makes the remote secrets of st, which Activate makes
// current, the followed set: a secret st's Resolve read is followed from
// that read, one no Store follows any more from a fresh read (its
// follower reads first), and a followed secret st does not reference is
// dropped, its follower stopped. The latest state of each followed secret
// is applied again to st's references whose last examination failed, so
// a value the previous uses refused serves once st's uses accept it.
func (r *Resolver) adoptLocked(ctx context.Context, st *store, now time.Time) {
	want := make(map[groupKey]bool, len(st.remotes))
	for _, rg := range st.remotes {
		want[rg.key] = true
		if _, ok := r.groups[rg.key]; ok {
			continue
		}
		g := &remoteGroup{key: rg.key}
		if e, ok := st.reads[rg.key]; ok {
			g.entries = e
			delete(st.reads, rg.key)
		}
		r.groups[rg.key] = g
	}
	for _, e := range st.reads {
		e.Clear()
	}
	st.reads = nil
	for key, g := range r.groups {
		if !want[key] {
			r.dropLocked(g)
		}
	}
	for _, rg := range st.remotes {
		g := r.groups[rg.key]
		if g.entries.Values == nil {
			continue
		}
		for _, ref := range rg.refs {
			if c := st.cells[ref]; c.failed {
				r.refreshRemoteLocked(ctx, st, c, g.entries, now)
			}
		}
	}
}

// dropLocked stops following g and forgets its state.
func (r *Resolver) dropLocked(g *remoteGroup) {
	if g.cancel != nil {
		g.cancel()
	}
	delete(r.groups, g.key)
	g.entries.Clear()
	g.entries = secret.Entries{}
}

// follow starts a follower, owned by Run (r.followers), for every followed
// secret without one.
func (r *Resolver) follow(ctx context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, key := range slices.SortedFunc(maps.Keys(r.groups), compareGroups) {
		g := r.groups[key]
		remote := r.remotes[key.provider]
		if g.cancel != nil || remote == nil {
			continue
		}
		fctx, cancel := context.WithCancel(ctx)
		g.cancel = cancel
		from := secret.Entries{State: g.entries.State}
		r.followers.Go(func() {
			remote.Follow(fctx, key.name, from, func(e secret.Entries, err error) { r.observe(fctx, g, e, err) })
		})
	}
}

// stopFollowers stops every follower; Run then waits for them.
func (r *Resolver) stopFollowers() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, g := range r.groups {
		if g.cancel != nil {
			g.cancel()
			g.cancel = nil
		}
	}
}

// observe applies one state of a followed secret, or a failure to observe
// it, to the active Store's references to it, as a poll applies a file:
// a new value that passes every use check replaces the value at a new
// version; a failure, a missing key or a refused value keeps the last
// value, counts ruralz_config_secret_rotation_failures_total for the
// provider once per distinct failure, logs a warning and raises
// secret_rotation_failed until the reference reads well again. Watchers
// receive the new values on the next cycle, which observe starts.
func (r *Resolver) observe(ctx context.Context, g *remoteGroup, e secret.Entries, err error) {
	if !r.applyObserved(ctx, g, e, err) {
		e.Clear()
		return
	}
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

// applyObserved is the part of observe under the lock. It returns false when g
// is not followed any more.
func (r *Resolver) applyObserved(ctx context.Context, g *remoteGroup, e secret.Entries, err error) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ctx.Err() != nil || r.groups[g.key] != g {
		return false
	}
	now := r.clock.Now()
	st := r.active.Load()
	var refs []secret.Ref
	for _, rg := range st.remotes {
		if rg.key == g.key {
			refs = rg.refs
			break
		}
	}
	if err != nil {
		fp := failedFingerprint(err)
		for _, ref := range refs {
			r.failLocked(ctx, st.cells[ref], err, fp, now)
		}
	} else {
		g.entries.Clear()
		g.entries = e
		for _, ref := range refs {
			r.refreshRemoteLocked(ctx, st, st.cells[ref], e, now)
		}
	}
	r.syncDegradedLocked(st)
	return true
}

// refreshRemoteLocked applies the state e of c's secret to c.
func (r *Resolver) refreshRemoteLocked(ctx context.Context, st *store, c *cell, e secret.Entries, now time.Time) {
	val, ok := e.Values[c.ref.Key]
	if !ok {
		err := fmt.Errorf("%w %q", errNoEntry, c.ref.Key)
		r.failLocked(ctx, c, err, failedFingerprint(err), now)
		return
	}
	cur := c.load().val.Reveal()
	same := bytes.Equal(cur, val)
	clear(cur)
	if same && !c.failed {
		return
	}
	if err := st.check(c.ref, val); err != nil {
		r.failLocked(ctx, c, err, failedFingerprint(err), now)
		return
	}
	c.examined(fingerprint{}, now)
	if same {
		return
	}
	c.set(val, r.nextVersionLocked())
	r.log.InfoContext(ctx, msgRotated,
		slog.String(catalog.KeyProvider, string(c.ref.Provider)),
		slog.String(catalog.KeyReference, c.ref.String()))
}
