// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package crd

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// source is one CRD source at work: a bound namespace, or the
// cluster-scoped control kinds. Three parts share its set: the followers
// fill it, the builder takes it and acts on it, and the status writer tells
// its objects what became of it.
type source struct {
	w            *Watcher
	api          API
	namespace    string
	environments []string
	set          *set
	log          *slog.Logger
	// relist asks the followers to start again.
	relist chan struct{}
	// act does the source's work for a taken set and is called again, with
	// the same set, after a failure and after each change of the Control
	// Store; judge derives what the committed state says of its objects.
	act   func(ctx context.Context, t taken) error
	judge func(ctx context.Context, t taken) (judgment, error)

	mu sync.Mutex
	// cur is the set the source acts on; ok is false before the first.
	cur taken
	ok  bool
}

// taken is a set that was taken, as the source that is committed for it.
type taken struct {
	*snapshot
	source fleet.Source
	// index is the Raft index the source's ObjectSet committed at.
	index uint64
	// failed reports that the last try to act on the set failed.
	failed bool
}

func (w *Watcher) newSource(api API, namespace string, environments []string) *source {
	kinds := bundleKinds()
	if namespace == "" {
		kinds = controlKinds()
	}
	s := &source{
		w: w, api: api, namespace: namespace, environments: environments,
		set: newSet(w.o.Clock, kinds, w.max), relist: make(chan struct{}, 1),
		log: w.o.Logger.With(slog.String(catalog.KeyReference, scope(namespace))),
	}
	if namespace == "" {
		d := &definitions{w: w, log: s.log}
		s.act, s.judge = d.act, d.judge
	} else {
		b := &namespaceBuild{w: w, namespace: namespace, environments: environments, built: map[string]string{}}
		s.act, s.judge = b.act, b.judge
	}
	return s
}

// scope names what a source reads, in logs and audit entries.
func scope(namespace string) string {
	if namespace == "" {
		return "Environment and Cluster objects"
	}
	return "namespace " + namespace
}

// run runs the source until ctx ends.
func (s *source) run(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Go(func() { s.follow(ctx) })
	wg.Go(func() { s.writeStatus(ctx) })
	s.work(ctx)
}

// follow follows every kind until ctx ends, and starts them again when a
// set past its limits holds less than it did.
func (s *source) follow(ctx context.Context) {
	limit := kube.ObjectLimit{Objects: s.w.max.objects + 1, Bytes: s.w.max.bytes + 1}
	for ctx.Err() == nil {
		fctx, cancel := context.WithCancel(ctx)
		var wg sync.WaitGroup
		for i, k := range s.set.kinds {
			wg.Go(func() {
				s.api.Follow(fctx, k.resource(), s.namespace, limit, s.w.backoff, observer{s: s.set, k: i})
			})
		}
		select {
		case <-ctx.Done():
		case <-s.relist:
		}
		cancel()
		wg.Wait()
		s.set.restart()
	}
}

// work takes the set whenever it is due and acts on it, until ctx ends.
func (s *source) work(ctx context.Context) {
	var (
		retry    deadline
		failures int
		logged   string
		out      outage
		listed   = s.w.o.Clock.Now()
	)
	for {
		changed := s.w.o.Store.Changed()
		now := s.w.o.Clock.Now()
		due, isDue := s.set.due()
		if isDue && !now.Before(due) {
			s.take()
			retry, failures, logged = deadline{}, 0, ""
			due, isDue = s.set.due()
		}
		if cur, ok := s.current(); ok && retry.passed(now) {
			retry = deadline{}
			err := s.step(ctx, cur)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				failures++
				retry = at(s.w.o.Clock.Now().Add(s.w.backoff(failures)))
				if err.Error() != logged {
					logged = err.Error()
					s.log.WarnContext(ctx, "kubernetes object set not applied, tried again", slog.String(catalog.KeyDigest, cur.ref), slog.String(catalog.KeyError, logged))
				}
			} else {
				failures, logged = 0, ""
			}
		}
		next := retry
		if isDue {
			next = next.earlier(at(due))
		}
		next = next.earlier(out.report(ctx, s, now))
		if s.set.shrunk() {
			if again := listed.Add(RelistInterval); now.Before(again) {
				next = next.earlier(at(again))
			} else {
				listed = now
				signal(s.relist)
			}
		}
		timer := next.timer(s.w.o.Clock)
		select {
		case <-ctx.Done():
			timer.stop()
			return
		case <-s.set.work:
		case <-changed:
		case <-timer.c:
		}
		timer.stop()
	}
}

