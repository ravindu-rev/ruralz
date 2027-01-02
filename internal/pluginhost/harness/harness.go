// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package harness runs a Plugin artifact in process on the Plugin host a
// Node runs (docs/architecture/05-wasm-plugin-system.md "Test harness"):
// the binary is checked against its Plugin.spec, compiled, instantiated
// and configured as an activation does, then each Phase call goes through
// the plugin Filter on an Exchange that holds a request, its response and
// chunk, the guest's per-request state across the request's Phases, and
// the State Store, clock and random source fakes, which inject failures.
// The limits run on the Clock's base: real time in ruralz plugin test, as
// on a Node, and a manually advanced clock in Ruralz's suites. The Plugin
// ABI conformance suite (test/conformance/plugin) and ruralz plugin test
// run Plugins through it.
package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cel"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/pluginhost"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Options configure a Plugin. Binary and Spec's ABI and Phases are
// required.
type Options struct {
	// Binary is the guest binary.
	Binary []byte
	// Spec is the Plugin's spec; its image is the binary's digest under
	// the name harness.test/plugin whatever it holds.
	Spec v1alpha1.PluginSpec
	// Policy names the plugin Policy; "" is "plugin".
	Policy string
	// FilterClass is the Policy's spec.filterClass; "" is custom.
	FilterClass v1alpha1.FilterClass
	// FailureMode is the Policy's spec.failureMode; "" is closed.
	FailureMode v1alpha1.FailureMode
	// Config is the Policy's config as JSON; nil is {}.
	Config json.RawMessage
	// Secrets resolve the config's secretRefs: by reference, the value the
	// Node would resolve.
	Secrets map[v1alpha1.SecretRef][]byte
	// Scope is the attachment's scope; 0 is Route.
	Scope phase.Scope
	// Clock, Random and State are the fakes; nil makes new ones: the clock
	// at 2026-01-01T00:00:00Z moving with clock.Real(), the random stream
	// from 0.
	Clock  *Clock
	Random *Random
	State  *StateStore
	// StateStoreTimeout is the Policy's stateStoreTimeout; 0 is
	// statestore.DefaultTimeout, the Gateway default a Node applies to a
	// Policy that sets none.
	StateStoreTimeout time.Duration
	// Limits are the Node's body limits; zero ones are 10 MiB.
	Limits filter.Limits
}

// Plugin is an activated Plugin: its compiled pool, configured with its
// Policy's config, ready for Phase calls. Close it.
type Plugin struct {
	o      Options
	engine *pluginhost.Engine
	filter filter.Filter
	cel    *cel.Compiler
	logs   *logSink
	// runs is the Run of engine, until cancel.
	runs   goroutine.Group
	cancel context.CancelFunc
}

// imageName names the artifact of every harness Plugin.
const imageName = "harness.test/plugin"

// environment is the Environment of every harness Plugin, the namespace of
// its State Store keys.
const environment = "harness"

// requestTimeout ends a request that a filter of the proxy-wasm ABI holds, as the
// default of a Route's timeout does on a Node. No guest of Plugin ABI v1 can hold one.
const requestTimeout = 15 * time.Second

// ActivationError is an activation that failed. It wraps the activation's
// error, which carries its RZ code.
type ActivationError struct {
	Err error
	// Logs are the log records of the activation, in order: what the guest
	// wrote while it started and configured tells why it failed.
	Logs []Log
}

// Error returns the message of the activation's error.
func (e *ActivationError) Error() string { return e.Err.Error() }

// Unwrap returns the activation's error.
func (e *ActivationError) Unwrap() error { return e.Err }

