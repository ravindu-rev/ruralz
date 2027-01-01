// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package registry is the Policy type registry of foundation pack section
// 10 (docs/_meta/foundation-pack.md) and the Configuration model's Policy
// section: for every ruralz/v1alpha1 Policy type, its Filter class, the
// Phases it can run in at client and Upstream scope, the scopes it may be
// attached at, its slot, its failureMode default and whether open is
// allowed, whether this release serves it, and the typed config its
// spec.config decodes into.
//
// One package serves every stage that needs the table: stage G
// (internal/config/defaults and internal/config/convert) materializes
// Defaults and decodes spec.config into NewConfig; stage H
// (internal/config/validate) checks an authored filterClass with
// CheckFilterClass (RZ-CFG-005); the serve check (pipeline.Pipeline.Unserved)
// reports unserved types with CheckServed and every other unserved feature
// with CheckFeatures (RZ-CFG-040); stage I (internal/config/precedence) reads
// EffectiveSlot, EffectiveClass, Phases (RZ-CFG-020) and CheckFailureMode
// (RZ-CFG-029).
//
// The serve check reads the served-feature table, planned_gen.go, which
// schemagen generates from the +ruralz:planned markers of
// pkg/config/v1alpha1: the kinds, fields and enum values the release does
// not serve (docs/engineering/02-repository-layout-and-conventions.md
// "Markers"). internal/milestone decides for the table and for the Policy
// types alike what a build serves; New asks it for this build, NewFor for
// any other, such as the preview build in tests.
//
// The package holds data and pure functions only: it never imports the
// hub, the CEL module or a Filter, so every binary links it. Phase
// selection for authz.cel asks a BodyOracle the caller passes, which the
// CEL compiler (expr.Compiler) implements; without one it fails with
// ErrNoBodyOracle. GatesRequest and GatesResponse tell stage I, stage J
// and the snapshot compiler alike which attachments read a body whole and
// which run while it streams on, asking CELRefs, which the CEL compiler
// also implements, whether a CEL field of a transform reads the body.
//
// A Registry is immutable after New and safe for concurrent use; build
// one per process and pass it explicitly.
package registry

