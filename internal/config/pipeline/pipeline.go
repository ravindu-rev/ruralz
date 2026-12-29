// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"runtime"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/canonical"
	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/config/defaults"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/precedence"
	"github.com/ravindu-rev/ruralz/internal/config/registry"
	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/internal/config/schemaview"
	"github.com/ravindu-rev/ruralz/internal/config/validate"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Errors of this package.
var (
	// ErrOptions marks Options New cannot build a Pipeline from.
	ErrOptions = errors.New("pipeline: invalid options")
	// ErrInput marks a call the pipeline cannot serve with what it was
	// given, such as WriteRendered for a run that kept no rendered
	// resources: a programming error, never a configuration finding.
	ErrInput = errors.New("pipeline: invalid input")
)

// Options configure a Pipeline. Every option is process-wide, so one
// Pipeline serves every load of a process: build it once per CLI
// invocation or Node boot.
type Options struct {
	// Checks are the offline checks of each Policy type: each binary
	// passes internal/filter/builtin/checks.Table(), so internal/config
	// never imports internal/filter (docs/engineering/02-repository-
	// layout-and-conventions.md "Package layers"). Required: a binary
	// that left them out would pass Bundles the others refuse. A type
	// without a check is absent from the map; an empty map has none.
	Checks hub.Checks
	// Engines are the offline sides of authz.opa and authz.cedar: each
	// binary passes internal/filter/builtin/checks.Engines(), so
	// internal/config never imports an engine. Stage I asks them which
	// inline policies read the request body, stage J compiles inline
	// policies and the online stage policy artifacts. Required, as Checks
	// is; an empty map has none, and a Bundle running an engine type
	// without its Engine is a fault.
	Engines hub.Engines
	// ConfigSchemas compiles Plugin configSchemas for stage H: each binary
	// passes internal/filter/builtin/checks.ConfigSchemas(). Required, as
	// Checks is.
	ConfigSchemas hub.ConfigSchemas
	// PolicyArtifacts fetches policy artifacts for the online stage; nil
	// fails every Policy naming a bundle there with RZ-CFG-054.
	PolicyArtifacts hub.PolicyArtifacts
	// PluginArtifacts fetches Plugin artifacts for the online stage, and
	// Plugins checks them as a Node activates them (pluginhost.Checker);
	// without both the stage fails every Plugin with RZ-CFG-028.
	PluginArtifacts hub.PluginArtifacts
	Plugins         hub.PluginChecker
	// Pinned are the hooks that read the content a Bundle pins by digest:
	// each binary passes internal/filter/builtin/checks.Pinned(), so
	// internal/config imports no parser. The content of a field without a
	// hook is read and verified, no more.
	Pinned hub.PinnedHooks
	// PinnedImages fetches pinned images for the online stage; nil fails
	// each there with RZ-CFG-063.
	PinnedImages hub.PinnedImages
	// CEL is the CEL compiler (internal/cel in every binary): stage I asks
	// it which authz.cel rules read the request body and which transforms
	// read the body they act on, and stage J compiles every expression with
	// it. Required.
	CEL expr.Compiler
	// GRPCMethods reads the descriptors that Upstream.spec.grpc.descriptors
	// pins, for stage I's RZ-CFG-064 on a match.grpc Route
	// (precedence.Options.Methods). Without it, as for a pin whose content
	// it does not know, stage I reports only Upstreams without descriptors
	// and leaves the others to the online stage.
	GRPCMethods precedence.MethodOracle
	// Serving is what the build serves (internal/milestone), which decides
	// the apiVersions, the Policy types and the features of a Pipeline that
	// is given no Converters or no Registry; nil means milestone.Current().
	Serving *milestone.Serving
	// WarnUnserved adds to each run of a source Bundle an RZ-CFG-040 warning
	// for each use of what the build does not serve (Unserved): only the
	// commands of ruralz set it. Canonical content comes from a Node or from
	// Ruralz Control, perhaps of another release, and gets none.
	WarnUnserved bool
	// Schemas indexes the rendered schema of every served apiVersion; nil
	// indexes those that api/schema embeds of the apiVersions Converters
	// serves.
	Schemas *schemaidx.Set
	// Views compiles the same schemas for stage F; nil compiles the
	// embedded views of Schemas.
	Views *schemaview.Set
	// Converters is the conversion registry; nil means convert.DefaultFor
	// of Serving.
	Converters *convert.Registry
	// Registry is the Policy type registry; nil means registry.NewFor of
	// Serving.
	Registry *registry.Registry
	// Limits bound each run: the loader's source, file, resource, nesting,
	// node and ignore-pattern limits, and the diagnostics cap of every
	// stage (loader.Limits). A zero field takes its default.
	Limits loader.Limits
	// Workers is the most goroutines a run uses at once in each stage;
	// zero means max(1, GOMAXPROCS/2), as a Node's activation runs, and the
	// CLI passes GOMAXPROCS. Results never depend on it.
	Workers int
	// Now is the clock of the workers' yield timers: the binaries pass
	// clock.Real().Now, tests a fake. Nil never yields.
	Now func() time.Time
	// YieldAfter is the work a worker does before it yields the
	// processor; zero means loader.DefaultYieldAfter (100 µs).
	YieldAfter time.Duration
}

