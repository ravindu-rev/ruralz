// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/builder"
	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/definition"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// The schedule of the Git source
// (docs/architecture/04-control-plane-and-gitops.md "Change detection and
// pull request validation").
const (
	// PollInterval is how often a tracked branch is fetched while no webhook
	// asks for it: 60 s (target).
	PollInterval = time.Minute
	// kickGap is the least time between a fetch and the next one a webhook
	// asks for (target): a repository's webhook fires for every branch.
	kickGap = 2 * time.Second
	// fetchBackoff doubles up to fetchBackoffMax between the attempts of a
	// failing fetch (target).
	fetchBackoff    = 10 * time.Second
	fetchBackoffMax = 5 * time.Minute
)

// Store is what the Controller needs of the Control Store.
type Store interface {
	Propose(ctx context.Context, p controlstore.Proposal) (controlstore.Result, error)
	View(fn func(controlstore.View)) error
	Changed() <-chan struct{}
}

// Options configure a Controller.
type Options struct {
	// Dir holds the fetched repositories, ${RURALZ_DATA_DIR}/git.
	Dir   string
	Store Store
	// Builder builds Revisions and Definitions applies what control/
	// defines.
	Builder     *builder.Builder
	Definitions *definition.Applier
	// Config returns the process configuration in force, a new pointer
	// after each reload.
	Config func() *config.Config
	// SigningKeys returns the commit signing keys registered to users.
	SigningKeys func() ([]access.SigningKey, error)
	// Trust names what the online check verifies artifacts under, such as a
	// digest of the Plugin trust policy: builds that check failed are made
	// again when it changes. Nil is a name that never changes.
	Trust func() string
	// Actor is the leader, in audit entries of what it does by itself.
	Actor audit.Actor
	// Fetched is called after every fetch of a branch, and Kept with the
	// Environments that exist after every change of them; nil calls nothing.
	Fetched func(ok bool)
	Kept    func(environments []string)
	// Proxy selects the proxy of an https fetch; nil is none.
	Proxy func(*http.Request) (*url.URL, error)
	// Clock is the time source; nil is clock.Real().
	Clock clock.Clock
	// Logger receives what the Controller did; nil discards.
	Logger *slog.Logger
}

// Controller is the Git source on the leader. It fetches each tracked
// branch every PollInterval and when a webhook asks for it, applies the
// definitions of control/ and builds every Environment a new commit, a new
// definition or a new configuration changes. What it does derives from the
// Control Store's records and the branches, so each step may run again and
// a new leader continues where the last one stopped.
type Controller struct {
	o   Options
	log *slog.Logger
	// wake tells the term's loop that a branch or the configuration
	// changed.
	wake chan struct{}
	// hooks limits webhook requests.
	hooks *hookLimit

	mu sync.Mutex
	// branches are the tracked branches of the configuration the term's
	// loop applied last, and moves counts the changes of their state.
	branches map[config.Repository]*branch
	moves    uint64
}

// branch is one tracked branch. Controller.mu guards its state.
type branch struct {
	settings config.Repository
	repo     *Repo
	// kick asks for a fetch at once.
	kick chan struct{}

	state
}

// state is what this term found of a branch.
type state struct {
	// tip is the branch's newest commit, "" before a fetch succeeded, and
	// at when it was found.
	tip string
	at  time.Time
	// failure is the last fetch's error, "" after one that succeeded, and
	// unread why the tip could not be read from the repository on disk.
	failure, unread string
}

