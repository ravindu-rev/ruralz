// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package crd

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/config"
	applier "github.com/ravindu-rev/ruralz/internal/control/definition"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// waitBound is how long a test waits for what comes about by itself before
// it fails.
const waitBound = 30 * time.Second

// place is where the objects of a kind are.
type place struct{ plural, namespace string }

// fakeAPI is the API server: it holds objects, tells their changes to those
// who follow them and takes conditions as a server-side apply does.
type fakeAPI struct {
	clk *clocktest.Fake

	mu        sync.Mutex
	version   int
	objects   map[place]map[string]kube.Object
	followers map[place]*fakeFollower
	// lists counts the Follows that started.
	lists int
	// down fails the lists and watches of a plural.
	down map[string]error
	// refuse fails the write to an object.
	refuse func(p place, name string) error
	// mute leaves the event of a status write to the test, as one that is
	// under way.
	mute bool
	// writes are the status writes taken, "routes/shop/orders" each, and
	// tried those attempted.
	writes, tried []string
}

// fakeFollower is one Follow.
type fakeFollower struct {
	kube.ObjectObserver
	limit kube.ObjectLimit
}

func newFakeAPI(clk *clocktest.Fake) *fakeAPI {
	return &fakeAPI{clk: clk, objects: map[place]map[string]kube.Object{}, followers: map[place]*fakeFollower{}, down: map[string]error{}}
}

// Follow implements API: it lists the objects, unless the API server is
// down for them, and then only waits, as the test's calls tell the events.
func (a *fakeAPI) Follow(ctx context.Context, res kube.Resource, namespace string, limit kube.ObjectLimit, backoff func(int) time.Duration, ob kube.ObjectObserver) {
	p, f := place{res.Plural, namespace}, &fakeFollower{ob, limit}
	a.mu.Lock()
	a.lists++
	a.followers[p] = f
	if err := a.down[p.plural]; err != nil {
		ob.Failed(err)
	} else {
		a.listLocked(p)
	}
	a.mu.Unlock()
	if d := backoff(1); d < RetryMin || d > RetryMax {
		panic(fmt.Sprintf("backoff of %v", d))
	}
	<-ctx.Done()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.followers[p] == f {
		delete(a.followers, p)
	}
}

// listLocked tells a follower every object, up to its limit.
func (a *fakeAPI) listLocked(p place) {
	f := a.followers[p]
	list := slices.SortedFunc(maps.Values(a.objects[p]), func(x, y kube.Object) int { return cmp.Compare(x.Name, y.Name) })
	f.Listed(list[:min(len(list), f.limit.Objects)], len(list) > f.limit.Objects)
}

// put creates or changes an object as a field manager does.
func (a *fakeAPI) put(k v1alpha1.Kind, namespace, name, spec, manager string) {
	a.edit(k, namespace, name, func(o *kube.Object) {
		if string(o.Spec) != spec {
			o.Spec = []byte(spec)
			o.Generation++
		}
		now := a.clk.Now().Truncate(time.Second)
		o.Changes = append(slices.DeleteFunc(slices.Clone(o.Changes), func(c kube.Change) bool { return c.Manager == manager }), kube.Change{Manager: manager, Time: now})
	})
}

// edit changes an object, making it when there is none, and tells it.
func (a *fakeAPI) edit(k v1alpha1.Kind, namespace, name string, change func(*kube.Object)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	p := place{pluralOf(k), namespace}
	o, ok := a.objects[p][name]
	if !ok {
		o = kube.Object{Name: name, Created: a.clk.Now().Truncate(time.Second)}
	}
	change(&o)
	a.storeLocked(p, o)
	if ob := a.followers[p]; ob != nil && a.down[p.plural] == nil {
		ob.Changed(a.objects[p][name])
	}
}

func (a *fakeAPI) storeLocked(p place, o kube.Object) {
	a.version++
	o.Version = fmt.Sprint(a.version)
	if a.objects[p] == nil {
		a.objects[p] = map[string]kube.Object{}
	}
	a.objects[p][o.Name] = o
}

// remove deletes an object.
func (a *fakeAPI) remove(k v1alpha1.Kind, namespace, name string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	p := place{pluralOf(k), namespace}
	delete(a.objects[p], name)
	if ob := a.followers[p]; ob != nil && a.down[p.plural] == nil {
		ob.Deleted(name)
	}
}

