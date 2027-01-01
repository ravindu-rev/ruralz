// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package conversion

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/crd"
	"github.com/ravindu-rev/ruralz/internal/control/deployment"
	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Timing of the leader's looks at the definitions, every one a target
// (docs/architecture/04-control-plane-and-gitops.md "Conversion webhook").
const (
	// LookInterval is how often the leader looks at the definitions, and
	// RetryInterval how often while one of them is not as it is to be.
	LookInterval  = time.Minute
	RetryInterval = 10 * time.Second
	// MaxSilence is how long a webhook that a definition names may fail
	// before the leader replaces it, or takes it out where it has none that
	// answers. Each time that the webhook of another deployment is back in the
	// definition after that, the time doubles, up to MaxDoublings times.
	MaxSilence   = 3 * time.Minute
	MaxDoublings = 8
	// MaxUnread is how long the API server may fail to read through the
	// deployment's own webhook, which answers the leader, before the leader
	// takes it out of the definitions, and HoldBack for how long it stays
	// out; the time doubles with each such failure, up to MaxHoldBack.
	MaxUnread   = time.Minute
	HoldBack    = time.Hour
	MaxHoldBack = 24 * time.Hour
	// maxReads bounds the kinds and namespaces in which a look searches for
	// an object to read.
	maxReads = 16
)

// API is the Kubernetes API as a Keeper uses it.
type API interface {
	// Get returns a definition by its name.
	Get(ctx context.Context, name string) (kube.Definition, error)
	// Convert has a webhook convert the objects of a definition, or none.
	Convert(ctx context.Context, manager string, def kube.Definition, webhook *kube.ConversionWebhook) (kube.Definition, error)
	// Reads reads one object of a kind in a version and a namespace, and
	// reports whether there is one. The error is kube.ErrFailed where the API
	// server failed.
	Reads(ctx context.Context, res kube.Resource, version, namespace string) (bool, error)
}

// Status is how a definition stands.
type Status string

// Statuses of a definition.
const (
	// Single is a definition of one version, which needs no conversion.
	Single Status = "single"
	// Named is one that names the webhook of this deployment, which answers.
	Named Status = "named"
	// Other is one that names the webhook of another deployment of Ruralz
	// Control, which answers.
	Other Status = "other"
	// Unnamed is one of several versions that names no webhook.
	Unnamed Status = "unnamed"
	// Failing is one whose webhook fails.
	Failing Status = "failing"
	// Early is one that serves a version Ruralz Control does not convert yet.
	Early Status = "early"
	// Foreign is one that somebody else keeps.
	Foreign Status = "foreign"
	// Missing is one that is not installed.
	Missing Status = "missing"
	// Unread is one that could not be read.
	Unread Status = "unread"
)

// State is a definition as the leader last saw it.
type State struct {
	// Name is the definition's, such as routes.ruralz.io.
	Name string
	// Versions are those it serves, such as v1alpha1, and Storage the one that
	// an object is stored in when it is written.
	Versions []string
	Storage  string
	// Webhook is the Service, or the URL, of the webhook it names.
	Webhook string
	Status  Status
	// Message says what there is to know or to do, if anything.
	Message string
}

// KeeperOptions configure a Keeper. Service, Converters, Dial, Clock and
// Logger may be left zero.
type KeeperOptions struct {
	// Settings returns the crd settings of process configuration. The keeper
	// reads the definitions only for a deployment that reads their objects.
	Settings func() config.CRD
	// Changed returns a channel that is closed once the Control Store
	// changed, after which the keeper asks again for what is below.
	Changed func() <-chan struct{}
	// Versions returns the apiVersions, such as ruralz/v1alpha1, that the
	// Control Store's version serves.
	Versions func() ([]string, error)
	// CAs returns the certificates, in PEM, that the webhook's certificate of
	// any replica verifies against: while the server CA is replaced, the old
	// and the new one.
	CAs func() ([]byte, error)
	// Service is the Service of this deployment's webhook, zero for none.
	Service deployment.Service
	// Connect returns the API of the cluster Ruralz Control runs in.
	Connect func() (API, error)
	// Converters are those of the build; nil selects convert.Default().
	Converters *convert.Registry
	// Dial reaches Services; nil selects a net.Dialer.
	Dial Dial
	// Clock drives every timer; nil selects clock.Real().
	Clock clock.Clock
	// Logger receives what changes; nil discards it.
	Logger *slog.Logger
}