// Load activates a Plugin as a Node's activation would. One that fails is an
// ActivationError of the activation's RZ code (errcode.CodeOf): RZ-CFG-028
// and RZ-CFG-047 to RZ-CFG-052 for the artifact, RZ-CFG-021 and RZ-CFG-026
// for the config.
func Load(ctx context.Context, o Options) (*Plugin, error) {
	if len(o.Binary) == 0 {
		return nil, errors.New("harness: no binary")
	}
	if o.Policy == "" {
		o.Policy = "plugin"
	}
	if o.FilterClass == "" {
		o.FilterClass = v1alpha1.FilterClass(phase.ClassCustom.String())
	}
	if o.FailureMode == "" {
		o.FailureMode = v1alpha1.FailureModeClosed
	}
	if o.Config == nil {
		o.Config = json.RawMessage(`{}`)
	}
	if o.Scope == 0 {
		o.Scope = phase.ScopeRoute
	}
	if o.Clock == nil {
		o.Clock = NewClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), clock.Real())
	}
	if o.Random == nil {
		o.Random = NewRandom(0)
	}
	if o.StateStoreTimeout == 0 {
		o.StateStoreTimeout = statestore.DefaultTimeout
	}
	if o.State == nil {
		o.State = NewStateStore(o.Clock)
	}
	if o.Limits.MaxRequestBodyBytes == 0 {
		o.Limits.MaxRequestBodyBytes = 10 << 20
	}
	if o.Limits.MaxResponseBodyBytes == 0 {
		o.Limits.MaxResponseBodyBytes = 10 << 20
	}
	if o.Limits.MaxBufferedBytes == 0 {
		o.Limits.MaxBufferedBytes = 64 << 20
	}
	celc, err := cel.New()
	if err != nil {
		return nil, err
	}
	spec := o.Spec
	spec.Image = imageName + "@" + revision.Sum(o.Binary).String()
	var cfg v1alpha1.PluginConfig
	if err := json.Unmarshal(o.Config, &cfg); err != nil {
		return nil, fmt.Errorf("harness: config: %w", err)
	}
	class, mode := o.FilterClass, o.FailureMode
	pol := &v1alpha1.Policy{
		Metadata: v1alpha1.ObjectMeta{Name: o.Policy},
		Spec: v1alpha1.PolicySpec{
			Type: v1alpha1.PolicyTypePlugin, Plugin: "plugin", FilterClass: &class, FailureMode: &mode,
		},
	}
	pl := &v1alpha1.Plugin{Metadata: v1alpha1.ObjectMeta{Name: "plugin"}, Spec: spec}
	b := hub.NewBundle([]*hub.Resource{
		{ID: hub.ID{Kind: v1alpha1.KindPlugin, Name: "plugin"}, Object: pl},
		{ID: hub.ID{Kind: v1alpha1.KindPolicy, Name: o.Policy}, Object: pol, Config: &cfg},
	})
	var phases phase.Set
	for _, v := range spec.Phases {
		if ph, ok := phase.Parse(v); ok {
			phases = phases.Add(ph)
		}
	}
	sec := secrets{}
	for r, v := range o.Secrets {
		sec[secret.RefOf(r)] = slices.Clone(v)
	}
	logs := &logSink{}
	// NewEngine probes wazero's compiler once with a context of its own:
	// the probe serves the Engine, not this Load.
	engine := pluginhost.NewEngine(pluginhost.Options{
		Clock: o.Clock, Logger: slog.New(logs), Rand: o.Random, Source: source(o.Binary),
	})
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	p := &Plugin{o: o, engine: engine, cel: celc, logs: logs, cancel: cancel}
	p.runs.Go(func() { _ = engine.Run(runCtx) })
	f, err := pluginhost.Factory{Engine: engine, Environment: environment, CEL: celc}.Build(ctx, filter.BuildEnv{
		Policy: pol, Config: &cfg, Scope: o.Scope, Phases: phases, Bundle: b,
		Secrets: sec, StateStore: o.State, Enqueuer: o.State, StateStoreTimeout: o.StateStoreTimeout,
		Limits: o.Limits, Clock: o.Clock, Logger: slog.New(logs), Shared: &shared{},
	})
	if err != nil {
		p.Close()
		return nil, &ActivationError{Err: err, Logs: p.Logs()}
	}
	p.filter = f
	return p, nil
}

// SetState sets key, a guest key of the Plugin's Policy, to the integer n
// in its State Store, as earlier increments would have, without an expiry.
func (p *Plugin) SetState(key string, n int64) {
	p.o.State.set(string(keys.AppendPlugin(nil, environment, p.o.Policy, key)), n)
}

// Close closes the Plugin's pool and the host. A panic on a goroutine of the host goes on
// in Close.
func (p *Plugin) Close() {
	if c, ok := p.filter.(filter.Closer); ok {
		_ = c.Close()
	}
	p.cancel()
	p.runs.Wait()
}

