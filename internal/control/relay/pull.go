// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package relay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// kind is a kind of object the API serves, in the order of kindNames.
type kind uint8

// Kinds.
const (
	kindManifest kind = iota
	kindBlob
	kindReferrers
)

// artifact is an artifact a recorded Revision names, with what the relay
// learned of it.
type artifact struct {
	ref signing.Reference
	// name is ref's text, REGISTRY/REPOSITORY@sha256:<64 hex>.
	name string
	// load reads what the cache holds, once.
	load sync.Once

	mu sync.Mutex
	// manifest is its manifest, nil until it is in the cache.
	manifest *manifest
	// signatures is the last listing of its signatures, its At zero before
	// the first.
	signatures listing
	// signed holds the manifests of those signatures that are in the
	// cache.
	signed map[revision.Digest]*manifest
}

// manifest is a manifest in the cache with the blobs it names; it does not
// change.
type manifest struct {
	desc  signing.Descriptor
	blobs map[revision.Digest]signing.Descriptor
}

// newManifest reads the manifest raw of digest d. One that does not parse
// names no blob: the Node that pulls it says what is wrong with it.
func newManifest(d revision.Digest, raw []byte) *manifest {
	m := &manifest{desc: signing.Descriptor{MediaType: signing.MediaTypeImageManifest, Digest: d, Size: int64(len(raw))}}
	c, err := signing.ParseManifest(raw)
	if err != nil {
		return m
	}
	m.desc.MediaType = c.MediaType
	m.blobs = make(map[revision.Digest]signing.Descriptor, len(c.Blobs))
	for _, b := range c.Blobs {
		m.blobs[b.Digest] = b
	}
	return m
}

// object is a manifest or blob the relay may serve.
type object struct {
	kind kind
	desc signing.Descriptor
	// limit is the most bytes the relay fetches of it: what a Node's own
	// pull takes.
	limit int64
}

// artifact returns the relay's record of the artifact ref, with what the
// cache holds of it.
func (r *Relay) artifact(ref signing.Reference) *artifact {
	name := ref.String()
	r.mu.Lock()
	a := r.artifacts[name]
	if a == nil {
		a = &artifact{ref: ref, name: name, signed: map[revision.Digest]*manifest{}}
		r.artifacts[name] = a
	}
	r.mu.Unlock()
	a.load.Do(func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if raw, ok := r.cache.read(ref.Digest, signing.MaxManifestBytes); ok {
			a.manifest = newManifest(ref.Digest, raw)
		}
		a.signatures, _ = r.cache.loadListing(name)
		for _, s := range a.signatures.Signatures {
			if raw, ok := r.cache.read(s.Digest, signing.MaxSignatureBytes); ok {
				a.signed[s.Digest] = newManifest(s.Digest, raw)
			}
		}
	})
	return a
}

// objects calls fn with the digest of every object of a and of its
// signatures the relay knows of, those it never fetched included.
func (a *artifact) objects(fn func(revision.Digest)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	fn(a.ref.Digest)
	of := func(m *manifest) {
		if m == nil {
			return
		}
		for d := range m.blobs {
			fn(d)
		}
	}
	of(a.manifest)
	for _, s := range a.signatures.Signatures {
		fn(s.Digest)
		of(a.signed[s.Digest])
	}
}

// find returns the object of kind k and digest d among refs, the artifacts
// of the repository a Node asked, the newest Revision's first, with the
// artifact it belongs to: first in what the relay knows of them, then in
// what their registry says, which a replica that did not serve the pull's
// earlier requests needs. errUnknown reports an object of none of them.
func (r *Relay) find(ctx context.Context, refs []signing.Reference, k kind, d revision.Digest) (*artifact, object, error) {
	for _, learn := range []bool{false, true} {
		var failed error
		for _, ref := range refs {
			a := r.artifact(ref)
			o, ok, err := r.among(ctx, a, k, d, learn)
			if ok {
				return a, o, nil
			}
			if ctx.Err() != nil {
				return nil, object{}, ctx.Err()
			}
			if failed == nil {
				failed = err
			}
		}
		if failed != nil {
			return nil, object{}, failed
		}
	}
	return nil, object{}, errUnknown
}