// take makes the set as it is now the one the source acts on. The authors
// of one that was never committed are authors of this one too.
func (s *source) take() {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := taken{snapshot: s.set.take()}
	if s.ok && s.cur.source.Ref == "" {
		maps.Copy(next.authors, s.cur.authors)
	}
	s.cur, s.ok = next, true
}

// current returns the set the source acts on; false before the first.
func (s *source) current() (taken, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur, s.ok
}

// update changes the taken set, if it still is the one cur is, and wakes
// the status writer.
func (s *source) update(cur taken) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur.snapshot == cur.snapshot {
		s.cur = cur
		signal(s.set.look)
	}
}

// step commits the taken set as the source's newest one, once, and acts on
// it.
func (s *source) step(ctx context.Context, cur taken) error {
	if cur.source.Ref == "" {
		source, index, err := s.commit(ctx, cur.snapshot)
		if err != nil {
			return err
		}
		if source.Ref == "" {
			return nil
		}
		cur.source, cur.index = source, index
		s.update(cur)
	}
	err := s.act(ctx, cur)
	if failed := err != nil; failed != cur.failed {
		cur.failed = failed
		s.update(cur)
	}
	return err
}

// commit commits sn as the source's newest object set and audits who
// changed it, unless it is the one committed already, whose time and
// authors then stand. A source that never held an object has none: the zero
// Source.
func (s *source) commit(ctx context.Context, sn *snapshot) (fleet.Source, uint64, error) {
	key := fleet.ObjectSetKey(s.namespace)
	var prev fleet.ObjectSet
	var index uint64
	var ok bool
	if err := viewErr(s.w.o.Store, func(v controlstore.View) (err error) {
		prev, index, ok, err = fleet.Get[fleet.ObjectSet](v, fleet.BucketCRDSources, key)
		return err
	}); err != nil {
		return fleet.Source{}, 0, err
	}
	if ok && prev.Source.Ref == sn.ref {
		return prev.Source, index, nil
	}
	if !ok && len(sn.entries) == 0 {
		return fleet.Source{}, 0, nil
	}
	now := s.w.o.Clock.Now().UTC()
	source := sn.source(s.namespace, prev.Source)
	put, err := fleet.Put(fleet.BucketCRDSources, key, fleet.ObjectSet{Source: source, At: now}, fleet.Unchanged(index))
	if err != nil {
		return fleet.Source{}, 0, err
	}
	// A deletion names nobody, and a change is audited all the same.
	names := []string{""}
	if len(source.Authors) > 0 {
		names = names[:0]
		for _, a := range source.Authors {
			names = append(names, a.Name)
		}
	}
	entries := controlstore.AppendAudit{}
	for _, name := range names {
		b, err := audit.Entry{
			Time: now, Actor: audit.Actor{Kind: audit.ActorKubernetes, Name: name}, Action: audit.ActionCRDChanged,
			Target: scope(s.namespace), Digests: []string{sn.ref}, Result: audit.ResultSuccess,
		}.Encode()
		if err != nil {
			return fleet.Source{}, 0, err
		}
		entries.Entries = append(entries.Entries, b)
	}
	res, err := s.w.o.Store.Propose(ctx, controlstore.Proposal{Ops: []controlstore.Op{put, entries}})
	if err != nil {
		return fleet.Source{}, 0, fmt.Errorf("commit the object set: %w", err)
	}
	s.log.InfoContext(ctx, "kubernetes object set changed", slog.String(catalog.KeyDigest, sn.ref), slog.Int(catalog.KeyCount, len(sn.entries)))
	return source, res.Index, nil
}

// outage tells the log that some kinds are not read, once an outage lasts
// and again when it comes to be of other kinds, and that they are again.
type outage struct{ kinds []string }

