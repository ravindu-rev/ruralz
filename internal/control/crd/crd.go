// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package crd is Ruralz Control's CRD source: the leader watches the
// ruralz.io objects of each Kubernetes namespace process configuration
// binds to an Environment, assembles them into a Bundle and hands it to the
// Revision build every source shares, and reads Environment and Cluster
// objects when crd.controlKinds enables them
// (docs/architecture/04-control-plane-and-gitops.md "CRD sources",
// docs/adr/0016-kubernetes-helm-and-crds.md).
//
// # Taking a set
//
// Each source follows its kinds through internal/kube and holds their
// objects in the Bundle form: the API group changed, the version that of the
// hub whichever one they were read in, the fields that are null dropped and,
// but for the name, labels and annotations, what the API server sets dropped.
// A change of that form, of nothing else, starts a window; once
// the set was quiet for Window, or MaxDelay after the first change, it is
// taken, so one apply of many objects is one change. Nothing is taken while a
// kind is not known as it is: an API server outage, a missing permission or a
// missing CustomResourceDefinition stops new changes and nothing else, and
// the window starts again after it.
//
// A set's reference is a digest over its objects, which stands where a
// commit does. The first time a reference differs from the last one taken
// of the namespace, the set is committed as a fleet.ObjectSet with its
// authors and time and audited, all in one proposal and before anything is
// built from it. A new leader lists again, finds the same reference and
// changes nothing.
//
// # Building
//
// A Builder builds the set for every Environment the namespace is bound to
// whose newest build does not stand for the set and the definition as they
// are. What it cannot have, such as a signature or a quorum, is tried again
// with full-jitter backoff, and so is a build whose online check failed, as
// for an artifact the registry did not serve. A Bundle that fails a check
// of its own is an outcome, recorded as a failed build, and waits for the
// next change. Revisions is the Builder of a replica.
//
// # Definitions
//
// Environment and Cluster objects are one set too. It is checked as a
// whole, and only a set without an error changes definitions, through a
// Definer, which holds back what relaxes a gate for approval and records
// how the set stands, its errors included. The set defines nothing another
// source that runs defines, takes over what one that stopped defined, and
// deletes only what it defined itself.
//
// # Conditions
//
// Accepted, ResolvedRefs and Programmed are derived from what is
// committed, the builds of the set and the promotions and Rollouts of
// their Revisions, and written to an object only when they differ from
// what it has (docs/architecture/02-configuration-model.md "Status
// conditions in the CRD path"). An object that changed since its set was
// taken waits for the next one. A failure to write a condition stops no
// build.
//
// # Faults
//
// A panic in the work of one source ends that source alone: it is logged with
// its stack, and the source lists its kinds and goes on as a new one after a
// backoff (docs/architecture/04-control-plane-and-gitops.md "Faults").
package crd