// NewRequest starts a request of r: its Phase calls share the guest's
// per-request state until Finish.
func (p *Plugin) NewRequest(r Request) *Exchange { return newExchange(p, r) }

// Logs returns the guest log lines written so far, in order.
func (p *Plugin) Logs() []Log { return p.logs.all() }

// Result is the outcome of one Phase call.
type Result struct {
	// Result is the plugin Filter's answer: its outcome, its response for
	// Respond, and the RZ code of a failure (RZ-PLG-001 to RZ-PLG-011).
	filter.Result
	// Request is the request after the call: its header, path, query and
	// body.
	RequestHeader http.Header
	RequestBody   []byte
	// Response is the response after the call.
	ResponseHeader http.Header
	ResponseBody   []byte
	// Chunk is the chunk a chunk_replace set, empty for an empty one and nil
	// when none did; EndStream reports an END_STREAM.
	Chunk     []byte
	EndStream bool
}

// Call runs Phase ph of the request through the plugin Filter.
func (x *Exchange) Call(ctx context.Context, ph phase.Phase) (Result, error) {
	if x.done {
		return Result{}, errNoRequest
	}
	if x.p.o.Spec.ABI == v1alpha1.PluginABIProxyWasm {
		cctx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		end := x.p.o.Clock.AfterFunc(requestTimeout-x.p.o.Clock.base.Since(x.began), func() { cancel(context.DeadlineExceeded) })
		defer end.Stop()
		ctx = cctx
	}
	x.enter(ph)
	r := x.p.filter.Handle(ctx, ph, x)
	out := Result{
		Result:        r,
		RequestHeader: maps.Clone(x.header), RequestBody: slices.Clone(x.reqMsg.body),
		ResponseHeader: maps.Clone(x.respMsg.header), ResponseBody: slices.Clone(x.respMsg.body),
		Chunk: slices.Clone(x.chunk.replaced), EndStream: x.chunk.ended,
	}
	return out, nil
}

// Finish ends the request, releasing the guest's per-request state as
// the data plane does after onLog.
func (x *Exchange) Finish(ctx context.Context) {
	if x.done {
		return
	}
	x.done = true
	f, ok := x.p.filter.(filter.Finisher)
	if !ok {
		return
	}
	if x.legState != nil {
		x.inLeg = true
		f.Finish(ctx, x)
	}
	x.inLeg = false
	f.Finish(ctx, x)
}

// source is the Plugin source of a harness: its one binary.
type source []byte

// Fetch implements pluginhost.Source.
func (s source) Fetch(context.Context, string, revision.Digest) ([]byte, error) { return s, nil }

// shared is a filter.Shared of one activation.
type shared struct {
	mu sync.Mutex
	m  map[any]any
}

// Get implements filter.Shared.
func (s *shared) Get(key any, build func() (any, error)) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.m[key]; ok {
		return v, nil
	}
	v, err := build()
	if err != nil {
		return nil, err
	}
	if s.m == nil {
		s.m = map[any]any{}
	}
	s.m[key] = v
	return v, nil
}

// Log is one host log record: a guest's log line, which Text holds, or a
// record of the host's own.
type Log struct {
	Level   slog.Level
	Message string
	// Text is a guest line's text, redacted as a Node redacts it; "" for a
	// host record.
	Text string
	// Phase is the Phase of a guest line, "" for one written while it
	// configures.
	Phase string
	// Attrs are the record's attributes, flattened to text.
	Attrs map[string]string
}

// logSink is a slog.Handler keeping every record.
type logSink struct {
	mu   sync.Mutex
	logs []Log
}

func (*logSink) Enabled(context.Context, slog.Level) bool { return true }

func (s *logSink) Handle(_ context.Context, r slog.Record) error {
	l := Log{Level: r.Level, Message: r.Message, Attrs: map[string]string{}}
	r.Attrs(func(a slog.Attr) bool {
		l.Attrs[a.Key] = a.Value.String()
		return true
	})
	l.Text, l.Phase = l.Attrs[catalog.KeyGuestText], l.Attrs[catalog.KeyPhase]
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logs = append(s.logs, l)
	return nil
}

func (s *logSink) WithAttrs([]slog.Attr) slog.Handler { return s }
func (s *logSink) WithGroup(string) slog.Handler      { return s }

func (s *logSink) all() []Log {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.logs)
}
