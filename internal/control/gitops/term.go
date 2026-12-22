// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/builder"
	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/definition"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

const (
	// passBackoff doubles up to passBackoffMax between the attempts of a
	// pass the Control Store or the online key kept from finishing (target).
	passBackoff    = time.Second
	passBackoffMax = time.Minute
	// buildBackoff doubles up to buildBackoffMax between the builds of a
	// commit whose online check failed (target).
	buildBackoff    = time.Minute
	buildBackoffMax = time.Hour
	// pruneInterval is how often old builds and Revisions are deleted
	// beside after every build (target).
	pruneInterval = 10 * time.Minute
)

// controlDirectory holds the Environments and Clusters in the git.url
// repository.
const controlDirectory = "control"

// term is the work of one leader term. Only its loop uses it.
type term struct {
	c *Controller
	// polls stop the fetches of a tracked branch and wait for their end.
	polls map[config.Repository]func()

	// cfg and trust are what the last pass applied, and round counts the
	// changes of them.
	cfg   *config.Config
	trust string
	round int
	// done is what the last pass derived its work from. It finished when
	// failures is 0, and else runs again at retryAt.
	done     seen
	failures int
	retryAt  time.Time
	// retries are the Environments whose newest build is to be made again.
	retries map[string]*retry
	// signer is the online key the recorded Revisions are signed with, and
	// keyless reports that the lack of one was logged.
	signer  string
	keyless bool
	// pruned are the builds the last deletion of old ones saw, and pruneAt
	// is when the next one runs whatever changed.
	pruned  mark
	pruneAt time.Time

	// The pass under way: at is when it began, heads the branches as they
	// were then, made the authors of each span of commits it read, and
	// unread why it could not read a branch's tip.
	at     time.Time
	heads  map[config.Repository]head
	made   map[span][]fleet.Author
	unread map[config.Repository]string
}

// span names the commits a tip has and base has not.
type span struct {
	repo      *Repo
	tip, base string
}

// retry is a build to make again, as its online check failed.
type retry struct {
	// of names what was built, and at when it is due again after n builds.
	of string
	n  int
	at time.Time
	// round is the term's when it was last built: a new configuration or
	// trust policy makes the next one due at once.
	round int
}

// builtOf names what a build was made of.
func builtOf(b fleet.Build) string {
	return strings.Join([]string{b.Source.Name, b.Source.Path, b.Source.Ref, b.Inputs.String()}, "\n")
}

// seen is what a pass derives its work from: a pass has nothing to do while
// it is as before.
type seen struct {
	cfg     *config.Config
	moves   uint64
	key     string
	trust   string
	version controlstore.Version

	environments, clusters, builds, definitions mark
}

// mark is a bucket's content: its number of records and the newest change.
type mark struct {
	n     int
	index uint64
}

// markOf returns the mark of a bucket.
func markOf(v controlstore.View, bucket string) mark {
	var m mark
	v.Records(bucket, "", func(r controlstore.Record) bool {
		m.n++
		m.index = max(m.index, r.ModifyIndex)
		return true
	})
	return m
}

// run runs passes whenever something they derive from changed, until ctx
// ends.
func (t *term) run(ctx context.Context) {
	for ctx.Err() == nil {
		changed := t.c.o.Store.Changed()
		t.step(ctx)
		timer := t.c.o.Clock.NewTimerAt(t.due())
		select {
		case <-ctx.Done():
		case <-changed:
		case <-t.c.wake:
		case <-timer.C():
		}
		timer.Stop()
	}
}

// step runs a pass when there is one to run.
func (t *term) step(ctx context.Context) {
	now, err := t.look()
	if err == nil {
		if now == t.done && t.c.o.Clock.Now().Before(t.due()) {
			return
		}
		err = t.pass(ctx, now)
		t.done = now
	}
	if ctx.Err() != nil {
		return
	}
	if err == nil {
		t.failures, t.retryAt = 0, time.Time{}
		return
	}
	t.retryAt = t.c.o.Clock.Now().Add(backoff(passBackoff, passBackoffMax, t.failures))
	t.failures++
	t.c.log.WarnContext(ctx, "the Git source has work left", slog.String(catalog.KeyError, err.Error()))
}

// due returns when the next pass runs though nothing changed.
func (t *term) due() time.Time {
	if t.failures > 0 {
		return t.retryAt
	}
	due := t.pruneAt
	for _, r := range t.retries {
		if r.at.Before(due) {
			due = r.at
		}
	}
	return due
}