// Keeper has the definitions of ruralz.io name the webhook of the deployment.
type Keeper struct {
	o      KeeperOptions
	states atomic.Pointer[[]State]
}

// NewKeeper returns a Keeper; it does nothing before Lead.
func NewKeeper(o KeeperOptions) *Keeper {
	if o.Converters == nil {
		o.Converters = convert.Default()
	}
	if o.Clock == nil {
		o.Clock = clock.Real()
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	return &Keeper{o: o}
}

// States returns the definitions as the last look of this term saw them, nil
// for a replica that does not lead or a deployment that reads no objects.
func (k *Keeper) States() []State {
	if s := k.states.Load(); s != nil {
		return slices.Clone(*s)
	}
	return nil
}

// wishes are what the definitions are to say, as far as this deployment
// decides it.
type wishes struct {
	// namespaces are those bound to an Environment, and control is whether the
	// cluster-scoped kinds are read.
	namespaces []string
	control    bool
	// versions are the versions converted, such as v1alpha1.
	versions []string
	cas      []byte
}

func (w wishes) equal(x wishes) bool {
	return slices.Equal(w.namespaces, x.namespaces) && w.control == x.control && slices.Equal(w.versions, x.versions) && bytes.Equal(w.cas, x.cas)
}

func (w wishes) none() bool { return len(w.namespaces) == 0 && !w.control }

func (k *Keeper) wishes() (wishes, error) {
	s := k.o.Settings()
	w := wishes{control: s.ControlKinds}
	for _, b := range s.Bindings {
		if !slices.Contains(w.namespaces, b.Namespace) {
			w.namespaces = append(w.namespaces, b.Namespace)
		}
	}
	slices.Sort(w.namespaces)
	if w.none() {
		return w, nil
	}
	versions, err := k.o.Versions()
	if err != nil {
		return w, err
	}
	for _, v := range versions {
		_, version, _ := strings.Cut(v, "/")
		w.versions = append(w.versions, version)
	}
	slices.Sort(w.versions)
	if k.o.Service == (deployment.Service{}) {
		return w, nil
	}
	if w.cas, err = k.o.CAs(); err == nil && len(w.cas) == 0 {
		err = errors.New("there is no server CA")
	}
	return w, err
}

// Lead keeps the definitions for a leader until ctx ends.
func (k *Keeper) Lead(ctx context.Context) {
	defer k.states.Store(nil)
	t := newTerm(k)
	var last wishes
	var due time.Time
	for {
		changed := k.o.Changed()
		w, err := k.wishes()
		now := k.o.Clock.Now()
		switch {
		case err != nil:
			// Whatever the definitions say stays as it is.
			due = now.Add(RetryInterval)
			t.warn(ctx, err)
		case w.none():
			k.states.Store(nil)
			last, due = w, now.Add(LookInterval)
		case !w.equal(last) || !now.Before(due):
			last, due = w, now.Add(t.look(ctx, w, now))
		}
		timer := k.o.Clock.NewTimerAt(due)
		select {
		case <-ctx.Done():
		case <-changed:
		case <-timer.C():
		}
		timer.Stop()
		if ctx.Err() != nil {
			return
		}
	}
}

// Leave takes the webhook of this deployment out of the definitions that name
// it, for the leader of a deployment that another one replaced: its replicas
// are not ready any more, so the Service leads the API server to none of them.
// It returns once no definition names the webhook, or when ctx ends.
func (k *Keeper) Leave(ctx context.Context) {
	if s := k.o.Settings(); k.o.Service == (deployment.Service{}) || len(s.Bindings) == 0 && !s.ControlKinds {
		return
	}
	t := newTerm(k)
	for {
		again := t.leave(ctx)
		if again == 0 || ctx.Err() != nil {
			return
		}
		timer := k.o.Clock.NewTimer(again)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C():
		}
	}
}