// fail makes the API server refuse the lists and watches of kinds, every
// one without an argument; a nil error lets it answer again, telling each
// follower what it holds now.
func (a *fakeAPI) fail(err error, kinds ...v1alpha1.Kind) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, k := range slices.Concat(bundleKinds(), controlKinds()) {
		if len(kinds) > 0 && !slices.Contains(kinds, k.name) {
			continue
		}
		a.down[k.plural] = err
		for p, ob := range a.followers {
			switch {
			case p.plural != k.plural:
			case err != nil:
				ob.Failed(err)
			default:
				a.listLocked(p)
			}
		}
	}
}

// resume lets the API server answer again and every follower go on from
// where it was: no object changed meanwhile.
func (a *fakeAPI) resume() {
	a.mu.Lock()
	defer a.mu.Unlock()
	clear(a.down)
	for _, f := range a.followers {
		f.Current()
	}
}

// WriteConditions implements API.
func (a *fakeAPI) WriteConditions(_ context.Context, res kube.Resource, namespace string, obj kube.Object, conditions []kube.Condition) (kube.Object, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	p := place{res.Plural, namespace}
	a.tried = append(a.tried, p.plural+"/"+namespace+"/"+obj.Name)
	if a.refuse != nil {
		if err := a.refuse(p, obj.Name); err != nil {
			return kube.Object{}, err
		}
	}
	o, ok := a.objects[p][obj.Name]
	if !ok || o.Version != obj.Version {
		return kube.Object{}, kube.ErrChanged
	}
	o.Conditions = slices.Clone(conditions)
	a.storeLocked(p, o)
	a.writes = append(a.writes, a.tried[len(a.tried)-1])
	if ob := a.followers[p]; ob != nil && a.down[p.plural] == nil && !a.mute {
		ob.Changed(a.objects[p][obj.Name])
	}
	return a.objects[p][obj.Name], nil
}

// object returns an object as it is.
func (a *fakeAPI) object(k v1alpha1.Kind, namespace, name string) kube.Object {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.objects[place{pluralOf(k), namespace}][name]
}

// condition returns a condition of an object as "status reason: message",
// "" without one.
func (a *fakeAPI) condition(k v1alpha1.Kind, namespace, name, typ string) string {
	o := a.object(k, namespace, name)
	c, ok := (&entry{obj: o}).condition(typ)
	if !ok {
		return ""
	}
	return string(c.Status) + " " + c.Reason + ": " + c.Message
}

// count returns how many writes and attempts there were.
func (a *fakeAPI) count() (writes, tried int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.writes), len(a.tried)
}

func (a *fakeAPI) followed() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for p := range a.followers {
		out = append(out, p.plural+"/"+p.namespace)
	}
	slices.Sort(out)
	return out
}

func pluralOf(k v1alpha1.Kind) string {
	for _, x := range slices.Concat(bundleKinds(), controlKinds()) {
		if x.name == k {
			return x.plural
		}
	}
	panic("no kind " + string(k))
}

// fakeBuilder is the Revision build: it records a build of each
// Environment, as the real one does.
type fakeBuilder struct {
	r *rig

	mu    sync.Mutex
	calls []Change
	// errs are the errors of the next calls, which build nothing, and down
	// that of every call after them until it is nil.
	errs []error
	down error
	// invalid returns the errors of a Bundle that does not validate, none
	// for one that does.
	invalid func(environment string, c Change) diag.List
	// too is an error returned beside the builds that are recorded, which
	// are to be tried again then.
	too   error
	built int
}

// Stands implements Builder: a build is of its source and of what it read
// of its Environment.
func (b *fakeBuilder) Stands(env fleet.Environment, last fleet.Build, source fleet.Source) (bool, error) {
	inputs, err := env.Inputs().Digest()
	return last.ID != "" && last.Source.Change() == source.Change() && last.Source.Name == source.Name && last.Inputs == inputs, err
}

// Converters implements Builder.
func (*fakeBuilder) Converters() (*convert.Registry, error) { return convert.Default(), nil }

