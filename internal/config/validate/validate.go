// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/registry"
	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
)

// RZ codes stage H raises; every one is registered in internal/errcode and
// defined in docs/architecture/02-configuration-model.md. RZ-CFG-035 and
// RZ-CFG-036 come from internal/identity, and RZ-CFG-037 also from the
// injected Policy checks, under the same codes.
const (
	// CodeLimit is RZ-CFG-001: input schemas of ai.mcp tools that pass the
	// size the canonical form may have.
	CodeLimit = "RZ-CFG-001"
	// CodeSchema is RZ-CFG-005: a value the schema admits that a semantic
	// rule refuses, as a Node would refuse or ignore it at activation.
	CodeSchema = "RZ-CFG-005"
	// CodeReference is RZ-CFG-009: a missing or wrong-kind reference
	// target.
	CodeReference = "RZ-CFG-009"
	// CodePlugin is RZ-CFG-021: a Plugin image without an @sha256 digest,
	// a configSchema the host cannot honor or no Node compiles, or a
	// plugin Policy config its Plugin's configSchema refuses.
	CodePlugin = "RZ-CFG-021"
	// CodeScope is RZ-CFG-020: an mqtt.authentication of a type that signs
	// no connection in.
	CodeScope = registry.CodeScope
	// CodeDuplicateMatch is RZ-CFG-023: two Routes with identical match
	// criteria on a common listener.
	CodeDuplicateMatch = "RZ-CFG-023"
	// CodeSteps is RZ-CFG-031: more composition steps than
	// limits.maxCompositionSteps.
	CodeSteps = "RZ-CFG-031"
	// CodeStepBodies is RZ-CFG-032: step maxBodyBytes values that exceed
	// limits.maxResponseBodyBytes or leave no default share.
	CodeStepBodies = "RZ-CFG-032"
	// CodeOutputCap is RZ-CFG-034: an AIModel without limits.maxOutputTokens
	// that an ai Upstream with ai.surface openai serves with a candidate of
	// dialect anthropic. Stage K raises it for one that a Token Budget reaches.
	CodeOutputCap = "RZ-CFG-034"
	// CodeCleartext is RZ-CFG-037: messaging.credentials that would reach a
	// broker in cleartext over a network. The injected Policy checks raise it
	// for a URL that is not https.
	CodeCleartext = "RZ-CFG-037"
	// CodeDestination is RZ-CFG-041: one secretRef used with two
	// destinations (secret-to-destination binding).
	CodeDestination = "RZ-CFG-041"
	// CodeDialects is RZ-CFG-055: an AIModel with candidates of more than
	// one dialect behind an Upstream with ai.surface native.
	CodeDialects = "RZ-CFG-055"
	// CodeCurrency is RZ-CFG-056: an AIModel with strategy cost whose
	// priced candidates use more than one currency.
	CodeCurrency = "RZ-CFG-056"
	// CodeCredentialHeader is RZ-CFG-057: a Policy of an ai Upstream that
	// authenticates to it or names a credential header.
	CodeCredentialHeader = "RZ-CFG-057" //nolint:gosec // G101: a code, not a credential.
	// CodeProviderURL is RZ-CFG-058: an AIProvider baseUrl that is not an
	// https URL, or that holds user information, a query or a fragment.
	CodeProviderURL = "RZ-CFG-058"
	// CodeRegion is RZ-CFG-059: an AIProvider without a region, or with one
	// outside the allowedRegions of an AIModel whose data it processes.
	CodeRegion = "RZ-CFG-059"
	// CodeToolRoute is RZ-CFG-060: an ai.mcp tool whose Route a request
	// cannot match on headers alone, or that cannot serve a tool.
	CodeToolRoute = "RZ-CFG-060"
	// CodeTranscoding is RZ-CFG-061: a Route that transcodes between HTTP and
	// gRPC to an Upstream whose descriptors are missing or serve it nothing. The
	// hook that reads them reports a set that is none under the same code.
	CodeTranscoding = descriptor.CodeUnusable
	// CodeSupergraph is RZ-CFG-062: a graphql.supergraph that is missing
	// or whose subgraphs are not mapped to graphql Upstreams.
	CodeSupergraph = "RZ-CFG-062"
)

// DefaultMaxDiagnostics is the cap of one run when Options.MaxDiagnostics
// is zero: the loader's Limits.MaxDiagnostics default (10,000 per run), as
// in stages G and I.
const DefaultMaxDiagnostics = 10_000