// look reads what a pass derives its work from.
func (t *term) look() (seen, error) {
	c := t.c
	now := seen{cfg: c.o.Config(), trust: c.o.Trust()}
	c.mu.Lock()
	now.moves = c.moves
	c.mu.Unlock()
	// Without a key nothing builds, and a pass runs once there is one.
	now.key, _ = c.o.Builder.KeyID()
	err := view(c.o.Store, func(v controlstore.View) error {
		now.version, _ = v.Version()
		now.environments, now.clusters = markOf(v, fleet.BucketEnvironments), markOf(v, fleet.BucketClusters)
		now.builds, now.definitions = markOf(v, fleet.BucketBuilds), markOf(v, fleet.BucketDefinitions)
		return nil
	})
	return now, err
}

// pass brings the Control Store to what the configuration and the tracked
// branches say. Its steps go on after one that failed where they do not
// need it, and any error makes the whole pass run again.
func (t *term) pass(ctx context.Context, now seen) error {
	if now.cfg != t.cfg || now.trust != t.trust {
		t.configure(ctx, now.cfg)
		t.cfg, t.trust = now.cfg, now.trust
		t.round++
	}
	// Every step sees the same commits, also when a fetch ends meanwhile: an
	// Environment builds at a commit whose definitions the pass applied.
	t.at, t.heads, t.made, t.unread = t.c.o.Clock.Now(), t.c.heads(), map[span][]fleet.Author{}, map[config.Repository]string{}
	errs := []error{t.sources(ctx), t.resign(ctx, now.key)}
	defined := t.define(ctx)
	errs = append(errs, defined, t.builds(ctx, now.key != "", defined == nil), t.prune(ctx, now.builds))
	t.c.read(t.unread)
	return errors.Join(errs...)
}

// read records which tips the pass could not read, by their repository.
func (c *Controller) read(unread map[config.Repository]string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for r, b := range c.branches {
		next := b.state
		next.unread = unread[r]
		c.move(b, next)
	}
}

// unreadable reports that the commit tip of r could not be read, RZ-CP-011.
// The next fetch replaces a repository whose files are damaged.
func (t *term) unreadable(r config.Repository, tip string, err error) error {
	err = errcode.Errorf(CodeFetch, "read commit %s of %s: %w", tip, r.URL, err)
	if t.unread[r] == "" {
		t.unread[r] = err.Error()
	}
	return err
}

// configure tracks the branches cfg names, and no others.
func (t *term) configure(ctx context.Context, cfg *config.Config) {
	c := t.c
	want := cfg.Repositories()
	for r, stop := range t.polls {
		if !slices.Contains(want, r) {
			stop()
			delete(t.polls, r)
		}
	}
	c.mu.Lock()
	maps.DeleteFunc(c.branches, func(r config.Repository, _ *branch) bool { return !slices.Contains(want, r) })
	for _, r := range want {
		b := c.branches[r]
		if b == nil {
			b = &branch{settings: r, repo: NewRepo(c.o.Dir, r, c.o.Proxy), kick: make(chan struct{}, 1)}
			c.branches[r] = b
		}
		if t.polls[r] == nil {
			t.polls[r] = c.start(ctx, b)
		} else if b.failure != "" {
			wake(b.kick)
		}
	}
	c.mu.Unlock()
	if err := Sweep(c.o.Dir, want); err != nil {
		c.log.WarnContext(ctx, "old repositories were not deleted", slog.String(catalog.KeyError, err.Error()))
	}
}

// start polls a branch and returns what stops it and waits for its end.
func (c *Controller) start(ctx context.Context, b *branch) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.poll(ctx, b)
	}()
	return func() {
		cancel()
		<-done
	}
}

// stop ends every fetch.
func (t *term) stop() {
	for _, stop := range t.polls {
		stop()
	}
}