// Build implements Builder.
func (b *fakeBuilder) Build(ctx context.Context, c Change) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, c)
	if len(b.errs) > 0 {
		err := b.errs[0]
		b.errs = b.errs[1:]
		return err
	}
	if b.down != nil {
		return b.down
	}
	for _, environment := range c.Environments {
		var diags diag.List
		if b.invalid != nil {
			diags = b.invalid(environment, c)
		}
		if err := b.record(ctx, environment, c.Source, diags); err != nil {
			return err
		}
	}
	return b.too
}

// after makes every call return err once it recorded its builds.
func (b *fakeBuilder) after(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.too = err
}

// record commits a build: of the Revision revisionOf names, or failed.
func (b *fakeBuilder) record(ctx context.Context, environment string, src fleet.Source, diags diag.List) error {
	var env fleet.Environment
	if err := viewErr(b.r.store, func(v controlstore.View) (err error) {
		env, _, _, err = fleet.Get[fleet.Environment](v, fleet.BucketEnvironments, environment)
		return err
	}); err != nil {
		return err
	}
	inputs, err := env.Inputs().Digest()
	if err != nil {
		return err
	}
	b.built++
	rec := fleet.Build{
		ID: fmt.Sprintf("%08d", b.built), Environment: environment, Source: src, At: b.r.clk.Now(), Digest: revisionOf(environment, src.Ref),
		Inputs: inputs, Retry: b.too != nil,
	}
	if diags.HasErrors() {
		rec.Digest, rec.Code = controlstore.Digest{}, diags.FirstErrorCode()
		rec.Diagnostics, _ = json.Marshal(diags)
	}
	op, err := fleet.Put(fleet.BucketBuilds, fleet.Key(environment, rec.ID), rec, controlstore.Cond{Absent: true})
	if err != nil {
		return err
	}
	_, err = b.r.store.Propose(ctx, controlstore.Proposal{Ops: []controlstore.Op{op}})
	return err
}

// revisionOf is the digest of the Revision a set builds for an Environment.
func revisionOf(environment, ref string) controlstore.Digest {
	return controlstore.Sum([]byte(environment + " " + ref))
}

// fail makes every call fail with err, none with nil.
func (b *fakeBuilder) fail(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.down = err
}

func (b *fakeBuilder) called() []Change {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.calls)
}

// definer is the applier of a replica, whose calls a test sees and fails.
type definer struct {
	*applier.Applier

	mu    sync.Mutex
	calls []defined
	errs  []error
	// lost takes a set and applies nothing.
	lost bool
	// before runs before the next set is applied.
	before func()
}

// defined is a call of Define.
type defined struct {
	source   fleet.Source
	changes  []fleet.DefinitionChange
	findings diag.List
}

// Define implements Definer.
func (d *definer) Define(ctx context.Context, src fleet.Source, changes []fleet.DefinitionChange, findings diag.List) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, defined{src, changes, findings})
	if len(d.errs) > 0 {
		err := d.errs[0]
		d.errs = d.errs[1:]
		if err != nil {
			return err
		}
	}
	if d.lost {
		return nil
	}
	if fn := d.before; fn != nil {
		d.before = nil
		fn()
	}
	return d.Applier.Define(ctx, src, changes, findings)
}

func (d *definer) called() []defined {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.calls)
}

// fakeLive is what Nodes report.
type fakeLive struct {
	mu    sync.Mutex
	nodes map[string][]fleet.NodeStatus
}

func (l *fakeLive) Node(string) (fleet.NodeStatus, bool) { return fleet.NodeStatus{}, false }

func (l *fakeLive) Nodes(cluster string) []fleet.NodeStatus {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.nodes[cluster])
}
func (l *fakeLive) Steady() time.Time        { return time.Time{} }
func (l *fakeLive) Changed() <-chan struct{} { return nil }

// refuse makes a Node of a Cluster refuse a Revision.
func (l *fakeLive) refuse(cluster, node, code string, d controlstore.Digest) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.nodes == nil {
		l.nodes = map[string][]fleet.NodeStatus{}
	}
	l.nodes[cluster] = append(l.nodes[cluster], fleet.NodeStatus{NodeID: node, Cluster: cluster, Nack: &fleet.NodeNack{Assignment: fleet.AssignmentRef{Digest: d}, Code: code}})
}

// logBuffer keeps the log's records as text.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