// DefaultMaxContentBytes is the size of the canonical form when
// Options.MaxContentBytes is zero: the loader's Limits.MaxSourceBytes default.
const DefaultMaxContentBytes int64 = 64 << 20

// ErrOptions marks every error New returns.
var ErrOptions = errors.New("validate: invalid options")

// errGoexit is the value of the unitPanic of a worker that ended while it
// validated a resource without returning and without a panic to recover:
// something it called, such as an injected Policy check, ran
// runtime.Goexit.
var errGoexit = errors.New("validate: runtime.Goexit ended the worker while stage H validated the resource")

// Options configure a Validator. Every option is process-wide, so one
// Validator serves every load of a process.
type Options struct {
	// Schemas indexes the rendered schema of every served apiVersion; it
	// must serve convert.HubAPIVersion, whose index drives the reference
	// and secret walk and gives the Gateway defaults.
	Schemas *schemaidx.Set
	// Registry is the Policy type registry (registry.New); it checks
	// spec.filterClass.
	Registry *registry.Registry
	// Checks are the offline Policy checks: each binary passes
	// internal/filter/builtin/checks.Table(), so internal/config never
	// imports internal/filter. A type without a check is absent. Run calls
	// a check on every Policy of its type whose config is decoded, and the
	// checks of auth.upstream-sigv4 and auth.upstream-oauth2 on every
	// AIProvider, and every Upstream of protocol kafka, with credentials of that
	// kind too, from up to workers goroutines at once, so a check must be safe
	// for concurrent use. New copies the map.
	Checks hub.Checks
	// ConfigSchemas compiles Plugin configSchemas, and the body schemas that
	// inputSchemaFrom of an ai.mcp tool merges: each binary passes
	// internal/filter/builtin/checks.ConfigSchemas(). Nil leaves the JSON
	// Schema of every configSchema unchecked, its markers and rules still
	// read, and whether a body schema takes the captures of a path.
	ConfigSchemas hub.ConfigSchemas
	// CEL reads what the expressions of a fixed GraphQL operation take from a
	// request, for the ai.mcp tools of its Route: the pipeline passes its own. Nil
	// leaves unchecked whether the Route serves a tool, and its inputSchemaFrom
	// without a schema.
	CEL expr.Compiler
	// MaxDiagnostics is the cap of the run: the pipeline passes its
	// Limits.MaxDiagnostics, or what earlier stages left of it. Run
	// returns at most MaxDiagnostics+1 diagnostics, so a diag.Collector of
	// the same cap sees that it was reached and appends its one
	// RZ-CFG-001. Zero means DefaultMaxDiagnostics; a negative value is an
	// error.
	MaxDiagnostics int
	// MaxContentBytes is the most bytes the canonical form may hold, which
	// bounds the input schemas that inputSchemaFrom of ai.mcp tools adds to it:
	// the pipeline passes its Limits.MaxSourceBytes. Zero means
	// DefaultMaxContentBytes; a negative value is an error.
	MaxContentBytes int64
	// Now is the clock of the yield timer: the pipeline passes
	// clock.Real().Now, tests a fake. Workers call it concurrently. Nil
	// never yields.
	Now func() time.Time
	// YieldAfter is the work a worker does before it yields; zero means
	// DefaultYieldAfter, and a negative value is an error.
	YieldAfter time.Duration
}

// schemaDefaults are the Gateway defaults stage H applies when the
// Gateway, or the object holding the field, is absent: stage G
// materializes defaults only inside objects that are present.
type schemaDefaults struct {
	adminPort   int64
	maxSteps    int64
	maxResponse int64
	maxBuffered int64
	maxChunk    int64
}

// Validator runs stage H. It is immutable after New and safe for
// concurrent use; each call takes the load's own tree.FileTable.
type Validator struct {
	hub            *schemaidx.Index
	reg            *registry.Registry
	checks         hub.Checks
	schemas        hub.ConfigSchemas
	cel            expr.Compiler
	maxDiagnostics int
	maxContent     int64
	now            func() time.Time
	yieldAfter     time.Duration
	defaults       schemaDefaults
	// stopped is a test hook, nil otherwise: Run calls it with the index
	// of the first resource whose panic it recorded.
	stopped func(index int)
}