// Pipeline is the configuration pipeline facade: stages A to M of
// docs/architecture/02-configuration-model.md (Figure 3) over the stage
// packages, and the online stage. It is safe for concurrent use, and no run
// changes what another one finds: all that a run leaves behind is what the
// hooks made of the content that its Bundle pins, while that Bundle is in use
// (hub.PinnedValues).
type Pipeline struct {
	// maxRequest is the default of the Gateway's limits.maxRequestBodyBytes.
	maxRequest int64
	schemas    *schemaidx.Set
	views      *schemaview.Set
	hub        *schemaidx.Index
	reg        *registry.Registry
	conv       *convert.Registry
	cel        expr.Compiler
	engines    hub.Engines
	artifacts  hub.PolicyArtifacts
	pluginArts hub.PluginArtifacts
	plugins    hub.PluginChecker
	// pinnedHooks and pinnedImages are Options.Pinned and PinnedImages, and
	// pinnedValues finds what the hooks made of content that a Bundle of an
	// earlier run still pins.
	pinnedHooks  hub.PinnedHooks
	pinnedImages hub.PinnedImages
	pinnedValues hub.PinnedValues
	body         phaseOracle
	loader       *loader.Loader
	defaults     *defaults.Stage
	validator    *validate.Validator
	resolver     *precedence.Resolver
	encoder      *canonical.Encoder
	decoder      *canonical.Decoder
	limits       loader.Limits
	workers      int
	now          func() time.Time
	yieldAfter   time.Duration
	// warnsUnserved is Options.WarnUnserved.
	warnsUnserved bool
}