// term is what a leader remembers from look to look.
type term struct {
	k   *Keeper
	api API
	// silent is since when the webhook that a definition names fails, and
	// replaced is how often the leader replaced another deployment's there or
	// took it out, both by the definition's name.
	silent   map[string]silence
	replaced map[string]int
	// unread is since when the API server does not read through the webhook of
	// this deployment, back is until when the leader names it nowhere for
	// that, and backs is how often that was in a row.
	unread, back time.Time
	backs        int
	// place is where the search for an object to read goes on.
	place int
	// told are the records of the last look.
	told map[string]bool
}

func newTerm(k *Keeper) *term {
	return &term{k: k, silent: map[string]silence{}, replaced: map[string]int{}, told: map[string]bool{}}
}

// connect connects to the API, and logs why it cannot.
func (t *term) connect(ctx context.Context) bool {
	if t.api != nil {
		return true
	}
	api, err := t.k.o.Connect()
	if err != nil {
		t.warn(ctx, err)
		return false
	}
	t.api = api
	return true
}

// leave has no definition name the webhook of this deployment, and returns the
// time until the next try, 0 once none does.
func (t *term) leave(ctx context.Context) time.Duration {
	if !t.connect(ctx) {
		return LookInterval
	}
	l := &look{term: t, now: t.k.o.Clock.Now()}
	var states []State
	var again time.Duration
	for _, res := range resources() {
		def, err := t.api.Get(ctx, res.String())
		st := State{Name: res.String()}
		switch {
		case errors.Is(err, kube.ErrNoDefinition):
			continue
		case err != nil:
			st.Status, st.Message, again = Unread, err.Error(), LookInterval
		case !t.k.owns(def.Webhook):
			continue
		case !l.alike(versionsOf(&def)):
			st.Status, st.Message, again = Failing, "this deployment is retired, and the API server cannot convert the objects without a webhook", LookInterval
		default:
			st.Status, st.Message = l.write(ctx, &def, nil, Unnamed, "this deployment is retired, and names its webhook no longer")
		}
		states = append(states, st)
	}
	if ctx.Err() != nil {
		return 0
	}
	t.tell(ctx, states)
	if l.pending {
		return RetryInterval
	}
	return again
}

// silence is a webhook that fails, as a definition names it, and since when.
type silence struct {
	webhook *kube.ConversionWebhook
	since   time.Time
}

// look is one look at the definitions.
type look struct {
	*term
	w   wishes
	now time.Time
	// own is what a definition is to say, nil without a Service.
	own *kube.ConversionWebhook
	// answers are what the webhooks answered, each asked once.
	answers []answer
	// pending is a definition that is not as it is to be.
	pending bool
}

type answer struct {
	webhook  *kube.ConversionWebhook
	versions []string
	err      error
}

// look looks at every definition, writes what has to change, and returns the
// time until the next look.
func (t *term) look(ctx context.Context, w wishes, now time.Time) time.Duration {
	if !t.connect(ctx) {
		return LookInterval
	}
	l := &look{term: t, w: w, now: now}
	if s := t.k.o.Service; s != (deployment.Service{}) {
		l.own = webhookAt(s, w.cas)
	}
	all := resources()
	defs, states := make([]kube.Definition, len(all)), make([]State, len(all))
	for i, res := range all {
		def, err := t.api.Get(ctx, res.String())
		st := State{Name: res.String()}
		switch {
		case errors.Is(err, kube.ErrNoDefinition):
			st.Status, st.Message = Missing, "it is not installed"
		case err != nil:
			st.Status, st.Message = Unread, err.Error()
		default:
			st.Status, st.Message = l.keep(ctx, res, &def)
			st.Versions, st.Storage, st.Webhook = def.Served, def.Storage, nameOf(def.Webhook)
		}
		defs[i], states[i] = def, st
	}
	l.checkReads(ctx, defs, states)
	if ctx.Err() != nil {
		// What failed then says nothing of the definitions.
		return LookInterval
	}
	t.k.states.Store(&states)
	t.tell(ctx, states)
	if l.pending {
		return RetryInterval
	}
	return LookInterval
}