// New returns a Controller. It does nothing before Run.
func New(o Options) (*Controller, error) {
	if o.Dir == "" || o.Store == nil || o.Builder == nil || o.Definitions == nil || o.Config == nil || o.SigningKeys == nil {
		return nil, errors.New("gitops: Dir, Store, Builder, Definitions, Config and SigningKeys are required")
	}
	if o.Trust == nil {
		o.Trust = func() string { return "" }
	}
	if o.Fetched == nil {
		o.Fetched = func(bool) {}
	}
	if o.Kept == nil {
		o.Kept = func([]string) {}
	}
	if o.Clock == nil {
		o.Clock = clock.Real()
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	return &Controller{
		o: o, log: o.Logger.With(slog.String(catalog.KeyComponent, "gitops")), wake: make(chan struct{}, 1), hooks: newHookLimit(o.Clock),
		branches: map[config.Repository]*branch{},
	}, nil
}

// Run runs the Git source for one leader term and returns once ctx ended
// and everything it started has stopped. One Run runs at a time.
//
// A fetch that panics has failed, and so has the step of a pass that does: the
// log has the stack, and they run again after their backoff
// (docs/architecture/04-control-plane-and-gitops.md "Faults"). Any other panic of
// what Run started goes on in Run.
func (c *Controller) Run(ctx context.Context) {
	// What an earlier term fetched may be older than what the leader after
	// it built.
	c.mu.Lock()
	for _, b := range c.branches {
		b.state = state{}
	}
	c.mu.Unlock()
	polling, ctx := goroutine.NewGroup(ctx)
	defer polling.Stop()
	t := &term{c: c, polling: polling, polls: map[config.Repository]func(){}, retries: map[string]*retry{}}
	t.run(ctx)
}

// Reload tells the Controller that the process configuration changed.
func (c *Controller) Reload() { wake(c.wake) }

// wake sends on a channel of capacity one unless a value waits there.
func wake(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// poll fetches a branch until ctx ends.
func (c *Controller) poll(ctx context.Context, b *branch) {
	failures := 0
	for {
		// The fetch that starts now answers whoever asked for one so far.
		select {
		case <-b.kick:
		default:
		}
		tip, err := c.fetch(ctx, b)
		if ctx.Err() != nil {
			return
		}
		c.o.Fetched(err == nil)
		c.found(ctx, b, tip, err)
		wait := PollInterval
		if err != nil {
			wait = backoff(fetchBackoff, fetchBackoffMax, failures)
			failures++
		} else {
			failures = 0
		}
		if !c.pause(ctx, b.kick, wait) {
			return
		}
	}
}

// pause waits for wait to pass, or for a kick, but at least kickGap; false
// once ctx ended.
func (c *Controller) pause(ctx context.Context, kick <-chan struct{}, wait time.Duration) bool {
	soonest := c.o.Clock.Now().Add(kickGap)
	timer := c.o.Clock.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C():
		return true
	case <-kick:
	}
	timer.ResetAt(soonest)
	select {
	case <-ctx.Done():
		return false
	case <-timer.C():
		return true
	}
}

// backoff returns the wait after n earlier failures: first, doubled for
// each, up to limit.
func backoff(first, limit time.Duration, n int) time.Duration {
	for ; n > 0 && first < limit; n-- {
		first *= 2
	}
	return min(first, limit)
}

// fetch fetches a branch with the history down to the commits recorded
// before. A panic is a failed fetch.
func (c *Controller) fetch(ctx context.Context, b *branch) (tip string, err error) {
	defer goroutine.Catch(func(f goroutine.Fault) {
		c.log.ErrorContext(ctx, "Git fetch panic recovered", append([]any{catalog.KeyRepository, b.settings.URL, catalog.KeyBranch, b.settings.Branch}, faultlog.Attrs(f)...)...)
		tip, err = "", errcode.Wrap(CodeFetch, f.Err())
	})
	known, err := c.known(b.settings)
	if err != nil {
		return "", errcode.Wrap(CodeFetch, err)
	}
	return b.repo.Fetch(ctx, known)
}

// known returns the recorded commits whose distance from the tip of r tells
// who made a change: the commit of the newest Revision of every Environment
// built from r, and, in the git.url repository, that of the definitions in
// force.
func (c *Controller) known(r config.Repository) ([]string, error) {
	cfg := c.o.Config()
	var out []string
	err := view(c.o.Store, func(v controlstore.View) error {
		envs, err := fleet.List[fleet.Environment](v, fleet.BucketEnvironments, "")
		if err != nil {
			return err
		}
		for _, e := range envs {
			if at, _, ok := cfg.BundleOf(e.Name); !ok || at != r {
				continue
			}
			last, err := lastBuilds(v, e.Name)
			if err != nil {
				return err
			}
			if last.good.Succeeded() {
				out = append(out, last.good.Source.Ref)
			}
		}
		if r != cfg.Git.Repository {
			return nil
		}
		d, _, err := fleet.DefinitionsOf(v, fleet.SourceGit)
		if err == nil && d.InForce != "" {
			out = append(out, d.InForce)
		}
		return err
	})
	return out, err
}

// found records what a fetch of b found, and wakes the term's loop when it
// changed.
func (c *Controller) found(ctx context.Context, b *branch, tip string, err error) {
	log := c.log.With(slog.String(catalog.KeyRepository, b.settings.URL), slog.String(catalog.KeyBranch, b.settings.Branch))
	c.mu.Lock()
	defer c.mu.Unlock()
	next := b.state
	switch {
	case err != nil:
		if next.failure = err.Error(); next.failure != b.failure {
			log.WarnContext(ctx, "fetch failed", slog.String(catalog.KeyError, next.failure))
		}
	case tip != next.tip:
		next = state{tip: tip, at: c.o.Clock.Now().UTC()}
		log.InfoContext(ctx, "commit found", slog.String(catalog.KeyCommit, tip))
	default:
		next.failure = ""
	}
	c.move(b, next)
}

// move changes the state of a branch and wakes the term's loop. The caller
// holds mu.
func (c *Controller) move(b *branch, next state) {
	if next == b.state {
		return
	}
	b.state = next
	c.moves++
	wake(c.wake)
}

// stateOf returns the state of the tracked branch r and its repository, zero
// and nil when the configuration the loop applied last does not track it.
func (c *Controller) stateOf(r config.Repository) (*Repo, state) {
	c.mu.Lock()
	defer c.mu.Unlock()
	b, ok := c.branches[r]
	if !ok {
		return nil, state{}
	}
	return b.repo, b.state
}

// head is the state of a tracked branch at one moment, and its repository.
type head struct {
	repo *Repo
	state
}

// heads returns the state of every tracked branch.
func (c *Controller) heads() map[config.Repository]head {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[config.Repository]head, len(c.branches))
	for r, b := range c.branches {
		out[r] = head{b.repo, b.state}
	}
	return out
}

// view runs fn on the committed state of the Control Store.
func view(s Store, fn func(controlstore.View) error) error {
	var failed error
	if err := s.View(func(v controlstore.View) { failed = fn(v) }); err != nil {
		return fmt.Errorf("gitops: read the Control Store: %w", err)
	}
	return failed
}

// lastOf are the newest builds of an Environment, each the zero Build when
// there is none.
type lastOf struct {
	// any is the newest one that no push made, and good the newest one of a
	// Git source that recorded a Revision.
	any, good fleet.Build
}

// lastBuilds returns an Environment's newest builds, as a Git source needs
// them: what a CRD source built since is what the Environment has, while
// its next commit follows the one a Git source recorded last.
func lastBuilds(v controlstore.View, environment string) (lastOf, error) {
	builds, err := fleet.Builds(v, environment)
	if err != nil {
		return lastOf{}, err
	}
	var out lastOf
	for _, b := range builds {
		if out.any.ID == "" && b.Source.Kind != fleet.SourcePush {
			out.any = b
		}
		if b.Source.Kind == fleet.SourceGit && b.Succeeded() {
			out.good = b
			break
		}
	}
	return out, nil
}