// New returns a Pipeline. It compiles the embedded schemas when o leaves
// them nil, which takes a while, and builds every stage once. It fails
// with an error wrapping ErrOptions for a missing CEL compiler, Checks,
// Engines or ConfigSchemas,
// a nil check, a negative limit, worker count or yield time, and options
// the stages refuse together.
func New(o Options) (*Pipeline, error) {
	switch {
	case o.CEL == nil:
		return nil, fmt.Errorf("%w: CEL is required: every binary passes its CEL compiler", ErrOptions)
	case o.Checks == nil:
		return nil, fmt.Errorf("%w: Checks is required: every binary passes checks.Table()", ErrOptions)
	case o.Engines == nil:
		return nil, fmt.Errorf("%w: Engines is required: every binary passes checks.Engines()", ErrOptions)
	case o.ConfigSchemas == nil:
		return nil, fmt.Errorf("%w: ConfigSchemas is required: every binary passes checks.ConfigSchemas()", ErrOptions)
	case o.Workers < 0 || o.YieldAfter < 0:
		return nil, fmt.Errorf("%w: Workers %d and YieldAfter %v must not be negative", ErrOptions, o.Workers, o.YieldAfter)
	}
	p := &Pipeline{
		schemas: o.Schemas, views: o.Views, reg: o.Registry, conv: o.Converters, cel: o.CEL,
		engines: o.Engines, artifacts: o.PolicyArtifacts, pluginArts: o.PluginArtifacts, plugins: o.Plugins,
		pinnedHooks: o.Pinned, pinnedImages: o.PinnedImages,
		body:    phaseOracle{cel: o.CEL, engines: o.Engines},
		workers: o.Workers, now: o.Now, yieldAfter: cmp.Or(o.YieldAfter, loader.DefaultYieldAfter),
		warnsUnserved: o.WarnUnserved,
	}
	if p.workers == 0 {
		p.workers = max(1, runtime.GOMAXPROCS(0)/2)
	}
	serving := milestone.Current()
	if o.Serving != nil {
		serving = *o.Serving
	}
	if p.reg == nil {
		p.reg = registry.NewFor(serving)
	}
	if p.conv == nil {
		p.conv = convert.DefaultFor(serving)
	}
	conv := p.conv
	var err error
	if p.schemas == nil {
		if p.schemas, err = schemaidx.EmbeddedOf(conv.Served()...); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrOptions, err)
		}
	}
	if p.views == nil {
		if p.views, err = schemaview.Embedded(p.schemas); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrOptions, err)
		}
	}
	if p.loader, err = loader.New(loader.Options{
		Schemas: p.schemas, Views: p.views, Converters: conv, Limits: o.Limits,
		Workers: p.workers, Now: o.Now, YieldAfter: p.yieldAfter,
	}); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrOptions, err)
	}
	p.limits = p.loader.Limits()
	maxDiags := p.limits.MaxDiagnostics
	if p.defaults, err = defaults.New(defaults.Options{
		Schemas: p.schemas, Registry: p.reg, Converters: conv, MaxDiagnostics: maxDiags, Now: o.Now, YieldAfter: p.yieldAfter,
	}); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrOptions, err)
	}
	p.hub = p.defaults.HubIndex()
	if p.maxRequest, err = validate.GatewayDefault(p.hub, "limits", "maxRequestBodyBytes"); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrOptions, err)
	}
	if p.validator, err = validate.New(validate.Options{
		Schemas: p.schemas, Registry: p.reg, Checks: o.Checks, ConfigSchemas: o.ConfigSchemas, CEL: o.CEL,
		MaxDiagnostics: maxDiags, MaxContentBytes: p.limits.MaxSourceBytes, Now: o.Now, YieldAfter: p.yieldAfter,
	}); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrOptions, err)
	}
	if p.resolver, err = precedence.New(p.reg, precedence.Options{
		Body: p.body, Refs: o.CEL, Methods: o.GRPCMethods, MaxDiagnostics: maxDiags, Now: o.Now, YieldAfter: p.yieldAfter,
	}); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrOptions, err)
	}
	p.encoder = canonical.NewEncoder(p.hub)
	p.decoder = canonical.NewDecoder(p.hub, canonical.DecoderOptions{
		Workers: p.workers, MaxDiagnostics: maxDiags, MaxResources: p.limits.MaxResources, Now: o.Now, YieldAfter: p.yieldAfter,
	})
	return p, nil
}

// Limits returns the limits each run applies, defaults filled in.
func (p *Pipeline) Limits() loader.Limits { return p.limits }

// Workers returns the most goroutines a stage of a run uses.
func (p *Pipeline) Workers() int { return p.workers }

// Schemas returns the rendered schema index of every served apiVersion,
// which the rendered Bundle's secret check reads (render.Options.Schemas).
func (p *Pipeline) Schemas() *schemaidx.Set { return p.schemas }

// HubIndex returns the schema index of the hub representation, which the
// diff engine reads (diff.New).
func (p *Pipeline) HubIndex() *schemaidx.Index { return p.hub }