import (
	"errors"
	"fmt"
	"reflect"

	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// RZ codes this package puts on diagnostics and errors. The stage that
// raises each one is fixed: stage G or H for CodeFilterClass, stage I
// for CodeScope and CodeFailureMode, and the serve check for CodeUnserved,
// which ruralzd runs after stage M and ruralz, for warnings, after stage G.
const (
	// CodeFilterClass is RZ-CFG-005 for an authored filterClass the
	// registry rejects: on a type other than plugin, a value that differs
	// from the registry class; on plugin, a value that is not one of the
	// nine Filter classes.
	CodeFilterClass = "RZ-CFG-005"
	// CodeScope is RZ-CFG-020: a Policy type, or a Plugin's Phases, not
	// allowed at the attaching scope.
	CodeScope = "RZ-CFG-020"
	// CodeFailureMode is RZ-CFG-029: failureMode open on a closed-only
	// type.
	CodeFailureMode = "RZ-CFG-029"
	// CodeUnserved is RZ-CFG-040: a kind, a field, an enum value or a
	// Policy type this release does not serve.
	CodeUnserved = "RZ-CFG-040"
)

// SlotName is the Entry.Slot of types whose slot is the Policy's own
// metadata.name (foundation pack section 10 slot "name"): such Policies
// stack unless an author sets spec.slot.
const SlotName = ""

// ErrUnknownType reports a spec.type the registry does not list. The
// rendered schema's PolicyType enum rejects such a value at stage F
// (RZ-CFG-005), so later stages meet it only through a programming error.
var ErrUnknownType = errors.New("unknown Policy type")

// ErrNoBodyOracle reports Phase selection for an authz.cel Policy with a
// rule but no BodyOracle, or for an authz.opa or authz.cedar Policy with
// inline policies but no EngineBody. Without the oracle the registry
// cannot tell an onRequestBody Policy from an onRequestHeaders one, and a
// silent onRequestHeaders fallback would run a body rule before the body
// exists and hide its body read from the cache guardrail (RZ-CFG-038).
// Every binary links the CEL compiler and the engine checks, so this is a
// programming error.
var ErrNoBodyOracle = errors.New("authz Phase selection needs a BodyOracle")

// selector names how a type's Phases at one attachment follow from its
// config (Phase selection).
type selector uint8

const (
	// selFixed runs every declared Phase of the scope.
	selFixed selector = iota
	// selAuthzCEL runs onRequestBody when config.rule references
	// request.body, else onRequestHeaders.
	selAuthzCEL
	// selAuthzEngine runs onRequestBody when an authz.opa or authz.cedar
	// Policy reads the request body, else onRequestHeaders: a bundle
	// declares it with readsBody, inline policies are analyzed
	// (EngineBody).
	selAuthzEngine
	// selHeaders runs the request-op Phase iff request ops exist and the
	// response-op Phase iff response ops exist.
	selHeaders
	// selTransform runs the scope's Phase iff config sets body or any list
	// entry.
	selTransform
	// selPlugin runs the Plugin's spec.phases (foundation pack section 10).
	selPlugin
)

// Entry is one row of the registry. It is a value; changing a copy never
// changes the Registry.
type Entry struct {
	// Type is the exact spec.type string, such as "auth.api-key".
	Type v1alpha1.PolicyType
	// Class is the registry Filter class. For plugin it is the default
	// class, custom; the Policy's spec.filterClass chooses (ClassFromSpec).
	Class phase.Class
	// ClassFromSpec is true for plugin only: spec.filterClass chooses the
	// class. Every other type may only restate Class (RZ-CFG-005).
	ClassFromSpec bool
	// Phases are the client-leg Phases the type can run in at Gateway or
	// Route scope (foundation pack section 10 "Phases"). Phase selection
	// narrows them by config for authz.cel, headers and transform.*. Empty
	// for types without Gateway or Route scope and for plugin.
	Phases phase.Set
	// UpstreamPhases are the upstream-leg Phases the type can run in at
	// Upstream scope ("at U" in foundation pack section 10). Empty for
	// types without Upstream scope and for plugin.
	UpstreamPhases phase.Set
	// PhasesFromPlugin is true for plugin only: its Phases are the
	// Plugin's spec.phases, and its scopes those matching them.
	PhasesFromPlugin bool
	// Scopes are the scopes the type may be attached at. For plugin all
	// three; its Plugin's Phases decide (Phases, RZ-CFG-020).
	Scopes phase.ScopeSet
	// Slot is the registry slot, or SlotName for the Policy's own name.
	Slot string
	// DefaultFailureMode is materialized on a Policy without failureMode.
	DefaultFailureMode v1alpha1.FailureMode
	// ClosedOnly is true when failureMode open is RZ-CFG-029 for every
	// Policy of the type. For plugin it is false: ClosedOnlyFor decides by
	// the Policy's filterClass (auth and authz are closed only).
	ClosedOnly bool
	// Served is true when the build serves Planned, the item that delivers
	// the type; a Node refuses a Revision that uses an unserved type with
	// RZ-CFG-040, and ruralz warns of it. NewFor sets it.
	Served bool
	// Planned is the milestone that delivers the type, and its track. The
	// pack's Planned cell names it until it exits.
	Planned milestone.Item
	// Protocol is the one protocol whose requests the type reads: graphql
	// for validation.graphql, and ai for ai.token-budget, ai.semantic-cache
	// and ai.guardrail. It is "" for every type that reads what any
	// protocol carries, and for ai.mcp, which answers its Route itself. A
	// Gateway Policy of a one-protocol type joins only the Routes that
	// serve the protocol (foundation pack section 8.12), and a Route Policy
	// of one on any other Route is RZ-CFG-064.
	Protocol v1alpha1.UpstreamProtocol
	// NewConfig returns a new zero typed config into which spec.config
	// decodes: a pointer such as *v1alpha1.RateLimitConfig, named by the
	// type's +ruralz:policyType marker in pkg/config/v1alpha1. It is nil
	// for a type without a config type; every v1alpha1 type has one.
	NewConfig func() any

	sel selector
	// cfgType is the dynamic type NewConfig returns, such as
	// *v1alpha1.RateLimitConfig; nil without NewConfig. New fills it once
	// so Phases checks Attachment.Config without allocating.
	cfgType reflect.Type
}

// Registry is the Policy type registry and the served-feature table. The
// zero value is empty; use New.
type Registry struct {
	entries  []Entry
	byType   map[v1alpha1.PolicyType]int
	features features
}

// New returns the registry of ruralz/v1alpha1 for this build: every Policy
// type of foundation pack section 10, in that table's row order, and the
// served-feature table.
func New() *Registry { return NewFor(milestone.Current()) }

// NewFor returns the registry of ruralz/v1alpha1 for a build that serves
// what s says.
func NewFor(s milestone.Serving) *Registry { return NewWith(plannedFeatures(), s) }

// NewWith is NewFor with rows in the place of the release's served-feature
// table, which loses its rows as their tracks exit: a test about what a build
// does not serve names features of its own (internal/testkit/unserved).
func NewWith(rows []Feature, s milestone.Serving) *Registry {
	t := table()
	r := &Registry{entries: t, byType: make(map[v1alpha1.PolicyType]int, len(t)), features: newFeatures(rows, s)}
	for i, e := range t {
		r.byType[e.Type] = i
		t[i].Served = s.Serves(e.Planned)
		if e.NewConfig != nil {
			t[i].cfgType = reflect.TypeOf(e.NewConfig())
		}
	}
	return r
}

// Lookup returns the entry of t.
func (r *Registry) Lookup(t v1alpha1.PolicyType) (Entry, bool) {
	i, ok := r.byType[t]
	if !ok {
		return Entry{}, false
	}
	return r.entries[i], true
}

// Entries returns every entry in foundation pack section 10 row order.
func (r *Registry) Entries() []Entry {
	return append([]Entry(nil), r.entries...)
}

// Types returns every registered type in foundation pack section 10 row
// order.
func (r *Registry) Types() []v1alpha1.PolicyType {
	out := make([]v1alpha1.PolicyType, len(r.entries))
	for i, e := range r.entries {
		out[i] = e.Type
	}
	return out
}

// Served reports whether the registry's build serves t; an unknown type is
// not served.
func (r *Registry) Served(t v1alpha1.PolicyType) bool {
	e, ok := r.Lookup(t)
	return ok && e.Served
}

// NewConfig returns a new zero typed config for t (Entry.NewConfig). It
// fails with ErrUnknownType for an unregistered type and returns nil, nil
// for a type without a config type.
func (r *Registry) NewConfig(t v1alpha1.PolicyType) (any, error) {
	e, err := r.lookup(t)
	if err != nil || e.NewConfig == nil {
		return nil, err
	}
	return e.NewConfig(), nil
}

// lookup returns the entry of t or ErrUnknownType.
func (r *Registry) lookup(t v1alpha1.PolicyType) (Entry, error) {
	e, ok := r.Lookup(t)
	if !ok {
		return Entry{}, fmt.Errorf("registry: %w %q", ErrUnknownType, t)
	}
	return e, nil
}

// Registry slots of the table.
const (
	slotAuth          = "auth"
	slotValidation    = "validation"
	slotGraphQL       = "graphql"
	slotCORS          = "cors"
	slotCache         = "cache"
	slotUpstreamAuth  = "upstream-auth"
	slotSemanticCache = "semantic-cache"
	slotMCP           = "mcp"
)

// newConfig returns a constructor of a zero *T.
func newConfig[T any]() func() any { return func() any { return new(T) } }

// table builds foundation pack section 10 row by row. Rows that list
// several types are expanded in their listed order. Served is left to
// NewFor.
func table() []Entry {
	const (
		closed = v1alpha1.FailureModeClosed
		open   = v1alpha1.FailureModeOpen
	)
	var (
		m1        = milestone.Item{Milestone: 1}
		m2        = milestone.Item{Milestone: 2}
		aiGateway = milestone.Item{Milestone: 3, Track: milestone.AI}
		graphQL   = milestone.Item{Milestone: 3, Track: milestone.GRPCGraphQL}

		gr         = phase.Scopes(phase.ScopeGateway, phase.ScopeRoute)
		routeOnly  = phase.Scopes(phase.ScopeRoute)
		upOnly     = phase.Scopes(phase.ScopeUpstream)
		gru        = phase.Scopes(phase.ScopeGateway, phase.ScopeRoute, phase.ScopeUpstream)
		reqHeaders = phase.Of(phase.OnRequestHeaders)
		reqBody    = phase.Of(phase.OnRequestBody)
		headersAnd = phase.Of(phase.OnRequestHeaders, phase.OnRequestBody)
		upReq      = phase.Of(phase.OnUpstreamRequest)
	)
	// auth is the shared row of the four client authentication types.
	auth := func(t v1alpha1.PolicyType, cfg func() any) Entry {
		return Entry{
			Type: t, Class: phase.ClassAuth, Phases: reqHeaders, Scopes: gr, Slot: slotAuth,
			DefaultFailureMode: closed, ClosedOnly: true, Planned: m1, NewConfig: cfg,
		}
	}
	// authz is the shared row shape of authz.*.
	authz := func(t v1alpha1.PolicyType, ps phase.Set, sel selector, planned milestone.Item, cfg func() any) Entry {
		return Entry{
			Type: t, Class: phase.ClassAuthz, Phases: ps, Scopes: gr, Slot: SlotName,
			DefaultFailureMode: closed, ClosedOnly: true, Planned: planned, NewConfig: cfg, sel: sel,
		}
	}
	// upstreamAuth is the shared row of auth.upstream-*.
	upstreamAuth := func(t v1alpha1.PolicyType, planned milestone.Item, cfg func() any) Entry {
		return Entry{
			Type: t, Class: phase.ClassUpstreamAuth, UpstreamPhases: upReq, Scopes: upOnly, Slot: slotUpstreamAuth,
			DefaultFailureMode: closed, ClosedOnly: true, Planned: planned, NewConfig: cfg,
		}
	}
	return []Entry{
		auth(v1alpha1.PolicyTypeAuthJWT, newConfig[v1alpha1.AuthJWTConfig]()),
		auth(v1alpha1.PolicyTypeAuthAPIKey, newConfig[v1alpha1.AuthAPIKeyConfig]()),
		auth(v1alpha1.PolicyTypeAuthBasic, newConfig[v1alpha1.AuthBasicConfig]()),
		auth(v1alpha1.PolicyTypeAuthMTLS, newConfig[v1alpha1.AuthMTLSConfig]()),
		{
			// Signs JWTs into the buffered Upstream response; it
			// authenticates no client, so its slot is its name.
			Type: v1alpha1.PolicyTypeAuthJWTSign, Class: phase.ClassAuth, Phases: phase.Of(phase.OnResponse),
			Scopes: routeOnly, Slot: SlotName, DefaultFailureMode: closed, ClosedOnly: true, Planned: m2,
			NewConfig: newConfig[v1alpha1.AuthJWTSignConfig](),
		},
		authz(v1alpha1.PolicyTypeAuthzCEL, headersAnd, selAuthzCEL, m1, newConfig[v1alpha1.AuthzCELConfig]()),
		authz(v1alpha1.PolicyTypeAuthzOPA, headersAnd, selAuthzEngine, m2, newConfig[v1alpha1.AuthzOPAConfig]()),
		authz(v1alpha1.PolicyTypeAuthzCedar, headersAnd, selAuthzEngine, m2, newConfig[v1alpha1.AuthzCedarConfig]()),
		authz(v1alpha1.PolicyTypeAuthzIP, reqHeaders, selFixed, m1, newConfig[v1alpha1.AuthzIPConfig]()),
		authz(v1alpha1.PolicyTypeAuthzGeoIP, reqHeaders, selFixed, m2, newConfig[v1alpha1.AuthzGeoIPConfig]()),
		{
			Type: v1alpha1.PolicyTypeRateLimit, Class: phase.ClassAdmission, Phases: reqHeaders, Scopes: gr,
			Slot: SlotName, DefaultFailureMode: open, Planned: m1,
			NewConfig: newConfig[v1alpha1.RateLimitConfig](),
		},
		{
			// Open.
			Type: v1alpha1.PolicyTypeQuota, Class: phase.ClassAdmission,
			Phases: phase.Of(phase.OnRequestHeaders, phase.OnLog), Scopes: gr,
			Slot: SlotName, DefaultFailureMode: open, Planned: m1,
			NewConfig: newConfig[v1alpha1.QuotaConfig](),
		},
		{
			Type: v1alpha1.PolicyTypeValidationJSONSchema, Class: phase.ClassValidation, Phases: reqBody, Scopes: routeOnly,
			Slot: slotValidation, DefaultFailureMode: closed, Planned: m1,
			NewConfig: newConfig[v1alpha1.ValidationJSONSchemaConfig](),
		},
		{
			Type: v1alpha1.PolicyTypeValidationGraphQL, Class: phase.ClassValidation, Phases: reqBody, Scopes: gr,
			Slot: slotGraphQL, DefaultFailureMode: closed, Planned: graphQL, Protocol: v1alpha1.UpstreamProtocolGraphQL,
			NewConfig: newConfig[v1alpha1.ValidationGraphQLConfig](),
		},
		{
			Type: v1alpha1.PolicyTypeCORS, Class: phase.ClassCORS,
			Phases: phase.Of(phase.OnRequestHeaders, phase.OnResponse), Scopes: gr,
			Slot: slotCORS, DefaultFailureMode: closed, Planned: m1,
			NewConfig: newConfig[v1alpha1.CORSConfig](),
		},
		{
			// Stores run in filter.Finisher; the Phases stay.
			Type: v1alpha1.PolicyTypeCache, Class: phase.ClassCache,
			Phases: phase.Of(phase.OnRequestHeaders, phase.OnResponse), Scopes: routeOnly,
			Slot: slotCache, DefaultFailureMode: open, Planned: m1,
			NewConfig: newConfig[v1alpha1.CacheConfig](),
		},
		{
			Type: v1alpha1.PolicyTypeHeaders, Class: phase.ClassTransform,
			Phases:         phase.Of(phase.OnRequestHeaders, phase.OnResponse),
			UpstreamPhases: phase.Of(phase.OnUpstreamRequest, phase.OnUpstreamResponseHeaders),
			Scopes:         gru, Slot: SlotName, DefaultFailureMode: closed, Planned: m1,
			NewConfig: newConfig[v1alpha1.HeadersConfig](), sel: selHeaders,
		},
		{
			Type: v1alpha1.PolicyTypeTransformRequest, Class: phase.ClassTransform,
			Phases: reqBody, UpstreamPhases: upReq,
			Scopes: gru, Slot: SlotName, DefaultFailureMode: closed, Planned: m1,
			NewConfig: newConfig[v1alpha1.TransformRequestConfig](), sel: selTransform,
		},
		{
			Type: v1alpha1.PolicyTypeTransformResponse, Class: phase.ClassTransform,
			Phases: phase.Of(phase.OnResponse), UpstreamPhases: phase.Of(phase.OnUpstreamResponseBody),
			Scopes: gru, Slot: SlotName, DefaultFailureMode: closed, Planned: m1,
			NewConfig: newConfig[v1alpha1.TransformResponseConfig](), sel: selTransform,
		},
		upstreamAuth(v1alpha1.PolicyTypeAuthUpstreamOAuth2, m1, newConfig[v1alpha1.AuthUpstreamOAuth2Config]()),
		upstreamAuth(v1alpha1.PolicyTypeAuthUpstreamSigV4, m2, newConfig[v1alpha1.AuthUpstreamSigV4Config]()),
		{
			// Closed.
			Type: v1alpha1.PolicyTypeAITokenBudget, Class: phase.ClassAdmission,
			Phases: phase.Of(phase.OnRequestBody, phase.OnChunk, phase.OnLog), Scopes: gr,
			Slot: SlotName, DefaultFailureMode: closed, Planned: aiGateway, Protocol: v1alpha1.UpstreamProtocolAI,
			NewConfig: newConfig[v1alpha1.AITokenBudgetConfig](),
		},
		{
			Type: v1alpha1.PolicyTypeAISemanticCache, Class: phase.ClassCache,
			Phases: phase.Of(phase.OnRequestBody, phase.OnResponse), Scopes: routeOnly,
			Slot: slotSemanticCache, DefaultFailureMode: open, Planned: aiGateway, Protocol: v1alpha1.UpstreamProtocolAI,
			NewConfig: newConfig[v1alpha1.AISemanticCacheConfig](),
		},
		{
			Type: v1alpha1.PolicyTypeAIGuardrail, Class: phase.ClassValidation,
			Phases: phase.Of(phase.OnRequestBody, phase.OnChunk, phase.OnResponse), Scopes: gr,
			Slot: SlotName, DefaultFailureMode: closed, Planned: aiGateway, Protocol: v1alpha1.UpstreamProtocolAI,
			NewConfig: newConfig[v1alpha1.AIGuardrailConfig](),
		},
		{
			// Closed only: it alone answers its Route.
			Type: v1alpha1.PolicyTypeAIMCP, Class: phase.ClassTransform, Phases: headersAnd, Scopes: routeOnly,
			Slot: slotMCP, DefaultFailureMode: closed, ClosedOnly: true, Planned: aiGateway,
			NewConfig: newConfig[v1alpha1.AIMCPConfig](),
		},
		{
			Type: v1alpha1.PolicyTypePlugin, Class: phase.ClassCustom, ClassFromSpec: true,
			PhasesFromPlugin: true, Scopes: gru, Slot: SlotName, DefaultFailureMode: closed, Planned: m2,
			NewConfig: newConfig[v1alpha1.PluginConfig](), sel: selPlugin,
		},
	}
}