// sources writes the state of each tracked branch, so that every replica
// shows it, and audits the sources the configuration added, changed or
// removed since the last leader recorded them.
func (t *term) sources(ctx context.Context) error {
	c := t.c
	type held struct {
		fleet.GitSource
		index uint64
	}
	have := map[string]held{}
	if err := view(c.o.Store, func(v controlstore.View) error {
		var failed error
		v.Records(fleet.BucketGitSources, "", func(r controlstore.Record) bool {
			var g fleet.GitSource
			if failed = json.Unmarshal(r.Value, &g); failed != nil {
				failed = fmt.Errorf("gitops: the record of a Git source: %w", failed)
				return false
			}
			have[r.Key] = held{g, r.ModifyIndex}
			return true
		})
		return failed
	}); err != nil {
		return err
	}
	var ops []controlstore.Op
	var entries [][]byte
	note := func(g fleet.GitSource, does string) error {
		e, err := audit.Entry{
			Time: c.o.Clock.Now(), Actor: c.o.Actor, Action: audit.ActionSourceChanged,
			Target: "Git source " + g.URL + " branch " + g.Branch + " " + does, Result: audit.ResultSuccess,
		}.Encode()
		entries = append(entries, e)
		return err
	}
	for _, r := range t.cfg.Repositories() {
		now := t.heads[r]
		key := fleet.GitSourceKey(r.URL, r.Branch)
		was := have[key]
		delete(have, key)
		next := was.GitSource
		next.URL, next.Branch, next.Settings = r.URL, r.Branch, settingsOf(t.cfg, r)
		if now.tip != "" && now.tip != was.Commit {
			next.Commit, next.At = now.tip, now.at
		}
		switch failure := cmp.Or(now.failure, now.unread); {
		case failure != "":
			if next.Code, next.Error = CodeFetch, failure; was.Code == "" {
				next.Since = c.o.Clock.Now().UTC()
			}
		case now.tip != "":
			next.Code, next.Error, next.Since = "", "", time.Time{}
		}
		if next == was.GitSource {
			continue
		}
		op, err := fleet.Put(fleet.BucketGitSources, key, next, fleet.Unchanged(was.index))
		if err != nil {
			return err
		}
		ops = append(ops, op)
		switch {
		case was.index == 0:
			err = note(next, "added")
		case was.Settings != next.Settings:
			err = note(next, "changed")
		}
		if err != nil {
			return err
		}
	}
	for _, key := range slices.Sorted(maps.Keys(have)) {
		was := have[key]
		ops = append(ops, controlstore.Delete{Bucket: fleet.BucketGitSources, Key: key, Cond: fleet.Unchanged(was.index)})
		if err := note(was.GitSource, "removed"); err != nil {
			return err
		}
	}
	if len(ops) == 0 {
		return nil
	}
	if len(entries) > 0 {
		ops = append(ops, controlstore.AppendAudit{Entries: entries})
	}
	if _, err := c.o.Store.Propose(ctx, controlstore.Proposal{Ops: ops}); err != nil {
		return fmt.Errorf("gitops: record the Git sources: %w", err)
	}
	return nil
}

// settingsOf returns a digest of what the configuration says of the tracked
// branch r: where its credentials, host keys and CA come from, and which
// Environments build from which of its directories.
func settingsOf(cfg *config.Config, r config.Repository) string {
	type bound struct {
		Directory    string
		Environments []string
	}
	of := struct {
		Repository config.Repository
		Definition bool
		Bound      []bound
	}{Repository: r, Definition: r == cfg.Git.Repository}
	for _, b := range cfg.Git.Bundles {
		if b.Repository == r {
			of.Bound = append(of.Bound, bound{b.Directory, b.Environments})
		}
	}
	b, _ := json.Marshal(of) // strings and booleans always encode.
	return controlstore.Sum(b).String()
}

// resign signs the recorded Revisions again when the online key is another
// one than the pass before saw, the first pass of a term included.
func (t *term) resign(ctx context.Context, key string) error {
	switch {
	case key == "":
		if !t.keyless {
			t.c.log.WarnContext(ctx, "no Revision is built until an accepted anchor set lists the online key", slog.String(catalog.KeyCode, builder.CodeKey))
		}
		t.signer, t.keyless = "", true
		return nil
	case key == t.signer:
		return nil
	}
	if _, err := t.c.o.Builder.Resign(ctx); err != nil {
		return err
	}
	t.signer, t.keyless = key, false
	return nil
}