// CEL returns the CEL compiler the stages share, which ruralz bundle audit
// asks for the residency terms of a candidate (expr.Compiler.Residency) and
// for the text of a client in a body (expr.Compiler.ClientText).
func (p *Pipeline) CEL() expr.Compiler { return p.cel }

// Registry returns the Policy type registry the stages share.
func (p *Pipeline) Registry() *registry.Registry { return p.reg }

// Converters returns the conversion registry the stages share, which
// ruralz bundle render --api-version converts source files with
// (render.Convert).
func (p *Pipeline) Converters() *convert.Registry { return p.conv }

// Parse runs stages A to C on a Bundle under the run's limits: its files
// and base union, which ruralz bundle render --api-version reads file by
// file (loader.Bundle.ParseFile) to convert. The error is loader.ErrSource
// for a source that cannot be read, or ctx's.
func (p *Pipeline) Parse(ctx context.Context, src loader.Source) (*loader.Bundle, error) {
	return p.loader.Parse(ctx, src)
}

// ReadEnvironments reads and checks an --environments file under the
// run's limits (loader.Loader.ReadEnvironments): the CLI reads its
// Environments in file order (loader.Environments.FileOrder) to run each,
// and refuses a file that declares none. The error is loader.ErrSource for
// a file that cannot be read, or ctx's.
func (p *Pipeline) ReadEnvironments(ctx context.Context, src loader.Source) (*loader.Environments, error) {
	return p.loader.ReadEnvironments(ctx, src)
}

// ReadDefinitions reads the Environments and Clusters of a directory's
// configuration files, such as the control/ of a Git source, with the rules
// of an environments file (loader.Loader.ReadDefinitions). Like
// Request.Levels, levels names the apiVersions they may be in; nil is every
// served one.
func (p *Pipeline) ReadDefinitions(ctx context.Context, src loader.Source, levels map[string]int) (*loader.Definitions, error) {
	return p.loader.At(levels).ReadDefinitions(ctx, src)
}

// Resolver returns stage I, whose Rows give the effective Filter Chain
// table of render --effective from the chains of a run.
func (p *Pipeline) Resolver() *precedence.Resolver { return p.resolver }

// Decoder returns the ruralz.canonical.v1 decoder of the hub schema,
// under the run's limits, for callers that read a /config/dump document
// themselves (canonical.Decoder.ReadDump) before FromResources.
func (p *Pipeline) Decoder() *canonical.Decoder { return p.decoder }

// PolicySite returns the site of the field at place and path (key-aware,
// under the resource, as hub.CELUse.Path) of the Policy r (a Policy
// hub.Resource) attached at scope, where it runs in phases
// (hub.Entry.Phases), exactly as stage J compiles it: the snapshot
// compiler passes the same sites to expr.Builder.Compile, through
// filter.BuildEnv.Site. For Policy.spec.when the site holds the first
// Phase there, which declares response when it is a response Phase, and
// whether the Policy gates the request body there, which lets the
// condition read request.body (configuration model, "Variables"). One
// Filter serves every Route its Policy runs on, so a site declares ai
// where any Route may: stage J compiled the field for each of them and
// refused one that reads ai where the Route has none. For a
// transform set[] valueExpression it holds the result the entry's target
// takes (expr.TransformValueResult); a nil path names no entry and keeps
// the place's result, which a transform Filter narrows itself by the
// entry it compiles. r must hold a *v1alpha1.Policy; for anything else the
// site is the bare place.
func (p *Pipeline) PolicySite(r *hub.Resource, place expr.PlaceID, path diag.Path, scope phase.Scope, phases phase.Set) expr.Site {
	pol, ok := hub.Object[v1alpha1.Policy](r)
	if !ok || pol == nil {
		return expr.Site{Place: place}
	}
	s := sites{cel: p.cel, reg: p.reg}
	return s.policySite(r, pol, place, path, scope, phases)
}
