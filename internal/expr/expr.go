// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package expr is the contract of Ruralz CEL expressions (ADR-0019): the
// places where CEL is allowed, the site of one occurrence, compiled
// programs, the activation (Vars) and its request views, and runtime
// errors. It imports no CEL library: internal/cel implements Compiler,
// Builder, Program and Value on cel.dev/cel-go, and every other package
// (configuration validation, Router, Filters, Upstream layer, access log)
// depends only on this package.
package expr

import (
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// PlaceID names a field whose schema carries x-ruralz-cel.
type PlaceID string

// The places of docs/architecture/02-configuration-model.md "Allowed
// places". A test in internal/cel maps each one to exactly one schema
// annotation. The ratelimit and quota config.cost row of the table is two
// places, one per Policy type, as its config.key row is.
//
// PlaceHeadersRequestValue covers the valueExpression of every
// config.request.set[] and add[] entry (schema definition HeaderRequestSet),
// and PlaceHeadersResponseValue does the same for config.response
// (HeaderResponseSet): set[] and add[] share one definition per side, so the
// set[] spelling of the ID names both.
//
// PlaceTransformRequestValue and PlaceTransformResponseValue take a result
// per entry target: string for targets header, query and path, any value
// for target body. The place states the union, dyn, and each occurrence's
// site names its target's result (Site.Result).
//
// PlaceOperationVariables and PlaceMessagingHeaders cover every value of a
// map, which their IDs write "{}" as they write a list element "[]".
const (
	PlaceRouteMatchWhen         PlaceID = "Route.spec.match.when"
	PlaceRedirectLocation       PlaceID = "Route.spec.redirect.locationExpression"
	PlaceOperationVariables     PlaceID = "Route.spec.graphql.operation.variables{}"
	PlacePolicyWhen             PlaceID = "Policy.spec.when"
	PlaceStepPathExpression     PlaceID = "Route.spec.composition.steps[].pathExpression"
	PlaceStepWhen               PlaceID = "Route.spec.composition.steps[].when" //nolint:gosec // G101: a CEL place name, not a credential.
	PlaceAuthzCELRule           PlaceID = "authz.cel config.rule"
	PlaceJWTSignClaims          PlaceID = "auth.jwt-sign config.claims"
	PlaceRateLimitKey           PlaceID = "ratelimit config.key"
	PlaceRateLimitCost          PlaceID = "ratelimit config.cost"
	PlaceRateLimitWhen          PlaceID = "ratelimit config.limits[].when"
	PlaceQuotaKey               PlaceID = "quota config.key"
	PlaceQuotaCost              PlaceID = "quota config.cost"
	PlaceHeadersRequestValue    PlaceID = "headers config.request.set[].valueExpression"
	PlaceHeadersResponseValue   PlaceID = "headers config.response.set[].valueExpression"
	PlaceCacheKey               PlaceID = "cache config.key"
	PlaceTransformRequestBody   PlaceID = "transform.request config.body"
	PlaceTransformRequestValue  PlaceID = "transform.request config.set[].valueExpression"
	PlaceTransformResponseBody  PlaceID = "transform.response config.body"
	PlaceTransformResponseValue PlaceID = "transform.response config.set[].valueExpression"
	PlaceHashKey                PlaceID = "Upstream.spec.loadBalancing.hashKey"
	PlaceRetryOn                PlaceID = "Upstream.spec.retries.retryOn"
	PlaceFailureWhen            PlaceID = "Upstream.spec.circuitBreaker.failureWhen"
	PlaceAccessLogWhen          PlaceID = "Gateway.spec.telemetry.accessLog.when"
	PlaceSemanticCacheKey       PlaceID = "ai.semantic-cache config.key"
	PlaceTokenBudgetKey         PlaceID = "ai.token-budget config.key"
	PlaceCandidateWhen          PlaceID = "AIModel.spec.candidates[].when"
	PlaceMessagingKey           PlaceID = "Upstream.spec.messaging.key"
	PlaceMessagingTopic         PlaceID = "Upstream.spec.messaging.topicExpression"
	PlaceMessagingHeaders       PlaceID = "Upstream.spec.messaging.headers{}"
	PlaceMessagingID            PlaceID = "Upstream.spec.messaging.messageId"
	// PlaceValidationRule is the rule of an x-ruralz-validations entry in a
	// Plugin configSchema: CEL inside a schema the Bundle authors, so the
	// one place that is no field of the Ruralz schema.
	PlaceValidationRule PlaceID = "x-ruralz-validations[].rule"
)

// Result is the result type a place requires.
type Result uint8

// Result types.
const (
	ResultBool Result = iota + 1
	ResultString
	ResultDyn
	ResultInt
)

// Var is a bit set of CEL variables.
type Var uint16

// Variables.
const (
	VarRequest Var = 1 << iota
	VarSource
	VarRoute
	VarConsumer
	VarAuth
	VarNow
	VarResponse
	VarError
	VarUpstream
	VarAttempt
	VarSteps
	VarDuration
	VarAI     // the request of an AI Route, once the surface decoder has read it
	VarRegion // the Region of the Node
	VarSelf   // the value an x-ruralz-validations rule validates
)

// VarsBase is request, source, route, consumer, auth, now and region.
const VarsBase = VarRequest | VarSource | VarRoute | VarConsumer | VarAuth | VarNow | VarRegion

// MaxRegionBytes is the longest Region of a Node, which region is.
const MaxRegionBytes = 63

// Names returns the x-ruralz-cel spellings of the variables in v, in
// declaration order.
func (v Var) Names() []string {
	names := [...]string{
		"request", "source", "route", "consumer", "auth", "now", "response",
		"error", "upstream", "attempt", "steps", "duration", "ai", "region", "self",
	}
	var out []string
	for i, n := range names {
		if v&(1<<i) != 0 {
			out = append(out, n)
		}
	}
	return out
}

// ErrorRule is a place's normative runtime-error behavior.
type ErrorRule uint8

// Runtime error rules (docs/architecture/02-configuration-model.md
// "Allowed places", runtime-error column).
const (
	RuleInternalError  ErrorRule = iota + 1 // 500 RZ-RT-006, no fallthrough
	RulePolicyWhen                          // closed: the Policy runs; open: skipped
	RuleStepFails                           // optional decides; else 502 RZ-RT-015
	RuleAuthzUndecided                      // 403 RZ-AUTH-015
	RuleFailureMode                         // the Policy's failureMode
	RuleCacheBypass                         // cache bypassed, whatever failureMode
	RuleRandomEndpoint                      // weighted random Endpoint
	RuleNoRetry                             // no retry
	RuleCountFailure                        // the attempt counts as a failure
	RuleWriteEntry                          // the access log entry is written
	RuleSkipCandidate                       // M3
	RuleBadGateway                          // M4 messaging: 502
	// RuleRedirectFails: the Route answers 500 RZ-RT-027, a redirect
	// without a Location, instead of a Location.
	RuleRedirectFails
	// RuleValidationFails: the value the rule validates is refused, as
	// when the rule yields false (RZ-CFG-021 for a Plugin configSchema).
	RuleValidationFails
	// RuleOperationFails: the operation is not sent and the request gets
	// 502 RZ-RT-015.
	RuleOperationFails
)

// Place describes one CEL place.
type Place struct {
	// ID names the place.
	ID PlaceID
	// Result is the required result type.
	Result Result
	// Vars is the union over scopes; it equals the x-ruralz-cel variables.
	Vars Var
	// Rule is the runtime-error behavior.
	Rule ErrorRule
	// Runtime is the milestone whose code evaluates the place.
	Runtime string
}

// Places returns the place table, sorted by ID.
func Places() []Place {
	base := VarsBase
	out := []Place{
		{PlaceRouteMatchWhen, ResultBool, VarRequest | VarSource | VarNow | VarRegion, RuleInternalError, "M1"},
		{PlaceRedirectLocation, ResultString, base, RuleRedirectFails, "M2"},
		{PlaceOperationVariables, ResultDyn, base, RuleOperationFails, "M3"},
		{PlacePolicyWhen, ResultBool, base | VarResponse | VarAI, RulePolicyWhen, "M1"},
		{PlaceStepPathExpression, ResultString, base | VarSteps, RuleStepFails, "M1"},
		{PlaceStepWhen, ResultBool, base | VarSteps, RuleStepFails, "M1"},
		{PlaceAuthzCELRule, ResultBool, base, RuleAuthzUndecided, "M1"},
		{PlaceJWTSignClaims, ResultDyn, VarResponse | VarConsumer | VarAuth, RuleFailureMode, "M2"},
		{PlaceRateLimitKey, ResultString, base, RuleFailureMode, "M1"},
		{PlaceRateLimitCost, ResultInt, base, RuleFailureMode, "M1"},
		{PlaceRateLimitWhen, ResultBool, base, RuleFailureMode, "M1"},
		{PlaceQuotaKey, ResultString, base, RuleFailureMode, "M1"},
		{PlaceQuotaCost, ResultInt, base, RuleFailureMode, "M1"},
		{PlaceHeadersRequestValue, ResultString, base, RuleFailureMode, "M1"},
		{PlaceHeadersResponseValue, ResultString, base | VarResponse | VarUpstream, RuleFailureMode, "M1"},
		{PlaceCacheKey, ResultString, base, RuleCacheBypass, "M1"},
		{PlaceTransformRequestBody, ResultDyn, base | VarUpstream, RuleFailureMode, "M1"},
		{PlaceTransformRequestValue, ResultDyn, base | VarUpstream, RuleFailureMode, "M1"},
		{PlaceTransformResponseBody, ResultDyn, base | VarResponse | VarUpstream, RuleFailureMode, "M1"},
		{PlaceTransformResponseValue, ResultDyn, base | VarResponse | VarUpstream, RuleFailureMode, "M1"},
		{PlaceHashKey, ResultString, base, RuleRandomEndpoint, "M1"},
		{PlaceRetryOn, ResultBool, VarRequest | VarResponse | VarError | VarAttempt | VarUpstream, RuleNoRetry, "M1"},
		{PlaceFailureWhen, ResultBool, VarRequest | VarResponse | VarError | VarUpstream, RuleCountFailure, "M1"},
		{PlaceAccessLogWhen, ResultBool, base | VarResponse | VarUpstream | VarDuration, RuleWriteEntry, "M1"},
		{PlaceSemanticCacheKey, ResultString, base | VarAI, RuleCacheBypass, "M3"},
		{PlaceTokenBudgetKey, ResultString, base | VarAI, RuleFailureMode, "M3"},
		{PlaceCandidateWhen, ResultBool, base | VarAI, RuleSkipCandidate, "M3"},
		{PlaceMessagingKey, ResultString, base, RuleBadGateway, "M4"},
		{PlaceMessagingTopic, ResultString, base, RuleBadGateway, "M4"},
		{PlaceMessagingHeaders, ResultString, base, RuleBadGateway, "M4"},
		{PlaceMessagingID, ResultString, base, RuleBadGateway, "M4"},
		{PlaceValidationRule, ResultBool, VarSelf, RuleValidationFails, "M2"},
	}
	slices.SortFunc(out, func(a, b Place) int { return strings.Compare(string(a.ID), string(b.ID)) })
	return out
}

// LookupPlace returns the place with id.
func LookupPlace(id PlaceID) (Place, bool) {
	for _, p := range Places() {
		if p.ID == id {
			return p, true
		}
	}
	return Place{}, false
}

// Site is one occurrence of a place; it refines the environment by
// attachment (docs: 03-cel requirements 10 to 15). The configuration
// pipeline computes sites after effective Filter Chains (stage J); the
// snapshot compiler passes the same sites to Builder.Compile.
type Site struct {
	// Place is the field's place.
	Place PlaceID
	// Scope is the attachment scope of a Policy field; ScopeNone otherwise.
	Scope phase.Scope
	// PolicyType is set for Policy fields.
	PolicyType v1alpha1.PolicyType
	// FirstPhase is the Policy's first Phase at this attachment
	// (Policy.spec.when only; response Phases declare response).
	FirstPhase phase.Phase
	// GatesBody is true when the Policy gates the request body at this
	// attachment, so Policy.spec.when may select request.body.
	GatesBody bool
	// AI is true for a Policy field whose Route has one ai Upstream as the
	// one entry of its upstreams, where the field is evaluated once the
	// Node has decoded the request: it may read ai.
	AI bool
	// Mode is the composition mode (composition places).
	Mode v1alpha1.CompositionMode
	// EarlierSteps are the names of earlier steps in list order.
	EarlierSteps []string
	// Result narrows the place's result type at this occurrence; zero
	// keeps the place's. Only a dyn place narrows: a transform set[]
	// valueExpression is ResultString for targets header, query and path
	// and ResultDyn for target body
	// (docs/architecture/02-configuration-model.md "Allowed places"). Any
	// other narrowing is an error of the caller, which the compiler
	// reports.
	Result Result
}

// TransformValueResult returns the result type a transform set[]
// valueExpression takes by its entry's target, which its site names
// (Site.Result): ResultDyn for target body, ResultString for header, query
// and path, and 0, the place's own, for any other target
// (docs/architecture/02-configuration-model.md "Allowed places").
func TransformValueResult(target string) Result {
	switch target {
	case string(v1alpha1.TransformRequestTargetBody):
		return ResultDyn
	case string(v1alpha1.TransformRequestTargetHeader), string(v1alpha1.TransformRequestTargetQuery),
		string(v1alpha1.TransformRequestTargetPath):
		return ResultString
	default:
		return 0
	}
}

// Issue is one compile finding: RZ-CFG-014 or RZ-CFG-015.
type Issue struct {
	// Code is "RZ-CFG-014" or "RZ-CFG-015".
	Code string
	// Offset is the byte offset in the expression; -1 when not positional.
	Offset int
	// Line and Column are 1-based within the expression; 0 when unknown.
	Line, Column int
	// Message is deterministic and prefixed "CEL <place>: ".
	Message string
	// Hint is optional.
	Hint string
	// Declared, when not 0, says that Hint is DeclaredHint of these
	// variables: the ones the site declares, of an issue about one it does
	// not. A caller that finds one issue at several sites lists those that
	// all of them declare.
	Declared Var
	// Undeclared says that the issue is about a name the site does not have: a
	// variable or a function.
	Undeclared bool
}

// DeclaredHint is the hint of an issue about a variable a site of place does
// not declare: the variables vars that it does.
func DeclaredHint(place PlaceID, vars Var) string {
	return string(place) + " has " + strings.Join(vars.Names(), ", ")
}

// CostRange is a static cost estimate at nominal sizes.
type CostRange struct{ Min, Max uint64 }

// Refs are static facts about what a program reads.
type Refs struct {
	// Vars are the variables referenced.
	Vars Var
	// RequestBody is true when request.body is selected (a body gate).
	RequestBody bool
	// ResponseBody is true when response.body is selected.
	ResponseBody bool
	// RequestHeaders are the constant names read from request.headers, as
	// the expression writes them, sorted and unique: by selection, index,
	// presence test or in. A name the expression computes is not among
	// them.
	RequestHeaders []string
	// Steps are constant steps keys, sorted and unique.
	Steps []string
	// StepBodies are constant keys whose .body is selected (step gates).
	StepBodies []string
	// AnyStep is true for a non-constant steps key.
	AnyStep bool
	// InputTokens is true when ai.estimatedInputTokens is selected, or ai is
	// passed on whole: the program needs the estimate of a model request, which
	// is made only where something reads it.
	InputTokens bool
	// Reads are what the program reads of the parameters, the header fields and the
	// body of request, each once, in the order of their part, names and use.
	Reads []Read
}

// Program is an immutable compiled expression, safe for concurrent
// evaluation. Evaluation reads v and never writes it. Its cost bounds its
// work: a program that can pass the runtime cost limit is cost-tracked and
// fails with KindCostLimit there, and any other one cannot reach it
// (docs/architecture/02-configuration-model.md "Limits").
type Program interface {
	// Place returns the place the program was compiled for.
	Place() PlaceID
	// Source returns the expression text.
	Source() string
	// Refs returns what the program reads.
	Refs() Refs
	// Cost returns the static estimate at nominal sizes.
	Cost() CostRange
	// EvalBool evaluates a bool place; a non-bool result is KindResultType.
	EvalBool(v *Vars) (bool, error)
	// EvalString evaluates a string place.
	EvalString(v *Vars) (string, error)
	// EvalInt evaluates an int place (config.cost); a non-int result is
	// KindResultType.
	EvalInt(v *Vars) (int64, error)
	// EvalValue evaluates a dyn place (transform bodies).
	EvalValue(v *Vars) (Value, error)
}

// Unknown stands, in a JSON tree a Rule decides, for a value validation
// cannot see, such as a Plugin config field whose secret the Node alone
// resolves: an outcome that depends on it is RuleWaits.
type Unknown struct{}

// RuleOutcome is what a Rule decides about a value.
type RuleOutcome uint8

// Rule outcomes.
const (
	// RuleHolds: the rule yields true.
	RuleHolds RuleOutcome = iota + 1
	// RuleFails: the rule yields false, or fails at runtime on a value
	// without an Unknown; Rule.Decide's error says why.
	RuleFails
	// RuleWaits: the outcome depends on an Unknown, so whoever sees the
	// value decides.
	RuleWaits
)

// Rule is a compiled x-ruralz-validations rule (PlaceValidationRule):
// bool over self, the value under validation. It is immutable and safe
// for concurrent use, and every evaluation runs under the runtime cost
// limit, since self has no size cap.
type Rule interface {
	// Source returns the rule's text.
	Source() string
	// Decide evaluates the rule with self bound to v, a decoded JSON tree
	// (map[string]any, []any, string, json.Number, bool, nil) whose
	// values may be Unknown. RuleFails carries an error for a runtime
	// failure, such as the cost limit, on a value without an Unknown; a
	// runtime failure on one with an Unknown is RuleWaits.
	Decide(v any) (RuleOutcome, error)
}

// ProgramSet is the immutable program set of one snapshot, passed as the
// previous set to the next snapshot's Builder so identical (environment,
// source) pairs reuse their Program across Revisions.
type ProgramSet interface {
	// Len returns the number of programs.
	Len() int
}

// InputCaps are the largest inputs the expressions of one snapshot can
// read. The CEL implementation estimates each program's cost with its
// inputs at these caps, and a program whose estimate stays within the
// runtime cost limit cannot reach it, so it evaluates without cost
// tracking (docs/architecture/02-configuration-model.md "Limits"). An
// input without a cap, a zero field or any variable not listed here, such
// as the body of a response, counts as unbounded; the zero InputCaps tracks
// every program that could pass the limit with unbounded inputs. region has
// the same bound under all caps, MaxRegionBytes. The snapshot compiler
// fills the caps from the Revision; an undercounted cap could let an
// untracked evaluation pass the limit, so every field is an upper bound.
type InputCaps struct {
	// RequestHeaderBytes bounds every string, list and map of the client
	// request as CEL reads it in the client leg: request.method, scheme,
	// host, path, pathParams, rawPathParams (substrings of the path),
	// query and headers, keys, values and entry counts alike, in bytes or
	// entries. It is the snapshot's effective
	// limits.maxRequestHeaderBytes, above which RZ-RT-002 refuses the
	// request before any expression but accessLog.when runs, whose request
	// counts as unbounded for that, and to which the request of a
	// message is cut for its dead letter; that count includes the request
	// target, the HTTP/1.1 request line or the HTTP/2 and HTTP/3
	// pseudo-header fields, so the one limit bounds the method, host, path
	// and query with the header fields
	// (docs/architecture/03-data-plane.md "Listeners and protocols").
	RequestHeaderBytes int64
	// AddedHeaderBytes is the most bytes, four per field line for its
	// separators, the client-leg Policies of any one Route of the snapshot
	// can add to the client request's headers, query and path before an
	// expression reads them, which RequestHeaderBytes does not cover: the
	// sum of header.AddedRequestBytes over its headers Policies, plus the
	// AddedRequestBytes of each transform.request Policy
	// (internal/filter/transform/request): every set entry with target
	// header or query at its name and httpfield.MaxComputedValueBytes (or
	// httpfield.MaxQueryValueBytes) plus 4 bytes, the headers Policy caps
	// the transform step takes, an entry with target path at the 8 KiB a
	// rewritten path may hold plus 4 bytes, and for a config that may
	// rewrite the body the Content-Type and Content-Length lines a new body
	// takes. A negative value leaves the request's fields unbounded, for a
	// snapshot with an edit no bound covers: a Plugin may write as many
	// header fields as it has time for.
	AddedHeaderBytes int64
	// MessageBodyBytes bounds request.body in the expressions of a message,
	// Upstream.spec.messaging: every string, list and map of the decoded
	// JSON, in bytes or entries, none of which is larger than its text. It
	// is the snapshot's effective limits.maxRequestBodyBytes, which bounds
	// what a client sends and what a Policy writes, and above which the value
	// of a dead letter is not read. At every other place request.body counts
	// as unbounded.
	MessageBodyBytes int64
	// ClaimsBytes bounds auth.claims: every string, map and list of a
	// verified token's payload, in bytes or entries. auth.jwt decodes a
	// token of at most 16 KiB into at most four times that, so the
	// snapshot compiler passes 4 × 16 KiB.
	ClaimsBytes int64
	// Routes bounds the route variable at the largest of the snapshot's
	// Routes.
	Routes RouteCaps
	// Consumers bounds the consumer variable at the largest of the
	// snapshot's Consumers.
	Consumers ConsumerCaps
}

// RouteCaps bound the route variable at the largest of a snapshot's Routes:
// the longest name and label key or value in bytes, and the most labels.
// Known is false until the snapshot's Routes are added; an unknown
// RouteCaps counts route as unbounded.
type RouteCaps struct {
	Known              bool
	NameBytes          int64
	Labels, LabelBytes int64
}

// Add widens c to cover r and marks c known; with a nil r it only marks c
// known, the caps of a snapshot without Routes.
func (c *RouteCaps) Add(r *Route) {
	c.Known = true
	if r == nil {
		return
	}
	c.NameBytes = max(c.NameBytes, int64(len(r.Name)))
	c.Labels = max(c.Labels, int64(len(r.Labels)))
	for k, v := range r.Labels {
		c.LabelBytes = max(c.LabelBytes, int64(len(k)), int64(len(v)))
	}
}

// ConsumerCaps bound the consumer variable at the largest of a snapshot's
// Consumers: the longest name, tier, tag, label key or value and quota name
// in bytes, and the most tags, labels and quotas. Known is false until the
// snapshot's Consumers are added; an unknown ConsumerCaps counts consumer
// as unbounded.
type ConsumerCaps struct {
	Known                  bool
	NameBytes, TierBytes   int64
	Tags, TagBytes         int64
	Labels, LabelBytes     int64
	Quotas, QuotaNameBytes int64
}

// Add widens c to cover cons and marks c known; with a nil cons it only
// marks c known, the caps of a snapshot without Consumers.
func (c *ConsumerCaps) Add(cons *Consumer) {
	c.Known = true
	if cons == nil {
		return
	}
	c.NameBytes = max(c.NameBytes, int64(len(cons.Name)))
	c.TierBytes = max(c.TierBytes, int64(len(cons.Tier)))
	c.Tags = max(c.Tags, int64(len(cons.Tags)))
	for _, t := range cons.Tags {
		c.TagBytes = max(c.TagBytes, int64(len(t)))
	}
	c.Labels = max(c.Labels, int64(len(cons.Labels)))
	for k, v := range cons.Labels {
		c.LabelBytes = max(c.LabelBytes, int64(len(k)), int64(len(v)))
	}
	c.Quotas = max(c.Quotas, int64(len(cons.Quotas)))
	for _, q := range cons.Quotas {
		c.QuotaNameBytes = max(c.QuotaNameBytes, int64(len(q)))
	}
}

// Builder collects the programs of one snapshot. Compile is safe for
// concurrent use by the loader's workers; Build is called once after.
type Builder interface {
	// Compile returns a program, or nil and at least one error Issue. An
	// empty src is absent: nil and no Issue, so a caller compiles only a
	// field that holds an expression, which validation requires of every
	// CEL field present.
	Compile(site Site, src string) (Program, []Issue)
	// Build returns the set; the Builder is spent.
	Build() ProgramSet
}

// Compiler owns the CEL environments. It is safe for concurrent use and
// built once per process.
type Compiler interface {
	// Check compiles and cost-checks src at site without keeping a program
	// (validation in every binary). An empty src is absent: no Issue.
	Check(site Site, src string) []Issue
	// ReferencesRequestBody reports whether an authz.cel rule selects
	// request.body, which moves it to onRequestBody.
	ReferencesRequestBody(src string) (bool, error)
	// References returns what src reads checked at site, without planning
	// a program, such as whether a transform's CEL field reads the body,
	// which makes the Policy a gate; an error when src does not check
	// there.
	References(site Site, src string) (Refs, error)
	// Residency returns what src, the when of an AIModel candidate, has to
	// do with data residency; an error when src does not check there.
	Residency(src string) (Residency, error)
	// ClientText reports whether src, the body of a transform.request,
	// writes text of a client as it is and not as a JSON string; an error
	// when src does not check there.
	ClientText(src string) (bool, error)
	// NewBuilder starts a snapshot's program set under the snapshot's
	// input caps, which decide whether each program needs cost tracking;
	// prev may be nil, and the zero InputCaps counts every input as
	// unbounded.
	NewBuilder(prev ProgramSet, caps InputCaps) Builder
	// Default returns the compiled default of PlaceRetryOn or
	// PlaceFailureWhen, used when the field is absent.
	Default(p PlaceID) Program
	// DecodeJSON decodes one JSON document into a Value for CEL (bodies,
	// claims). Past limit, which is not above 0 for none, it returns ErrTooLarge:
	// the limit counts by a cost model, so that what a document may be does not
	// depend on how the values are stored. The memory comes from b, or from no
	// budget where b is nil: whatever the decode takes is reserved before it is
	// taken, at the size that it has. held is what stays reserved for v until the
	// caller releases it. On an error nothing does, and an error of b is returned
	// as it is.
	DecodeJSON(data []byte, limit int64, b Budget) (v Value, held int64, err error)
	// PrepareRoute caches r's converted CEL values in r.Prepared; the
	// snapshot compiler calls it once per snapshot for every Route before
	// any evaluation reads r, and r must not change afterwards.
	PrepareRoute(r *Route)
	// PrepareConsumer does the same for a compiled Consumer: it caches c's
	// converted CEL values in c.Prepared, once per snapshot, before any
	// evaluation reads c, and c must not change afterwards.
	PrepareConsumer(c *Consumer)
	// CompileRule compiles an x-ruralz-validations rule at
	// PlaceValidationRule: parsed, type-checked with self as dyn and
	// cost-checked at nominal sizes. It returns nil and the findings,
	// RZ-CFG-014 or RZ-CFG-015, when the rule does not compile.
	CompileRule(src string) (Rule, []Issue)
}

// Default CEL sources of Upstream.spec.retries.retryOn and
// circuitBreaker.failureWhen when the field is absent (runtime rule,
// docs/architecture/09-traffic-management-and-resilience.md "Retries" and
// "Circuit breakers"). Without the field a unary call is also repeated by the
// idempotency level of its method, and a GraphQL query whatever its method, which no
// expression can read.
const (
	DefaultRetryOn     = `error != null ? (error.kind == "connect" || (error.kind == "reset" && request.method in ["GET", "HEAD", "OPTIONS", "PUT", "DELETE"])) : (response.status == 503 && request.method in ["GET", "HEAD", "OPTIONS", "PUT", "DELETE"])`
	DefaultFailureWhen = `error != null || response.status in [502, 503, 504]`
)

// Value is an opaque decoded value owned by the CEL implementation: a JSON
// body, JWT claims or a dyn result. Maps iterate keys in ascending byte
// order.
type Value interface {
	// IsNull reports JSON null.
	IsNull() bool
	// AppendBody writes a transform body result: a map or list as JSON with
	// sorted keys, a top-level string as its UTF-8 bytes, bytes raw, other
	// scalars as JSON text.
	AppendBody(dst []byte) ([]byte, error)
	// Native converts to map[string]any, []any, string, json.Number, bool
	// or nil, for code that edits documents (transforms).
	Native() (any, error)
}

// Null is the Value of JSON null, which a body is for an expression where the Node
// does not read it as JSON (docs/architecture/03-data-plane.md "Transform Policies").
type Null struct{}

// IsNull implements Value.
func (Null) IsNull() bool { return true }

// AppendBody implements Value.
func (Null) AppendBody(dst []byte) ([]byte, error) { return append(dst, "null"...), nil }

// Native implements Value.
func (Null) Native() (any, error) { return nil, nil }

// Tree is implemented by a Value backed by a decoded JSON tree that never
// changes once built, such as a decoded body or verified JWT claims. Tree returns
// that tree (map[string]any, []any, string, json.Number, bool or nil) for reading
// in place, so the CEL implementation views it per evaluation, and BaseJSON hands
// it to a policy engine, without the copy Native makes for editing. Callers never
// modify the returned tree.
type Tree interface {
	Value
	Tree() any
}

// Text is implemented by a Value that tells how long its text is before anyone
// makes room for it, as the Values do that a Program's EvalValue returns. So a
// Policy that writes one into a body reserves the memory first.
//
// Both methods write the text into dst from its start, as far as dst reaches, and
// return how long all of it is. They stop at a text of more than most bytes, and
// return a number over most then. Whoever writes a value that an expression made
// names such a limit: the value may hold one part of a request in many places, as a
// map() over one member of a body has another one in each of its elements, and its
// text is longer than the request by any factor. What the methods take beside dst,
// which is a list of
// the names of each object that they are in, comes from b, or from no budget where
// b is nil; an error of b is returned as it is, and nothing stays reserved.
type Text interface {
	Value
	// PutBody writes what AppendBody appends.
	PutBody(dst []byte, most int, b Budget) (n int, err error)
	// PutJSON writes the value as a JSON value nested in a document, as a
	// transform set[] entry with target body writes its result
	// (docs/architecture/03-data-plane.md "Transform Policies"): where
	// AppendBody writes a top-level string as its UTF-8 bytes and bytes raw, a
	// string is a JSON string here and bytes are a base64 JSON string. Every
	// other value is written as AppendBody writes it.
	PutJSON(dst []byte, most int, b Budget) (n int, err error)
}

// Budget is what the memory of a decoded document is taken from: the Node's
// limits.maxBufferedBytes on the request path. An error of Reserve reserves
// nothing.
type Budget interface {
	Reserve(n int64) error
	Release(n int64)
}

// ErrTooLarge is returned by DecodeJSON past its limit.
var ErrTooLarge = errors.New("expr: decoded value over its limit")

// ErrorKind classifies a runtime error.
type ErrorKind uint8

// Runtime error kinds.
const (
	KindCostLimit ErrorKind = iota + 1
	KindNull
	KindNoSuchKey
	KindNoSuchOverload
	KindConversion
	KindArithmetic
	KindResultType
	KindBody
	KindOther
)

// String returns the kind name used as span error.type.
func (k ErrorKind) String() string {
	switch k {
	case KindCostLimit:
		return "cost_limit"
	case KindNull:
		return "null"
	case KindNoSuchKey:
		return "no_such_key"
	case KindNoSuchOverload:
		return "no_such_overload"
	case KindConversion:
		return "conversion"
	case KindArithmetic:
		return "arithmetic"
	case KindResultType:
		return "result_type"
	case KindBody:
		return "body"
	default:
		return "other"
	}
}

// EvalError is a runtime error. Error never contains request data; the
// library text is available only through Detail, for debug logs and tests.
type EvalError struct {
	// Place is where the program ran.
	Place PlaceID
	// Kind classifies the error.
	Kind   ErrorKind
	detail string
}

// NewEvalError returns an EvalError; detail may contain request data.
func NewEvalError(place PlaceID, kind ErrorKind, detail string) *EvalError {
	return &EvalError{Place: place, Kind: kind, detail: detail}
}

// Error returns "cel: <place>: <kind>".
func (e *EvalError) Error() string { return "cel: " + string(e.Place) + ": " + e.Kind.String() }

// Detail returns the library text; never send it to a client or a span.
func (e *EvalError) Detail() string { return e.detail }

// Param is one path template capture: Value is request.pathParams, the
// capture percent-decoded, and Raw is request.rawPathParams, the same
// capture as the normalized path holds it, still percent-encoded
// (docs/architecture/02-configuration-model.md "Variables"), so a
// composition pathExpression can splice it without re-encoding. Whoever
// builds a Param sets both; the Router takes Raw from the path segment.
type Param struct{ Name, Value, Raw string }

// Request is the request view. Fields are set by the data plane; Header is
// the live canonical header map (read-only while referenced by an
// evaluation).
type Request struct {
	// Method is the method as received.
	Method string
	// Scheme is "http" or "https", and for a message the protocol that brought
	// it, such as "kafka" or "mqtts".
	Scheme string
	// Host is lowercased without port (the Router's normalized host).
	Host string
	// Path is the one normalized path.
	Path string
	// PathParams are template captures in template order:
	// request.pathParams reads their Value, request.rawPathParams their
	// Raw.
	PathParams []Param
	// Header holds request headers; CEL reads them lowercased and joined.
	Header http.Header
	// Body is the decoded JSON body; nil when not available.
	Body Value

	rawQuery string
	query    atomic.Pointer[map[string]string]
}

// SetRawQuery sets the raw query and drops the parsed cache. Call it only
// while no evaluation reads the view.
func (r *Request) SetRawQuery(q string) {
	r.rawQuery = q
	r.query.Store(nil)
}

// RawQuery returns the raw query.
func (r *Request) RawQuery() string { return r.rawQuery }

// Query returns request.query: parameters percent-decoded, a repeated
// parameter joined by ",". It is parsed once, lazily, and is safe for
// concurrent readers.
func (r *Request) Query() map[string]string {
	if m := r.query.Load(); m != nil {
		return *m
	}
	vals, _ := url.ParseQuery(r.rawQuery)
	m := make(map[string]string, len(vals))
	for k, vs := range vals {
		m[k] = strings.Join(vs, ",")
	}
	r.query.CompareAndSwap(nil, &m)
	return *r.query.Load()
}

// Reset clears r for reuse from a pool.
func (r *Request) Reset() {
	h := r.Header
	clear(h)
	*r = Request{Header: h, PathParams: r.PathParams[:0]}
}

// Source is the client address view.
type Source struct {
	// IP is source.ip after trusted-proxy handling, IPv4-mapped unmapped.
	IP netip.Addr
	// Port is the peer port; 0 when taken from a forwarding header.
	Port int
	// TLSVersion is tls.VersionTLS12 or VersionTLS13; 0 on cleartext.
	TLSVersion uint16
	// ClientCertSubject is the RFC 4514 subject verified by this Route's
	// auth.mtls, else "".
	ClientCertSubject string
}

// Route is the route variable, built once per snapshot.
type Route struct {
	// Name is metadata.name.
	Name string
	// Labels are metadata.labels.
	Labels map[string]string
	// Prepared is set only by Compiler.PrepareRoute; nil is valid, and the
	// CEL implementation then converts on selection.
	Prepared any
}

// Consumer is the compiled, read-only Consumer shared by CEL, quota keys,
// cache partitions and logs; built once per snapshot.
type Consumer struct {
	// Name is metadata.name.
	Name string
	// Tier is spec.tier, "" when unset.
	Tier string
	// TierIndex is the index of Tier among the Tiers of the snapshot, which
	// start with "" (identity.Consumers.Tiers): what a cost is counted by.
	// CEL reads Tier, not this field.
	TierIndex int
	// Tags is spec.tags, sorted.
	Tags []string
	// Labels are metadata.labels.
	Labels map[string]string
	// Quotas are the names of spec.quotas, sorted.
	Quotas []string
	// QuotaByName holds spec.quotas by name for the quota and
	// ai.token-budget Policies; nil when there are none; shared by every
	// snapshot reader, read only; CEL reads Quotas, not this field.
	QuotaByName map[string]v1alpha1.Quota
	// Prepared is set only by Compiler.PrepareConsumer; nil is valid, and
	// the CEL implementation then converts on selection.
	Prepared any
}

// Auth is the auth variable.
type Auth struct {
	// Method is "jwt", "api-key", "basic" or "mtls".
	Method string
	// Claims is the verified JWT payload; an empty map for other methods.
	Claims Value
}

// Response is the response view.
type Response struct {
	// Status is the HTTP status.
	Status int
	// Header holds response headers.
	Header http.Header
	// Body is the decoded JSON body; nil when not available.
	Body Value
	// Code is the RZ code of an answer that the Node has made, for what a Policy
	// evaluates in onResponse, and the one that the exchange ended with, for
	// accessLog.when. It is "" without one, and nothing else reads it.
	Code string
}

// AttemptError is the error variable: kind is connect, timeout, reset, tls or
// refused.
type AttemptError struct{ Kind string }

// Upstream is the upstream variable: the Upstream name and the selected
// Endpoint address host:port.
type Upstream struct {
	Name, Endpoint string
	// Composed is set beside the response of a composition, whose last leg the
	// two others describe: the response is no one Upstream's. Step then names the
	// step whose own response it is, "" for one that the Node has made. CEL reads
	// neither.
	Composed bool
	Step     string
}

// Step is one completed composition step.
type Step struct {
	// Status is the step's response status.
	Status int
	// Header holds the step's response headers.
	Header http.Header
	// Body is the decoded body when the step is a gate, else nil.
	Body Value
}

// Steps holds completed steps in list order; skipped, failed-optional and
// not-yet-run steps are absent.
type Steps struct {
	names []string
	steps []Step
}

// Add records a completed step.
func (s *Steps) Add(name string, st Step) {
	s.names = append(s.names, name)
	s.steps = append(s.steps, st)
}

// Get returns the named step.
func (s *Steps) Get(name string) (Step, bool) {
	i := slices.Index(s.names, name)
	if i < 0 {
		return Step{}, false
	}
	return s.steps[i], true
}

// Names returns the completed step names in list order.
func (s *Steps) Names() []string { return s.names }

// Reset clears s for reuse.
func (s *Steps) Reset() { s.names, s.steps = s.names[:0], s.steps[:0] }

// AI is the ai variable: what the surface decoder has read of the request of an AI
// Route (docs/architecture/06-ai-llm-gateway.md "Surface decoder").
type AI struct {
	Model                string
	EstimatedInputTokens int64
	MaxOutputTokens      int64
	Stream               bool
}

// Vars is the activation of one evaluation point. A nil pointer is CEL
// null. One Vars belongs to one goroutine; an upstream leg evaluates
// against its own copy with the leg fields replaced.
type Vars struct {
	Request  *Request
	Source   *Source
	Route    *Route
	Consumer *Consumer
	Auth     *Auth
	Response *Response
	Error    *AttemptError
	Upstream *Upstream
	Attempt  int
	Steps    *Steps
	AI       *AI
	// Region is the Node's Region, its RURALZ_REGION; empty when unset.
	Region string
	// Now is the request start time, UTC.
	Now time.Time
	// Duration is the total request time (onLog and accessLog.when).
	Duration time.Duration
}

// Reset clears v for reuse from a pool.
func (v *Vars) Reset() { *v = Vars{} }

// JoinedHeader returns a request or response header as CEL sees it: the
// lookup is case-insensitive and repeated field lines are joined by ", ".
// The exact http.CanonicalHeaderKey key wins, so a canonical key is always
// preferred; otherwise, among the keys equal to name under ASCII case
// folding (field names are ASCII, so Unicode folding never applies), the
// smallest in byte order wins. The choice is deterministic and equals the
// CEL implementation's.
func JoinedHeader(h http.Header, name string) (string, bool) {
	vs, ok := h[http.CanonicalHeaderKey(name)]
	if !ok {
		best := ""
		for k, v := range h {
			if asciiEqualFold(k, name) && (!ok || k < best) {
				vs, best, ok = v, k, true
			}
		}
	}
	if !ok {
		return "", false
	}
	if len(vs) == 1 {
		return vs[0], true
	}
	return strings.Join(vs, ", "), true
}

// asciiEqualFold reports whether a and b are equal under ASCII case folding.
func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range len(a) {
		if asciiLower(a[i]) != asciiLower(b[i]) {
			return false
		}
	}
	return true
}

// asciiLower lowers an ASCII upper-case letter.
func asciiLower(c byte) byte {
	if 'A' <= c && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}