// report logs what changed since the last call, and returns when to call
// again for an outage that may last.
func (o *outage) report(ctx context.Context, s *source, now time.Time) deadline {
	kinds, reasons, since, turned := s.set.outage()
	switch {
	case len(kinds) == 0 && len(o.kinds) > 0:
		s.log.InfoContext(ctx, "kubernetes objects read again")
		o.kinds = nil
	case len(kinds) > 0 && !slices.Equal(kinds, o.kinds):
		// The kinds of an API server that is gone fail one after the other,
		// and one may fail and recover for as long as another fails: a record
		// names what has settled.
		if len(o.kinds) > 0 {
			since = turned
		}
		if lasts := since.Add(Window); now.Before(lasts) {
			return at(lasts)
		}
		o.kinds = kinds
		s.log.WarnContext(ctx, "kubernetes objects not read, the last set stays",
			slog.String(catalog.KeyResourceKind, strings.Join(kinds, ", ")), slog.String(catalog.KeyError, strings.Join(reasons, "; ")))
	}
	return deadline{}
}

// namespaceBuild builds the Bundle of a bound namespace.
type namespaceBuild struct {
	w            *Watcher
	namespace    string
	environments []string
	// built holds, per Environment, the change and definition it was built
	// for last: what keys are, a reference and what of the definition a
	// build reads.
	built map[string]string
}

// act builds the set for each Environment that lacks its build.
func (b *namespaceBuild) act(ctx context.Context, t taken) error {
	lacking := map[string]string{}
	if err := viewErr(b.w.o.Store, func(v controlstore.View) error {
		for _, name := range b.environments {
			key, done, err := b.settled(v, name, t)
			switch {
			case err != nil:
				return err
			case done:
				b.built[name] = key
			case key != "":
				lacking[name] = key
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if len(lacking) == 0 {
		return nil
	}
	files, err := assemble(ctx, t.entries)
	if err != nil {
		return err
	}
	c := Change{Source: t.source, Files: files}
	for _, name := range b.environments {
		if lacking[name] != "" {
			c.Environments = append(c.Environments, name)
		}
	}
	if err := b.w.o.Builder.Build(ctx, c); err != nil {
		return fmt.Errorf("build: %w", err)
	}
	for name, key := range lacking {
		b.built[name] = key
	}
	return nil
}

// settled reports whether an Environment has the outcome of building t,
// and the key of that build; an Environment that is not defined yet has
// none and waits. The outcome is the newest build of the Environment that
// no push made, when it is of this set and committed after the definition.
// One that failed for an artifact is tried again: once per term, and as
// often as Build returns an error.
func (b *namespaceBuild) settled(v controlstore.View, name string, t taken) (key string, done bool, err error) {
	env, defined, ok, err := fleet.Get[fleet.Environment](v, fleet.BucketEnvironments, name)
	if err != nil || !ok {
		return "", false, err
	}
	reads, err := json.Marshal([]any{t.source.Ref, env.Spec.Overlay, env.Spec.Variables})
	if err != nil {
		return "", false, fmt.Errorf("the definition of %s: %w", name, err)
	}
	key = string(reads)
	if b.built[name] == key {
		return key, true, nil
	}
	last, ok, err := newestBuild(v, name)
	if err != nil || !ok {
		return key, false, err
	}
	return key, b.of(last.Build, t) && last.index > defined && !fleet.IsArtifact(last.Code), nil
}

// of reports a build of t.
func (b *namespaceBuild) of(build fleet.Build, t taken) bool {
	return build.Source.Kind == fleet.SourceCRD && build.Source.Name == b.namespace && build.Source.Ref == t.source.Ref
}

// indexedBuild is a build with the Raft index it committed at.
type indexedBuild struct {
	fleet.Build
	index uint64
}

// newestBuild returns the newest build of an Environment's primary source:
// any but a push.
func newestBuild(v controlstore.View, environment string) (indexedBuild, bool, error) {
	var recs []controlstore.Record
	v.Records(fleet.BucketBuilds, fleet.Under(environment), func(r controlstore.Record) bool {
		recs = append(recs, r)
		return true
	})
	for _, r := range slices.Backward(recs) {
		var b fleet.Build
		if err := json.Unmarshal(r.Value, &b); err != nil {
			return indexedBuild{}, false, fmt.Errorf("build %s: %w", r.Key, err)
		}
		if b.Source.Kind != fleet.SourcePush {
			return indexedBuild{Build: b, index: r.ModifyIndex}, true, nil
		}
	}
	return indexedBuild{}, false, nil
}