// lines returns the records that hold text.
func (l *logBuffer) lines(text string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for line := range strings.Lines(l.buf.String()) {
		if strings.Contains(line, text) {
			out = append(out, line)
		}
	}
	return out
}

// rig is a Watcher among fakes.
type rig struct {
	t       *testing.T
	clk     *clocktest.Fake
	store   *controlstoretest.Store
	api     *fakeAPI
	builder *fakeBuilder
	definer *definer
	live    *fakeLive
	logs    *logBuffer
	w       *Watcher

	// seen counts the definition.changed entries defines returned.
	seen int

	mu       sync.Mutex
	settings config.CRD
	// noGit says that no Git source defines Environments and Clusters.
	noGit bool
	// connects are the errors of the next Connects, and connected counts
	// them all.
	connects  []error
	connected int
	stop      func()
}

// newRig returns a Watcher that binds each namespace to the Environments
// named after it, "shop: staging prod". It leads once lead is called.
func newRig(t *testing.T, bindings ...string) *rig {
	t.Helper()
	clk := clocktest.New(testTime())
	r := &rig{t: t, clk: clk, store: controlstoretest.New(clk), api: newFakeAPI(clk), live: &fakeLive{}, logs: &logBuffer{}}
	r.builder, r.definer = &fakeBuilder{r: r}, &definer{Applier: applier.New(applier.Options{Store: r.store, Active: r.active, Clock: clk})}
	r.bind(false, bindings...)
	r.w = r.watcher()
	t.Cleanup(r.unlead)
	return r
}

// active reports the kinds of source that define Environments and Clusters.
func (r *rig) active(kind fleet.SourceKind) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return kind == fleet.SourceCRD && r.settings.ControlKinds || kind == fleet.SourceGit && !r.noGit
}