// keep has a definition of the kind res name the webhook it is to name, and
// says how it then stands.
func (l *look) keep(ctx context.Context, res kube.Resource, def *kube.Definition) (Status, string) {
	if def.Group != res.Group || def.Kind != res.Kind {
		return Foreign, "it defines the kind " + def.Kind + " of the group " + def.Group + ", which is not of Ruralz"
	}
	versions := versionsOf(def)
	if len(versions) == 1 {
		return Single, ""
	}
	for _, v := range versions {
		if !l.k.o.Converters.Serves(bundled(v)) {
			return Early, "it has the version " + v + ", which this release of Ruralz Control does not serve"
		}
		if !slices.Contains(l.w.versions, v) {
			return Early, "it has the version " + v + ", which Ruralz Control serves once the upgrade to this release is finalized (ruralz control finalize)"
		}
	}
	if def.Webhook != nil {
		return l.keepNamed(ctx, def, versions)
	}
	delete(l.silent, def.Name)
	if why := l.unable(ctx, versions); why != "" {
		return Unnamed, why
	}
	return l.write(ctx, def, l.own, Named, "")
}

// keepNamed is keep for a definition that names a webhook. One that fails for
// long keeps the API server from reading objects in any version but the one
// each is stored in, so it gives way to the webhook of this deployment, or to
// none where that cannot be named and the API server converts without.
func (l *look) keepNamed(ctx context.Context, def *kube.Definition, versions []string) (Status, string) {
	named := def.Webhook
	other := !l.k.owns(named)
	if other && !ofDeployment(named) {
		return Foreign, "it names a webhook that is not of Ruralz Control"
	}
	// right is a definition that says what it is to say, and gone a webhook
	// that failed for as long as it may.
	right, gone := l.own != nil && same(named, l.own), false
	if err := l.ask(ctx, named, versions); err != nil {
		l.pending = true
		most := MaxSilence
		if other {
			most <<= min(l.replaced[def.Name], MaxDoublings)
		}
		gone = l.failingFor(def.Name, named) >= most
		if !gone && (right || other) || right && !l.alike(versions) {
			return Failing, err.Error()
		}
	} else {
		delete(l.silent, def.Name)
		switch {
		case right:
			return Named, ""
		case other:
			return Other, ""
		}
	}
	var status Status
	var message string
	switch why := l.unable(ctx, versions); {
	case why == "":
		status, message = l.write(ctx, def, l.own, Named, "")
	case gone && l.alike(versions):
		status, message = l.write(ctx, def, nil, Unnamed, why)
	default:
		return Failing, why
	}
	if other && status != Failing {
		l.replaced[def.Name]++
	}
	return status, message
}

// unable says why the webhook of this deployment cannot be named, "" for one
// that can.
func (l *look) unable(ctx context.Context, versions []string) string {
	if l.own == nil {
		return "this deployment has no webhook that the API server can call: its replicas do not have the addresses that the Helm chart gives them"
	}
	if l.now.Before(l.back) {
		return "the API server does not read objects through the webhook of this deployment, which is named again after " + l.back.UTC().Format(time.RFC3339)
	}
	if err := l.ask(ctx, l.own, versions); err != nil {
		l.pending = true
		return "the webhook of this deployment is named once it answers: " + err.Error()
	}
	return ""
}