import (
	"context"
	"errors"
	"log/slog"
	"math/bits"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/internal/config/schemaview"
	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Timing and bounds of a CRD source, every one a target
// (docs/architecture/04-control-plane-and-gitops.md "CRD sources").
const (
	// Window is how long a set is quiet before it is taken, and MaxDelay
	// how long after its first change it is taken at the latest.
	Window   = 5 * time.Second
	MaxDelay = time.Minute
	// RetryMin and RetryMax bound the full-jitter backoff after a list, a
	// watch, a build or a status write that failed.
	RetryMin = time.Second
	RetryMax = time.Minute
	// RelistInterval is how often a namespace that was past its limits is
	// listed again at most, once it holds less.
	RelistInterval = 30 * time.Second
	// StatusInterval is how often the conditions of a set are derived at
	// most, and NackInterval how often while a Rollout runs, as the NACKs of
	// Nodes are not committed.
	StatusInterval = time.Second
	NackInterval   = 5 * time.Second
	// MaxObjects and MaxBytes bound the set of a namespace: the resources
	// and the text a Bundle holds at most (RZ-CFG-001).
	MaxObjects = loader.DefaultMaxResources
	MaxBytes   = loader.DefaultMaxSourceBytes
	// MaxAuthors is how many authors of a change are recorded, the first by
	// name.
	MaxAuthors = 100
	// MaxMessage is the length of a condition's message in bytes.
	MaxMessage = 1024
)

// API is the Kubernetes API as a CRD source uses it, *kube.Objects.
type API interface {
	Follow(ctx context.Context, res kube.Resource, namespace string, limit kube.ObjectLimit, backoff func(failures int) time.Duration, ob kube.ObjectObserver)
	WriteConditions(ctx context.Context, res kube.Resource, namespace string, obj kube.Object, conditions []kube.Condition) (kube.Object, error)
}

// Store is what a CRD source uses of the Control Store.
type Store interface {
	View(fn func(controlstore.View)) error
	// Changed returns a channel closed once the next entry applies.
	Changed() <-chan struct{}
	Propose(ctx context.Context, p controlstore.Proposal) (controlstore.Result, error)
}

// Change is an object set of a namespace to build.
type Change struct {
	// Source is the change, committed and audited already; the builds, the
	// Revisions and the promotions it leads to carry it as it is.
	Source fleet.Source
	// Environments are the defined Environments to build, in lexical order.
	Environments []string
	// Files are the Bundle: ruralz.yaml and a JSON file per other object.
	Files Files
}

// Builder builds Revisions from a Bundle's files: the build every source
// shares. It is called for one namespace at a time, for different
// namespaces at once.
type Builder interface {
	// Stands reports whether last, the newest build of env that no push
	// made, is what building source for it now would record again.
	Stands(env fleet.Environment, last fleet.Build, source fleet.Source) (bool, error)
	// Converters returns the converters of the apiVersions that a build reads
	// now.
	Converters() (*convert.Registry, error)
	// Build builds, signs and records the Revision of each Environment of c,
	// from which its promotion starts as for a commit, or records a failed
	// build with the diagnostics of a Bundle that does not validate. It
	// returns nil once the outcome of every one is committed as the newest
	// build of its Environment. An error says that one could not be had,
	// such as a signature or a quorum, and Build is called again with the
	// Environments that still lack theirs. A build whose online check failed
	// (fleet.Build.Retry) is one of them: recorded, it tells the objects
	// what is missing, and the error beside it asks for another try.
	Build(ctx context.Context, c Change) error
}

// Definer applies the Environments and Clusters that objects define.
type Definer interface {
	// Define brings what is in force of source's kind to what its objects
	// define. changes are all that differs, those that wait for approval or
	// were rejected among them, with Relaxes empty: it names there the gates
	// each one relaxes, queues those that relax any as a definitions
	// promotion, once for one reference of the source and in place of what
	// waited before, and commits the others with their audit entries. With
	// findings, the errors of the objects, it applies nothing. It records
	// how the set stands (fleet.Definitions), and returns nil once all of
	// that is committed.
	Define(ctx context.Context, source fleet.Source, changes []fleet.DefinitionChange, findings diag.List) error
}

// Options configure a Watcher; Active, Live, Clock, Logger and Rand may be
// nil.
type Options struct {
	Store Store
	// Active reports whether a kind of source defines Environments and
	// Clusters at present: the objects take over the definitions of one that
	// does not, and none of one that does. Nil is every kind.
	Active func(fleet.SourceKind) bool
	// Settings returns the crd settings of process configuration, read
	// again whenever the Control Store changed, as every application of a
	// new configuration is audited there.
	Settings func() config.CRD
	// Connect returns the API of the cluster Ruralz Control runs in. It is
	// called once some setting needs it, again after a failure.
	Connect func() (API, error)
	Builder Builder
	Definer Definer
	// Live is what Nodes report, for the NodeNack reason; nil shows none.
	Live fleet.Live
	// Clock drives every timer; nil selects clock.Real().
	Clock clock.Clock
	// Logger receives the sources' records; nil discards them.
	Logger *slog.Logger
	// Rand draws jitter; nil selects the math/rand/v2 global source. It is
	// called from several goroutines at once.
	Rand rand.Source
	// Views check the objects of control kinds in the hub's version; nil is
	// the embedded schema of it, compiled for the first of them.
	Views *schemaview.Set
}

// Watcher is the CRD source of a Ruralz Control replica.
type Watcher struct {
	o     Options
	max   limits
	views func() (*schemaview.Set, error)
}

// New returns the CRD source; it does nothing before Lead.
func New(o Options) *Watcher {
	if o.Active == nil {
		o.Active = func(fleet.SourceKind) bool { return true }
	}
	if o.Clock == nil {
		o.Clock = clock.Real()
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Rand == nil {
		o.Rand = globalSource{}
	}
	return &Watcher{o: o, max: limits{objects: MaxObjects, bytes: MaxBytes}, views: sync.OnceValues(func() (*schemaview.Set, error) {
		if o.Views != nil {
			return o.Views, nil
		}
		// Compiling a schema takes a while and only control kinds need it.
		idx, err := schemaidx.EmbeddedOf(convert.HubAPIVersion)
		if err != nil {
			return nil, err
		}
		return schemaview.Embedded(idx)
	})}
}

// Lead runs the leader's work until ctx ends: a source per bound namespace
// and one for the control kinds, started and stopped as the settings
// change. Without a binding it reads nothing and opens no connection.
func (w *Watcher) Lead(ctx context.Context) {
	var api API
	sources, ctx := goroutine.NewGroup(ctx)
	defer sources.Stop()
	running := map[string]*runner{}
	defer func() {
		for _, r := range running {
			r.stop()
		}
	}()
	var retry deadline
	failures, logged := 0, ""
	for {
		changed := w.o.Store.Changed()
		want := plan(w.o.Settings())
		for namespace, r := range running {
			if environments, ok := want[namespace]; !ok || !slices.Equal(environments, r.environments) {
				r.stop()
				delete(running, namespace)
			}
		}
		if len(want) > 0 && api == nil && retry.passed(w.o.Clock.Now()) {
			retry = deadline{}
			var err error
			if api, err = w.o.Connect(); err != nil {
				api = nil
				failures++
				retry = at(w.o.Clock.Now().Add(w.backoff(failures)))
				if err.Error() != logged {
					logged = err.Error()
					w.o.Logger.WarnContext(ctx, "kubernetes objects not read", slog.String(catalog.KeyError, logged))
				}
			}
		}
		if api != nil {
			for namespace, environments := range want {
				if running[namespace] == nil {
					running[namespace] = w.start(ctx, sources, api, namespace, environments)
				}
			}
		}
		timer := retry.timer(w.o.Clock)
		select {
		case <-ctx.Done():
			timer.stop()
			return
		case <-changed:
		case <-timer.c:
		}
		timer.stop()
	}
}

// plan returns the sources the settings ask for: each bound namespace with
// its Environments in lexical order, and "" for the cluster-scoped control
// kinds.
func plan(c config.CRD) map[string][]string {
	out := map[string][]string{}
	for _, b := range c.Bindings {
		out[b.Namespace] = append(out[b.Namespace], b.Environment)
	}
	for _, environments := range out {
		slices.Sort(environments)
	}
	if c.ControlKinds {
		out[""] = nil
	}
	return out
}

// runner is a source that runs.
type runner struct {
	environments []string
	cancel       context.CancelFunc
	done         chan struct{}
}

// start runs the source of a namespace, or of the control kinds for "", on a
// goroutine of sources.
func (w *Watcher) start(ctx context.Context, sources *goroutine.Group, api API, namespace string, environments []string) *runner {
	ctx, cancel := context.WithCancel(ctx)
	r := &runner{environments: environments, cancel: cancel, done: make(chan struct{})}
	sources.Go(func() {
		defer close(r.done)
		w.keep(ctx, api, namespace, environments)
	})
	return r
}

// keep runs the source of a namespace until ctx ends. A source that panics has
// nothing that another one takes over, so a new one begins, after the backoff of
// the failures in a row: the faults that are less than RetryMax apart.
func (w *Watcher) keep(ctx context.Context, api API, namespace string, environments []string) {
	for failures := 1; ; failures++ {
		src, begun := w.newSource(api, namespace, environments), w.o.Clock.Now()
		err := goroutine.Try(func() error {
			src.run(ctx)
			return nil
		})
		if err == nil {
			return
		}
		src.log.ErrorContext(ctx, "kubernetes object source panicked, started again", faultlog.Of(err)...)
		if w.o.Clock.Since(begun) >= RetryMax {
			failures = 1
		}
		if w.o.Clock.Sleep(ctx, w.backoff(failures)) != nil {
			return
		}
	}
}

// stop ends the source and waits for it.
func (r *runner) stop() {
	r.cancel()
	<-r.done
}

// backoff returns the full-jitter delay after the n-th failure in a row:
// uniform from RetryMin to the lesser of RetryMax and RetryMin times 2^n.
func (w *Watcher) backoff(n int) time.Duration {
	ceiling := RetryMax
	if n < 6 {
		ceiling = min(RetryMax, RetryMin<<max(n, 1))
	}
	return RetryMin + uniform(w.o.Rand, ceiling-RetryMin)
}

// uniform returns a duration uniformly drawn from [0, d].
func uniform(src rand.Source, d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	hi, _ := bits.Mul64(src.Uint64(), uint64(d)+1)
	return time.Duration(hi) //nolint:gosec // G115: hi ≤ d, a positive Duration.
}

// globalSource draws from the math/rand/v2 global generator, which is safe
// for concurrent use.
type globalSource struct{}

// Uint64 implements rand.Source.
func (globalSource) Uint64() uint64 {
	return rand.Uint64() //nolint:gosec // G404: backoff jitter needs a uniform draw, not an unpredictable one.
}

// deadline is a time to act at; the zero deadline is none.
type deadline struct{ t time.Time }

func at(t time.Time) deadline { return deadline{t} }

// passed reports a deadline that is reached, or none.
func (d deadline) passed(now time.Time) bool { return !now.Before(d.t) }

// earlier returns the first of two deadlines.
func (d deadline) earlier(e deadline) deadline {
	if d.t.IsZero() || (!e.t.IsZero() && e.t.Before(d.t)) {
		return e
	}
	return d
}

// timer waits for d on clk; for no deadline its channel is nil.
func (d deadline) timer(clk clock.Clock) deadlineTimer {
	if d.t.IsZero() {
		return deadlineTimer{}
	}
	t := clk.NewTimerAt(d.t)
	return deadlineTimer{c: t.C(), t: t}
}

type deadlineTimer struct {
	c <-chan time.Time
	t clock.Timer
}

func (d deadlineTimer) stop() {
	if d.t != nil {
		d.t.Stop()
	}
}

// viewErr runs fn on the committed state and returns the first error of
// either.
func viewErr(s Store, fn func(controlstore.View) error) error {
	var inner error
	err := s.View(func(v controlstore.View) { inner = fn(v) })
	return errors.Join(err, inner)
}

// clip shortens s to at most limit bytes at a character's end.
func clip(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	const more = " ..."
	return strings.ToValidUTF8(s[:limit-len(more)], "") + more
}