// define applies the Environments and Clusters of control/ at the newest
// commit of the git.url repository.
func (t *term) define(ctx context.Context) error {
	c, r := t.c, t.cfg.Git.Repository
	now := t.heads[r]
	if r.URL == "" || now.tip == "" {
		return nil
	}
	repo := now.repo
	var was fleet.Definitions
	if err := view(c.o.Store, func(v controlstore.View) (err error) {
		was, _, err = fleet.DefinitionsOf(v, fleet.SourceGit)
		return err
	}); err != nil {
		return err
	}
	change := definition.Change{Source: was.Source, Actor: audit.Actor{Kind: audit.ActorGit, Name: r.URL}}
	if was.Source.Ref != now.tip || was.Source.Name != r.URL {
		var err error
		if change.Source, err = t.source(ctx, r, repo, "", now.tip, was.InForce); err != nil {
			return err
		}
	}
	dir, err := repo.Tree(now.tip, controlDirectory)
	if found, ok := inPlace(err); ok {
		change.Findings = found
	} else if err != nil {
		return t.unreadable(r, now.tip, err)
	}
	if dir != nil && !dir.Empty() {
		// Read from the root, so that findings name control/ as the CLI's do.
		root, err := repo.Tree(now.tip, ".")
		if err != nil {
			return t.unreadable(r, now.tip, err)
		}
		defs, err := c.o.Builder.Definitions(ctx, loader.Source{FS: root, Path: controlDirectory})
		if err != nil {
			if ctx.Err() != nil {
				return err
			}
			return t.unreadable(r, now.tip, err)
		}
		if change.Findings = defs.Diagnostics(); !change.Findings.HasErrors() {
			if change.Set, err = definition.SetOf(defs.All()); err != nil {
				return err
			}
		}
	}
	_, err = c.o.Definitions.Apply(ctx, change)
	return err
}

// builds builds every Environment bound to a tracked branch whose newest
// build is not of what the branch and the definitions in force hold now,
// when there is a key to sign Revisions with. Those of the git.url
// repository wait for its definitions, so that no commit is built without
// the variables it defines.
func (t *term) builds(ctx context.Context, signs, defined bool) error {
	c := t.c
	var names []string
	if err := view(c.o.Store, func(v controlstore.View) error {
		v.Records(fleet.BucketEnvironments, "", func(r controlstore.Record) bool {
			names = append(names, r.Key)
			return true
		})
		return nil
	}); err != nil {
		return err
	}
	c.o.Kept(names)
	maps.DeleteFunc(t.retries, func(name string, _ *retry) bool {
		_, _, bound := t.cfg.BundleOf(name)
		return !bound || !slices.Contains(names, name)
	})
	if !signs {
		return nil
	}
	var errs []error
	for _, name := range names {
		r, directory, ok := t.cfg.BundleOf(name)
		if !ok || !defined && r == t.cfg.Git.Repository {
			continue
		}
		now := t.heads[r]
		if now.tip == "" {
			continue
		}
		err := t.build(ctx, name, r, now.repo, directory, now.tip)
		if err == nil {
			continue
		}
		errs = append(errs, err)
		// The fault of a repository or of one Environment leaves the others
		// to build; that of the Control Store or the online key does not.
		if code, _ := errcode.CodeOf(err); code == builder.CodeKey || controlstore.CodeOf(err) != "" || ctx.Err() != nil {
			break
		}
	}
	return errors.Join(errs...)
}

// build builds an Environment at the commit tip of r when its newest build
// does not stand for that commit.
func (t *term) build(ctx context.Context, name string, r config.Repository, repo *Repo, directory, tip string) error {
	c := t.c
	var env fleet.Environment
	var last lastOf
	var carry []fleet.Author
	found := false
	if err := view(c.o.Store, func(v controlstore.View) (err error) {
		if env, _, found, err = fleet.Get[fleet.Environment](v, fleet.BucketEnvironments, name); err != nil || !found {
			return err
		}
		if last, err = lastBuilds(v, name); err != nil || !last.good.Succeeded() {
			return err
		}
		// Who changed what never ran everywhere is an author of what runs
		// it first.
		done, err := completeEverywhere(v, name, last.good.Digest)
		if !done {
			carry = last.good.Source.Authors
		}
		return err
	}); err != nil || !found {
		return err
	}
	if need, err := t.needs(env, last.any, r.URL, directory, tip); err != nil || !need {
		return err
	}
	// Of another directory nothing was recorded, so all of its history is
	// new.
	base := ""
	if last.good.Source.Path == directory {
		base = last.good.Source.Ref
	}
	source, err := t.source(ctx, r, repo, directory, tip, base)
	if err != nil {
		return err
	}
	if base == tip {
		// The commit is recorded already, with who made it.
		carry = last.good.Source.Authors
	}
	source.Authors = slices.Concat(source.Authors, carry)
	change := builder.Change{Source: source}
	files, err := repo.Tree(tip, directory)
	if in, ok := inPlace(err); ok {
		change.Findings = in
	} else if err != nil {
		return t.unreadable(r, tip, err)
	}
	change.Files = files
	b, err := c.o.Builder.Build(ctx, env, change)
	if errors.Is(err, loader.ErrSource) && ctx.Err() == nil {
		return t.unreadable(r, tip, err)
	}
	if err != nil {
		return err
	}
	if !b.Retry {
		delete(t.retries, name)
		return nil
	}
	again := t.retries[name]
	if again == nil || again.of != builtOf(b) {
		again = &retry{of: builtOf(b)}
		t.retries[name] = again
	}
	again.at = t.at.Add(backoff(buildBackoff, buildBackoffMax, again.n))
	again.n++
	again.round = t.round
	return nil
}