// New returns a Validator, or an error wrapping ErrOptions when a required
// option is missing, a limit is negative, a check is nil, or the hub
// schema lacks a Gateway default stage H applies.
func New(o Options) (*Validator, error) {
	if o.Schemas == nil || o.Registry == nil {
		return nil, fmt.Errorf("%w: Schemas and Registry are required", ErrOptions)
	}
	if o.MaxDiagnostics < 0 || o.MaxContentBytes < 0 || o.YieldAfter < 0 {
		return nil, fmt.Errorf("%w: MaxDiagnostics %d, MaxContentBytes %d and YieldAfter %v must not be negative",
			ErrOptions, o.MaxDiagnostics, o.MaxContentBytes, o.YieldAfter)
	}
	idx, ok := o.Schemas.Index(convert.HubAPIVersion)
	if !ok {
		return nil, fmt.Errorf("%w: no schema for the hub apiVersion %s", ErrOptions, convert.HubAPIVersion)
	}
	for t, c := range o.Checks {
		if c == nil {
			return nil, fmt.Errorf("%w: the check of Policy type %q is nil", ErrOptions, t)
		}
	}
	d, err := gatewayDefaults(idx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrOptions, err)
	}
	return &Validator{
		hub: idx, reg: o.Registry, checks: maps.Clone(o.Checks), schemas: o.ConfigSchemas, cel: o.CEL,
		maxDiagnostics: cmp.Or(o.MaxDiagnostics, DefaultMaxDiagnostics),
		maxContent:     cmp.Or(o.MaxContentBytes, DefaultMaxContentBytes),
		now:            o.Now, yieldAfter: cmp.Or(o.YieldAfter, DefaultYieldAfter),
		defaults: d,
	}, nil
}

// Result is what stage H hands to the later stages besides diagnostics.
type Result struct {
	// Secrets lists every secretRef use of the Bundle (hub.Validated.Secrets)
	// in canonical resource order, each resource's in document order, with
	// the kind of value it holds and its destination.
	Secrets []hub.SecretUse
	// AcceptedConfigs names the plugin Policies whose config the JSON
	// Schema of their Plugin's configSchema accepts, the configSchema read
	// and compiled: the configs whose x-ruralz-validations stage J
	// decides.
	AcceptedConfigs map[string]bool
	// ToolSchemas holds the input schema of each ai.mcp tool with
	// inputSchemaFrom, in canonical order of the Policies and each one's in
	// document order, but for a tool with a finding.
	ToolSchemas []ToolSchema
}

// Run is stage H on b, the Bundle stage G built: the per-resource rules
// with at most workers goroutines (fewer than 1 means 1), created and
// joined within the call, then the cross-resource rules (credentials,
// match criteria, secret destinations). files is the tree.FileTable of
// the load that built b; nil reports positions in a resource's own file
// with hub.Resource.Source.File and others at the resource start.
//
// Every resource is checked and every rule runs, so one run reports every
// error. The diagnostics are the first MaxDiagnostics+1 of all findings in
// diag.List.Sort order, ties in report order (resource order, then the
// cross-resource passes), so the result is the same for every worker
// count. The error is non-nil only when ctx ends; then the result is
// empty. A panic, or a runtime.Goexit, in a check stops the dispatch of
// further resources; Run waits for the started ones and raises the first
// again in the calling goroutine, as an error value that wraps the panic
// value when it is an error and holds the worker's stack, so no goroutine
// outlives the call.
func (v *Validator) Run(ctx context.Context, b *hub.Bundle, files *tree.FileTable, workers int) (Result, diag.List, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, nil, err
	}
	if b == nil {
		return Result{}, nil, nil
	}
	main := v.newWork()
	ix := v.index(ctx, b, files, main)
	rs := ix.resources
	keep := newKeeper(v.maxDiagnostics + 1)
	outs := make([]output, len(rs))
	var st runState
	var next atomic.Int64
	var wg goroutine.Group
	for range max(1, min(workers, len(rs))) {
		wg.Go(func() {
			w := v.newWork()
			for {
				if ctx.Err() != nil || st.stop.Load() {
					return
				}
				i := int(next.Add(1) - 1)
				if i >= len(rs) {
					return
				}
				if !v.runOne(ctx, ix, i, files, w, keep, outs, &st) {
					return
				}
				w.check()
			}
		})
	}
	wg.Wait()
	if st.panicked != nil {
		panic(st.panicked)
	}
	if err := ctx.Err(); err != nil {
		return Result{}, nil, err
	}
	var all []hub.SecretUse
	var schemas []ToolSchema
	for _, o := range outs {
		all, schemas = append(all, o.secrets...), append(schemas, o.schemas...)
	}
	l := locator{files: files}
	accepted := map[string]bool{}
	// The cross-resource passes report after every resource, each as one
	// more work unit.
	passUnit := uint64(len(rs))
	for _, pass := range []func(*sink){
		func(out *sink) { v.checkCredentials(b, l, main, out) },
		func(out *sink) { v.checkMatches(ix, l, main, out) },
		func(out *sink) { checkSecrets(all, main, out) },
		func(out *sink) { checkPluginPools(ix, l, out) },
		func(out *sink) { v.checkPluginConfigs(ix, l, out, accepted) },
	} {
		if err := ctx.Err(); err != nil {
			return Result{}, nil, err
		}
		pass(&sink{k: keep, unit: passUnit})
		passUnit++
	}
	return Result{Secrets: all, AcceptedConfigs: accepted, ToolSchemas: schemas}, keep.list(), nil
}