// among looks the object up among those of a and its signatures, asking
// the registry for what the relay does not know yet when learn is true.
func (r *Relay) among(ctx context.Context, a *artifact, k kind, d revision.Digest, learn bool) (object, bool, error) {
	if k == kindManifest && d == a.ref.Digest {
		m, err := r.manifest(ctx, a, true)
		if err != nil {
			return object{}, false, err
		}
		return object{kind: k, desc: m.desc, limit: signing.MaxManifestBytes}, true, nil
	}
	m, err := r.manifest(ctx, a, learn)
	if err != nil {
		return object{}, false, err
	}
	if k == kindBlob && m != nil {
		if desc, ok := m.blobs[d]; ok {
			return object{kind: k, desc: desc, limit: signing.MaxArtifactBytes}, true, nil
		}
	}
	signatures, err := r.signatures(ctx, a, learn)
	if err != nil {
		return object{}, false, err
	}
	var failed error
	for _, s := range signatures {
		if k == kindManifest {
			if s.Digest == d {
				return object{kind: k, desc: s, limit: signing.MaxSignatureBytes}, true, nil
			}
			continue
		}
		sm, err := r.signature(ctx, a, s, learn)
		if err != nil && failed == nil && !errors.Is(err, signing.ErrNotFound) {
			failed = err
		}
		if sm == nil {
			continue
		}
		if desc, ok := sm.blobs[d]; ok {
			return object{kind: k, desc: desc, limit: signing.MaxSignatureBytes}, true, nil
		}
	}
	return object{}, false, failed
}

// manifest returns a's manifest, fetching it when learn is true; nil when
// the relay does not have it and learn is false.
func (r *Relay) manifest(ctx context.Context, a *artifact, learn bool) (*manifest, error) {
	a.mu.Lock()
	m := a.manifest
	a.mu.Unlock()
	if m != nil || !learn {
		return m, nil
	}
	raw, err := r.read(ctx, a, object{
		kind: kindManifest, desc: signing.Descriptor{Digest: a.ref.Digest}, limit: signing.MaxManifestBytes,
	})
	if err != nil {
		return nil, err
	}
	m = newManifest(a.ref.Digest, raw)
	a.mu.Lock()
	a.manifest = m
	a.mu.Unlock()
	return m, nil
}

// signature returns the manifest of a's signature s, fetching it when
// learn is true; nil when the relay does not have it and learn is false.
func (r *Relay) signature(ctx context.Context, a *artifact, s signing.Descriptor, learn bool) (*manifest, error) {
	a.mu.Lock()
	m := a.signed[s.Digest]
	a.mu.Unlock()
	if m != nil || !learn {
		return m, nil
	}
	raw, err := r.read(ctx, a, object{kind: kindManifest, desc: s, limit: signing.MaxSignatureBytes})
	if err != nil {
		return nil, err
	}
	m = newManifest(s.Digest, raw)
	a.mu.Lock()
	a.signed[s.Digest] = m
	a.mu.Unlock()
	return m, nil
}

// signatures returns a's signature referrers. With learn, a listing older
// than ListingAge is asked for again, so a signature attached later is
// served, and the one before it answers while the registry does not.
func (r *Relay) signatures(ctx context.Context, a *artifact, learn bool) ([]signing.Descriptor, error) {
	a.mu.Lock()
	last := a.signatures
	a.mu.Unlock()
	if !learn || !last.At.IsZero() && r.clk.Since(last.At) < ListingAge {
		return last.Signatures, nil
	}
	err := r.do(ctx, "referrers "+a.name, func(ctx context.Context) error { return r.list(ctx, a) })
	if err != nil {
		if last.At.IsZero() || ctx.Err() != nil {
			return nil, err
		}
		return last.Signatures, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.signatures.Signatures, nil
}

// list asks the registry for a's signatures and records its answer.
func (r *Relay) list(ctx context.Context, a *artifact) error {
	m, err := r.manifest(ctx, a, true)
	if err != nil {
		return err
	}
	var found []signing.Descriptor
	err = r.ask(ctx, a, kindReferrers, a.ref.Digest, func(ctx context.Context, repo *signing.Repository) error {
		var err error
		found, err = repo.Referrers(ctx, m.desc, signing.MediaTypeSigstoreBundle, signing.MaxSignatures)
		return err
	})
	if err != nil {
		return err
	}
	l := listing{At: r.clk.Now(), Signatures: found}
	a.mu.Lock()
	a.signatures = l
	for d := range a.signed {
		if !slices.ContainsFunc(found, func(s signing.Descriptor) bool { return s.Digest == d }) {
			delete(a.signed, d)
		}
	}
	a.mu.Unlock()
	if err := r.cache.storeListing(a.name, l); err != nil {
		r.log.WarnContext(ctx, "listing of an artifact's signatures not stored", "artifact", a.name, catalog.KeyError, err.Error())
	}
	return nil
}

// read returns the bytes of an object of a.
func (r *Relay) read(ctx context.Context, a *artifact, o object) ([]byte, error) {
	f, err := r.open(ctx, a, o)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("relay: %w", err)
	}
	return b, nil
}

// open opens an object of a in the cache, fetching it first when it is not
// there.
func (r *Relay) open(ctx context.Context, a *artifact, o object) (*os.File, error) {
	return r.cached(o.desc.Digest, func() error { return r.fetch(ctx, a, o) })
}