// watcher returns a Watcher of the rig, as another replica's.
func (r *rig) watcher() *Watcher {
	return New(Options{
		Store: r.store, Active: r.active, Live: r.live, Clock: r.clk, Rand: zeroSource{},
		Settings: func() config.CRD {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.settings
		},
		Connect: func() (API, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.connected++
			if len(r.connects) > 0 {
				err := r.connects[0]
				r.connects = r.connects[1:]
				if err != nil {
					return nil, err
				}
			}
			return r.api, nil
		},
		Builder: r.builder, Definer: r.definer, Logger: slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
}

// zeroSource makes every backoff the shortest, a second.
type zeroSource struct{}

func (zeroSource) Uint64() uint64 { return 0 }

// bind applies a new configuration, as a reload does.
func (r *rig) bind(controlKinds bool, bindings ...string) {
	var c config.CRD
	c.ControlKinds = controlKinds
	for _, b := range bindings {
		namespace, environments, _ := strings.Cut(b, ": ")
		for _, e := range strings.Fields(environments) {
			c.Bindings = append(c.Bindings, config.CRDBinding{Namespace: namespace, Environment: e})
		}
	}
	r.mu.Lock()
	r.settings = c
	r.mu.Unlock()
	r.commit(controlstore.Put{Bucket: "test", Key: "configuration", Value: []byte("applied")})
}

// lead makes the Watcher lead until unlead.
func (r *rig) lead() {
	ctx, cancel := context.WithCancel(r.t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.w.Lead(ctx)
	}()
	r.stop = func() {
		cancel()
		<-done
	}
}

func (r *rig) unlead() {
	if r.stop != nil {
		r.stop()
		r.stop = nil
	}
}

// commit commits ops.
func (r *rig) commit(ops ...controlstore.Op) {
	r.t.Helper()
	if _, err := r.store.Propose(context.WithoutCancel(r.t.Context()), controlstore.Proposal{Ops: ops}); err != nil {
		r.t.Fatal(err)
	}
}

// put commits a record.
func (r *rig) put(bucket, key string, rec any) {
	r.t.Helper()
	op, err := fleet.Put(bucket, key, rec, controlstore.Cond{})
	if err != nil {
		r.t.Fatal(err)
	}
	r.commit(op)
}

// environment defines an Environment, each with one Cluster named after it.
func (r *rig) environment(names ...string) {
	r.t.Helper()
	for _, name := range names {
		r.put(fleet.BucketEnvironments, name, fleet.Environment{Name: name, Source: fleet.Source{Kind: fleet.SourceGit}, At: r.clk.Now()})
		r.put(fleet.BucketClusters, name+"-eu", fleet.Cluster{
			Name: name + "-eu", Spec: v1alpha1.ClusterSpec{Environment: name}, Source: fleet.Source{Kind: fleet.SourceGit}, At: r.clk.Now(),
		})
	}
}

// rollout commits a Rollout of a set's Revision, the n-th of its Cluster.
func (r *rig) rollout(cluster, environment string, n int, src fleet.Source, state fleet.RolloutState) {
	r.t.Helper()
	id := fmt.Sprintf("%08d", n)
	r.put(fleet.BucketRollouts, fleet.Key(cluster, id), fleet.Rollout{
		ID: id, Cluster: cluster, Environment: environment, Digest: revisionOf(environment, src.Ref), Source: src, State: state, At: r.clk.Now(),
	})
}

// until steps the clock second by second until cond holds.
func (r *rig) until(what string, cond func() bool) {
	r.t.Helper()
	r.poll(what, cond, func() { r.clk.Advance(time.Second) })
}

// wait waits for cond at the time it is.
func (r *rig) wait(what string, cond func() bool) {
	r.t.Helper()
	r.poll(what, cond, func() {})
}

func (r *rig) poll(what string, cond func() bool, step func()) {
	r.t.Helper()
	deadline := time.Now().Add(waitBound)
	for !cond() {
		if time.Now().After(deadline) {
			r.t.Fatalf("%s did not come about; log:\n%s", what, strings.Join(r.logs.lines(""), ""))
		}
		step()
		time.Sleep(100 * time.Microsecond)
	}
}

// awaitDue waits until a timer is due in d.
func (r *rig) awaitDue(d time.Duration) {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(r.t.Context(), waitBound)
	defer cancel()
	if err := r.clk.BlockUntilDue(ctx, r.clk.Now().Add(d)); err != nil {
		r.t.Fatalf("no timer due in %v: %v", d, err)
	}
}

// builds waits until the builder was called n times and returns the calls.
func (r *rig) builds(n int) []Change {
	r.t.Helper()
	r.until(fmt.Sprintf("build %d", n), func() bool { return len(r.builder.called()) >= n })
	calls := r.builder.called()
	if len(calls) != n {
		r.t.Fatalf("%d builds, want %d", len(calls), n)
	}
	return calls
}

// quiet steps the clock well past every window and backoff.
func (r *rig) quiet() {
	r.t.Helper()
	for range 3 * int(MaxDelay/time.Second) {
		r.clk.Advance(time.Second)
		time.Sleep(20 * time.Microsecond)
	}
}

// audits returns the crd.changed entries: "manager target digest".
func (r *rig) audits() []string {
	r.t.Helper()
	var out []string
	if err := r.store.View(func(v controlstore.View) {
		for _, e := range v.AuditEntries() {
			var a audit.Entry
			if err := json.Unmarshal(e.Data, &a); err != nil {
				r.t.Error(err)
			}
			if a.Action == audit.ActionCRDChanged && a.Actor.Kind == audit.ActorKubernetes && a.Result == audit.ResultSuccess {
				out = append(out, strings.Join([]string{a.Actor.Name, a.Target, strings.Join(a.Digests, ",")}, " "))
			}
		}
	}); err != nil {
		r.t.Fatal(err)
	}
	return out
}

// objectSet returns the set recorded of a namespace.
func (r *rig) objectSet(namespace string) (fleet.ObjectSet, bool) {
	r.t.Helper()
	var set fleet.ObjectSet
	var ok bool
	if err := viewErr(r.store, func(v controlstore.View) (err error) {
		set, _, ok, err = fleet.Get[fleet.ObjectSet](v, fleet.BucketCRDSources, fleet.ObjectSetKey(namespace))
		return err
	}); err != nil {
		r.t.Fatal(err)
	}
	return set, ok
}

// authorsOf returns the names of a source's authors.
func authorsOf(s fleet.Source) string {
	var names []string
	for _, a := range s.Authors {
		names = append(names, a.Name)
	}
	return strings.Join(names, " ")
}

// errDown is an API server that is gone.
var errDown = errors.New("connection refused")