// output is what the validation of one resource gives the later stages.
type output struct {
	secrets []hub.SecretUse
	schemas []ToolSchema
}

// runState is what the workers of one Run share about a stop: the stop
// flag, which ends the dispatch, and the first worker failure recorded.
type runState struct {
	stop     atomic.Bool
	mu       sync.Mutex
	panicked *unitPanic
}

// runOne validates resource i of ix on worker w and records in outs what it
// gives the later stages; it returns false, after recording the stop in st,
// when the resource panicked. A runtime.Goexit never returns here: the
// deferred function records the stop, and the worker's goroutine then ends.
func (v *Validator) runOne(ctx context.Context, ix *bundleIndex, i int, files *tree.FileTable, w *work, keep *keeper, outs []output, st *runState) (ok bool) {
	done := false
	defer func() {
		if done {
			return
		}
		p := &unitPanic{value: recover(), index: i, stack: debug.Stack()}
		if p.value == nil {
			p.value, p.goexit = errGoexit, true
		}
		v.halt(st, p)
	}()
	r := ix.resources[i]
	if r != nil && inBundle(r.Kind) {
		l := locator{files: files}
		out := sink{k: keep, unit: uint64(i)} //nolint:gosec // G115: i is a resource index, never negative.
		u := &unit{v: v, ix: ix, l: l, w: w, r: r, idx: i, f: l.newFinder(r, w), out: out}
		u.validate(ctx)
		outs[i] = output{secrets: u.secrets, schemas: u.schemas}
	}
	done = true
	return true
}

// halt stops the dispatch of a Run and records p when it is the first
// failure; the test hook stopped sees the first one's index.
func (v *Validator) halt(st *runState, p *unitPanic) {
	st.stop.Store(true)
	st.mu.Lock()
	first := st.panicked == nil
	if first {
		st.panicked = p
	}
	st.mu.Unlock()
	if first && v.stopped != nil {
		v.stopped(p.index)
	}
}

// unitPanic is a panic raised, or a runtime.Goexit called (value
// errGoexit), while Run validated one resource, carried to the goroutine
// that called Run. It is an error that wraps the panic value when that
// value is an error, so errors.Is and errors.As reach it, and its text
// holds the value and the worker's stack.
type unitPanic struct {
	// value is what was passed to panic, or errGoexit.
	value any
	// index is the resource's index in canonical order.
	index int
	// stack is the worker's stack at the panic or the Goexit.
	stack []byte
	// goexit reports a runtime.Goexit.
	goexit bool
}

// Error returns the panic value, the resource index and the stack.
func (p *unitPanic) Error() string {
	what := "panicked"
	if p.goexit {
		what = "stopped"
	}
	return fmt.Sprintf("validate: stage H %s on resource %d: %v\n\n%s", what, p.index, p.value, p.stack)
}

// Unwrap returns the panic value when it is an error, else nil.
func (p *unitPanic) Unwrap() error {
	err, _ := p.value.(error)
	return err
}

// Fault returns the panic value and the worker's stack (goroutine.Recovered).
func (p *unitPanic) Fault() (value any, stack []byte) { return p.value, p.stack }