// cached opens the file of d in the cache once fetch brought it there, which
// runs once more when an eviction took the file in between.
func (r *Relay) cached(d revision.Digest, fetch func() error) (*os.File, error) {
	for attempt := 0; ; attempt++ {
		if err := fetch(); err != nil {
			return nil, err
		}
		f, err := r.cache.open(d)
		if err == nil || attempt > 0 || !errors.Is(err, fs.ErrNotExist) {
			return f, err
		}
	}
}

// fetch brings an object of a into the cache: from a file of an earlier
// process that hashes to its digest, else from the registry.
func (r *Relay) fetch(ctx context.Context, a *artifact, o object) error {
	d := o.desc.Digest
	if r.cache.holds(d) {
		return nil
	}
	return r.do(ctx, a.ref.Name()+"@"+d.String(), func(ctx context.Context) error {
		if r.cache.check(d) {
			return nil
		}
		return r.ask(ctx, a, o.kind, d, func(ctx context.Context, repo *signing.Repository) error {
			return r.cache.put(d, func(w io.Writer) error {
				if o.kind == kindBlob {
					return repo.WriteBlob(ctx, o.desc, o.limit, w)
				}
				raw, err := repo.FetchManifest(ctx, o.desc)
				if err != nil {
					return err
				}
				if int64(len(raw)) > o.limit {
					return fmt.Errorf("%w: manifest %s holds %d bytes, more than %d", signing.ErrTooLarge, d.Short(), len(raw), o.limit)
				}
				if _, err := w.Write(raw); err != nil {
					return fmt.Errorf("%w: %w", signing.ErrSink, err)
				}
				return nil
			})
		})
	})
}

// ask runs fn against a's repository as one of at most MaxFetches at once,
// within signing.FetchTimeout, and counts its result.
func (r *Relay) ask(ctx context.Context, a *artifact, k kind, d revision.Digest, fn func(ctx context.Context, repo *signing.Repository) error) error {
	err := r.try(ctx, func() error {
		repo, err := r.o.Registry(a.ref.Registry, a.ref.Repository)
		if err != nil {
			return fmt.Errorf("%w: %w", errNotAllowed, err)
		}
		select {
		case r.slots <- struct{}{}:
		case <-ctx.Done():
			return fmt.Errorf("relay: %w", ctx.Err())
		}
		defer func() { <-r.slots }()
		return repo.Within(ctx, signing.FetchTimeout, func(ctx context.Context) error { return fn(ctx, repo) })
	})
	if err != nil && ctx.Err() != nil {
		return err
	}
	r.met.fetched(k, err)
	if err != nil {
		r.log.WarnContext(ctx, "artifact not fetched for the Plugin pull relay",
			"artifact", a.name, "kind", kindNames()[k], "digest", d.String(), catalog.KeyError, err.Error())
	}
	return err
}

// flight is one fetch, which every request for its object waits for. One
// that failed answers until its hold passes.
type flight struct {
	done   chan struct{}
	cancel context.CancelFunc
	// err is set before done closes; ended and until, under Relay.mu, are
	// set for a failure.
	err   error
	ended bool
	until time.Time
}

// do runs fn unless a run for key is in flight or failed less than
// FailureHold ago, whose result it returns. The run outlives ctx, so the
// Node that asked first may leave, and ends with the relay. One that panics
// has failed.
func (r *Relay) do(ctx context.Context, key string, fn func(ctx context.Context) error) error {
	f, err := r.flight(ctx, key, fn)
	if err != nil {
		return err
	}
	select {
	case <-f.done:
		return f.err
	case <-ctx.Done():
		return fmt.Errorf("relay: %w", ctx.Err())
	}
}

// flight returns the run for key that do waits for.
func (r *Relay) flight(ctx context.Context, key string, fn func(ctx context.Context) error) (*flight, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f := r.flights[key]
	if f != nil && (!f.ended || r.clk.Now().Before(f.until)) {
		return f, nil
	}
	if r.stopped {
		return nil, errStopped
	}
	run, cancel := context.WithCancel(context.WithoutCancel(ctx))
	f = &flight{done: make(chan struct{}), cancel: cancel}
	r.flights[key] = f
	r.fetches.Go(func() {
		defer cancel()
		r.land(key, f, r.try(run, func() error { return fn(run) }))
	})
	return f, nil
}

// land gives the run for key its result.
func (r *Relay) land(key string, f *flight, err error) {
	defer close(f.done)
	r.mu.Lock()
	defer r.mu.Unlock()
	f.err = err
	if err == nil {
		delete(r.flights, key)
		return
	}
	f.ended, f.until = true, r.clk.Now().Add(FailureHold)
}

// try runs fn. A panic of it is logged without its value, which may hold a
// credential, and is a failure like another.
func (r *Relay) try(ctx context.Context, fn func() error) error {
	err := goroutine.Try(fn)
	if fault := faultlog.Of(err); fault != nil {
		r.log.ErrorContext(ctx, "Plugin pull relay panic recovered", fault...)
		return errPanicked
	}
	return err
}