// write names webhook in def, or none, and returns the status and the message
// of a definition that says so, or those of one that could not be written.
func (l *look) write(ctx context.Context, def *kube.Definition, webhook *kube.ConversionWebhook, status Status, message string) (Status, string) {
	next, err := l.api.Convert(ctx, kube.ConversionManager, *def, webhook)
	if err != nil {
		l.pending = true
		if status = Unnamed; def.Webhook != nil {
			status = Failing
		}
		return status, "its spec.conversion is not written: " + err.Error()
	}
	*def = next
	delete(l.silent, def.Name)
	return status, message
}

// ask asks a webhook for objects in each of versions, once in a look, and
// returns what is wrong with it.
func (l *look) ask(ctx context.Context, w *kube.ConversionWebhook, versions []string) error {
	for _, a := range l.answers {
		if same(a.webhook, w) && slices.Equal(a.versions, versions) {
			return a.err
		}
	}
	err := caller{dial: l.k.o.Dial, now: l.k.o.Clock.Now}.ask(ctx, w, versions)
	l.answers = append(l.answers, answer{webhook: w, versions: versions, err: err})
	return err
}

// failingFor returns for how long the webhook that a definition names has
// failed at every look.
func (l *look) failingFor(definition string, w *kube.ConversionWebhook) time.Duration {
	s, ok := l.silent[definition]
	if !ok || !same(s.webhook, w) {
		s = silence{webhook: w, since: l.now}
		l.silent[definition] = s
	}
	return l.now.Sub(s.since)
}

// alike reports that versions tell a definition's objects apart by their
// apiVersion alone, so that the API server converts them without a webhook.
func (l *look) alike(versions []string) bool {
	return !slices.ContainsFunc(versions, func(v string) bool { return !l.k.o.Converters.Alike(convert.HubAPIVersion, bundled(v)) })
}

// checkReads checks that the API server itself reads objects through the
// webhook of this deployment, which what is between the two, such as a
// firewall of the control plane, can prevent while the webhook answers the
// leader. Definitions that do well without the webhook name it no longer
// then, so that their objects can be read.
func (l *look) checkReads(ctx context.Context, defs []kube.Definition, states []State) {
	err := l.read(ctx, defs, states)
	if err == nil {
		l.unread = time.Time{}
		return
	}
	if l.pending = true; l.unread.IsZero() {
		l.unread = l.now
	}
	out := l.now.Sub(l.unread) >= MaxUnread
	if out {
		l.unread, l.back = time.Time{}, l.now.Add(min(HoldBack<<min(l.backs, MaxDoublings), MaxHoldBack))
		l.backs++
	}
	for i := range defs {
		if states[i].Status != Named {
			continue
		}
		message := "the API server does not read objects through the webhook of this deployment, which answers the leader: " + err.Error()
		if states[i].Status, states[i].Message = Failing, message; !out || !l.alike(versionsOf(&defs[i])) {
			continue
		}
		states[i].Status, states[i].Message = l.write(ctx, &defs[i], nil, Unnamed, message+"; it is named again after "+l.back.UTC().Format(time.RFC3339))
		states[i].Webhook = nameOf(defs[i].Webhook)
	}
}

// read has the API server read an object through the webhook of this
// deployment: the first one that a kind has whose definition names it, in each
// version. The object is stored in one of them, the definition's or an earlier
// one that it was written in, and takes the webhook in every other. So read
// returns the API server's error in one version where it reads the object in
// another.
func (l *look) read(ctx context.Context, defs []kube.Definition, states []State) error {
	namespaced, cluster := crd.Resources()
	type place struct {
		res        kube.Resource
		definition int
		namespace  string
	}
	var places []place
	for _, namespace := range l.w.namespaces {
		for i, res := range namespaced {
			places = append(places, place{res, i, namespace})
		}
	}
	if l.w.control {
		for i, res := range cluster {
			places = append(places, place{res, len(namespaced) + i, ""})
		}
	}
	for n := range min(len(places), maxReads) {
		at := (l.place + n) % len(places)
		p := places[at]
		def := defs[p.definition]
		if states[p.definition].Status != Named {
			continue
		}
		var there, refused bool
		var failed error
		for _, v := range def.Served {
			found, err := l.api.Reads(ctx, p.res, v, p.namespace)
			switch {
			case err == nil:
				there = there || found
			case !errors.Is(err, kube.ErrFailed):
				refused = true
			case failed == nil:
				failed = err
			}
		}
		if !there || refused {
			continue
		}
		if l.place = at; failed == nil {
			l.backs = 0
		}
		return failed
	}
	if len(places) > 0 {
		l.place = (l.place + maxReads) % len(places)
	}
	return nil
}