// needs reports whether an Environment builds at the commit tip, given its
// newest build from a Git source: when that is of another commit, directory,
// overlay or variables; or when it failed and the schema levels have
// changed since, or its online check is due again. A recorded Revision is
// never rendered again.
func (t *term) needs(env fleet.Environment, last fleet.Build, url, directory, tip string) (bool, error) {
	inputs, err := builder.Inputs(env)
	if err != nil {
		return false, err
	}
	if last.ID == "" || last.Source.Name != url || last.Source.Path != directory || last.Source.Ref != tip || last.Inputs != inputs {
		return true, nil
	}
	if last.Succeeded() {
		delete(t.retries, env.Name)
		return false, nil
	}
	levels, err := t.c.o.Builder.Levels()
	if err != nil {
		return false, err
	}
	if !maps.Equal(last.Levels, levels) {
		return true, nil
	}
	if !last.Retry {
		delete(t.retries, env.Name)
		return false, nil
	}
	again := t.retries[env.Name]
	if again == nil || again.of != builtOf(last) {
		// A leader before this one made the build, under the settings of
		// its time.
		again = &retry{of: builtOf(last), n: 1, at: last.At.Add(buildBackoff)}
		t.retries[env.Name] = again
	}
	return again.round != t.round || !t.at.Before(again.at), nil
}

// completeEverywhere reports whether a Revision reached complete in every
// Cluster of an Environment, which has at least one.
func completeEverywhere(v controlstore.View, environment string, d controlstore.Digest) (bool, error) {
	clusters, err := fleet.ClustersOf(v, environment)
	if err != nil || len(clusters) == 0 {
		return false, err
	}
	for _, c := range clusters {
		rollouts, err := fleet.Rollouts(v, c.Name)
		if err != nil {
			return false, err
		}
		if !slices.ContainsFunc(rollouts, func(r fleet.Rollout) bool { return r.Digest == d && r.State == fleet.RolloutComplete }) {
			return false, nil
		}
	}
	return true, nil
}

// source returns the change that the commit tip of r is to what was built
// or in force at the commit base, "" for nothing.
func (t *term) source(ctx context.Context, r config.Repository, repo *Repo, directory, tip, base string) (fleet.Source, error) {
	c, err := repo.Commit(tip)
	if err != nil {
		return fleet.Source{}, t.unreadable(r, tip, err)
	}
	of := span{repo, tip, base}
	authors, ok := t.made[of]
	if !ok {
		commits, err := repo.Since(ctx, tip, base)
		if err != nil {
			if ctx.Err() != nil {
				return fleet.Source{}, err
			}
			return fleet.Source{}, t.unreadable(r, tip, err)
		}
		if authors, err = t.c.authors(commits); err != nil {
			return fleet.Source{}, err
		}
		t.made[of] = authors
	}
	subject, _, _ := strings.Cut(strings.TrimSpace(c.Message), "\n")
	return fleet.Source{Kind: fleet.SourceGit, Name: r.URL, Path: directory, Ref: tip, Subject: subject, Time: c.Committer.Time.UTC(), Authors: authors}, nil
}

// prune deletes old builds and Revisions after builds were recorded, and
// every pruneInterval.
func (t *term) prune(ctx context.Context, builds mark) error {
	if builds == t.pruned && t.at.Before(t.pruneAt) {
		return nil
	}
	if err := t.c.o.Builder.Prune(ctx); err != nil {
		return err
	}
	t.pruned, t.pruneAt = builds, t.at.Add(pruneInterval)
	return nil
}