// tell records each status that definitions came to have since the last look.
func (t *term) tell(ctx context.Context, states []State) {
	names, messages := map[Status][]string{}, map[Status]string{}
	for _, s := range states {
		if names[s.Status] = append(names[s.Status], s.Name); messages[s.Status] == "" {
			messages[s.Status] = s.Message
		}
	}
	told := map[string]bool{}
	for _, status := range slices.Sorted(maps.Keys(names)) {
		key := string(status) + " " + strings.Join(names[status], ", ")
		if told[key] = true; t.told[key] || status == Single {
			continue
		}
		level := slog.LevelWarn
		if status == Named || status == Other {
			level = slog.LevelInfo
		}
		attrs := []slog.Attr{slog.String(catalog.KeyReason, string(status)), slog.String(catalog.KeyResourceName, strings.Join(names[status], ", "))}
		if messages[status] != "" {
			attrs = append(attrs, slog.String(catalog.KeyError, messages[status]))
		}
		t.k.o.Logger.LogAttrs(ctx, level, "conversion of the kubernetes definitions", attrs...)
	}
	t.told = told
}

// warn records an error that keeps the leader from looking, once in a row.
func (t *term) warn(ctx context.Context, err error) {
	key := "no look: " + err.Error()
	if !t.told[key] && ctx.Err() == nil {
		t.k.o.Logger.WarnContext(ctx, "the kubernetes definitions are not looked at", slog.String(catalog.KeyError, err.Error()))
	}
	t.told = map[string]bool{key: true}
}

// versionsOf returns the versions between which objects of def convert: those
// it serves and the one it stores.
func versionsOf(def *kube.Definition) []string {
	out := slices.Clone(def.Served)
	if !slices.Contains(out, def.Storage) {
		out = append(out, def.Storage)
	}
	slices.Sort(out)
	return out
}

// bundled returns the apiVersion of a Bundle for a version of a definition.
func bundled(version string) string {
	group, _, _ := strings.Cut(convert.HubAPIVersion, "/")
	return group + "/" + version
}

// owns reports a webhook that this deployment serves, whatever else a
// definition says of it.
func (k *Keeper) owns(w *kube.ConversionWebhook) bool {
	return w.LeadsTo(k.o.Service.Namespace, k.o.Service.Name)
}

// ofDeployment reports a webhook that a deployment of the Helm chart serves.
func ofDeployment(w *kube.ConversionWebhook) bool {
	return w.URL == "" && strings.HasSuffix(w.Service, deployment.WebhookSuffix) && w.Path == Path && w.Port == Port
}

// same reports that two definitions with these webhooks say the same.
func same(a, b *kube.ConversionWebhook) bool {
	return a.URL == b.URL && a.Namespace == b.Namespace && a.Service == b.Service && a.Path == b.Path && a.Port == b.Port &&
		bytes.Equal(a.CABundle, b.CABundle) && slices.Equal(a.ReviewVersions, b.ReviewVersions)
}

// nameOf names a webhook as a State does.
func nameOf(w *kube.ConversionWebhook) string {
	switch {
	case w == nil:
		return ""
	case w.URL != "":
		return w.URL
	default:
		return deployment.Service{Namespace: w.Namespace, Name: w.Service}.String()
	}
}
