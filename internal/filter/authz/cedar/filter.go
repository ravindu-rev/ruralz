// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package cedar is the authz.cedar Policy type: it authorizes a request
// with cedar-go's core authorizer over the Policy's policies and entities
// (docs/architecture/08-security-and-identity.md "Authorization" and "OPA
// and Cedar schemas", docs/adr/0019-expressions-authorization-comprehension-
// stop.md). It is an authz-class Filter, failureMode closed only, and
// never calls the State Store; the offline side every binary runs is
// internal/filter/authz/cedar/check.
//
// # Request
//
// The Policy's policies and entities arrive compiled
// (filter.BuildEnv.Engine), every entity's parents closed over its
// ancestors. Each request maps to Cedar with a fixed mapping:
//
//   - Principal: Ruralz::Consumer::"<consumer.name>", with tier, when set,
//     and tags as attributes, when a Consumer is bound; else
//     Ruralz::Subject::"<iss>#<sub>" from the string iss and sub claims of
//     a verified JWT; else Ruralz::Anonymous::"".
//   - Action: Ruralz::Action::"<method>".
//   - Resource: Ruralz::Path::"<normalized path>", whose parents are
//     Ruralz::Route::"<route.name>" and its declared ancestors, so
//     `resource in Ruralz::Route::"orders"` scopes a rule.
//   - Context: the base variables as a record (expr.BaseJSON), with
//     request.body only in onRequestBody: JSON null is an absent
//     attribute, an integer within int64 a Long, another number a decimal
//     when it has at most four fraction digits within decimal's range and
//     else a String of its JSON text, an array a Set, an object a Record,
//     and source.ip an ipaddr. A Filter converts only the members that the
//     policies name (expr.Excerpt), which they cannot tell from all of them.
//
// The principal and resource entities are added per request over the
// Policy's entities, merging with a declared entity of the same uid: its
// parents, already closed, and its attributes, which the request's own
// attributes override.
//
// # Decision
//
// The authorizer runs once per request, synchronously, in onRequestBody
// when a policy reads context.request.body, which makes the body a gate,
// else in onRequestHeaders. Allow admits; deny is 403 RZ-AUTH-012. An
// error of any policy cannot decide, 403 RZ-AUTH-015 under closed, so an
// erroring forbid never admits a request.
// cedar-go takes no context: the Policy's caps and what a request may take
// ("Time") bound an evaluation. Each decision counts in
// ruralz_auth_decisions_total.
//
// # Time
//
// cedar-go finds the elements of a set by a hash that a client can predict, so it can
// send values that Cedar compares each with all others: minutes for a body of 1 MB. A
// Filter counts these comparisons before it makes a set, and before the policies look for
// values in the sets of the request (contains, containsAll and containsAny). A request
// that takes more than 524,288 (target), some 5 ms, or 8 for each value that the policies
// read of it where that is more, cannot decide, 403 RZ-AUTH-015. Few other sets take any.
//
// # Body
//
// A Filter that decides in onRequestBody reads the body
// (filter.JSONReader), so its Route refuses a client's body that claims to be
// JSON and is not strict JSON before any Policy runs (400 RZ-RT-028). Before
// the authorizer, a decoded body over its cap is filter.ErrTooLarge (413
// RZ-RT-003) and a refused buffer reservation filter.ErrBudget (503
// RZ-RT-004), no decision; a body an earlier Policy wrote that claims to be
// JSON and is not strict JSON cannot decide, 403 RZ-AUTH-015, since a forbid
// that tests `context.request has body` would miss a member the Upstream may
// read. Only an empty body and one of another media type are an absent
// attribute.
//
// # Memory
//
// Cedar reads values of its own, so what the policies read of the decoded body is there a
// second time while they run: some 110 bytes for an element of a set and some 370 for a
// record of one attribute. A Filter reserves what that takes at most, by the shape of the
// body, before it converts (docs/architecture/02-configuration-model.md "Body buffering and
// limits"), and gives it back after the decision; a refused reservation is
// filter.ErrBudget as above. An evaluation takes no more memory for a larger body, but
// for one thing: the error of a text that is no address or no decimal quotes it. So
// the policies that parse a text of the body run one by one, up to the first error, and
// a Filter reserves such an error too, for the longest of those texts of this body.
package cedar

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/cedar-policy/cedar-go"
	"github.com/cedar-policy/cedar-go/types"
	"github.com/cedar-policy/cedar-go/x/exp/eval"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/auth"
	"github.com/ravindu-rev/ruralz/internal/filter/authz/cedar/check"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Type is the Policy type this package implements.
const Type = v1alpha1.PolicyTypeAuthzCedar

// Codes, each registered in internal/errcode.
const (
	// CodeDenied is a request the policies deny (403).
	CodeDenied = "RZ-AUTH-012"
	// CodeConfig is a config of another type.
	CodeConfig = "RZ-CFG-005"
	// CodeScope is a placement in which the authorizer never runs.
	CodeScope = "RZ-CFG-020"
)

// The entity types Ruralz builds per request.
const (
	TypeConsumer  types.EntityType = "Ruralz::Consumer"
	TypeSubject   types.EntityType = "Ruralz::Subject"
	TypeAnonymous types.EntityType = "Ruralz::Anonymous"
	TypeAction    types.EntityType = "Ruralz::Action"
	TypePath      types.EntityType = "Ruralz::Path"
	TypeRoute     types.EntityType = "Ruralz::Route"
)

// Error types a Filter names for the span's error.type.
const (
	errTypePolicy = "cedar_error"
	errTypeInput  = "input"
)

// ErrNoEngine reports a Build of a Policy naming a bundle without its
// compiled engine, which the activation always provides after fetching the
// artifact: a fault of the release. Inline policies compile in Build when
// stage J's engine is absent.
var ErrNoEngine = errors.New("authz.cedar: no compiled engine")

// Factory builds authz.cedar Filters (filter.Factory).
type Factory struct{}

var _ filter.Factory = Factory{}

// Build takes the Policy's compiled engine and fixes the Phase it decides
// in. A config of another type is RZ-CFG-005; a placement where the
// authorizer would never decide is RZ-CFG-020, or RZ-CFG-053 for policies
// that read the body placed where the body is not available. An ended ctx
// is its error; a Build without BuildEnv.Engine is ErrNoEngine.
func (Factory) Build(ctx context.Context, env filter.BuildEnv) (filter.Filter, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg, ok := env.Config.(*v1alpha1.AuthzCedarConfig)
	if !ok || cfg == nil {
		return nil, errcode.Errorf(CodeConfig, "authz.cedar: config is %T, want *v1alpha1.AuthzCedarConfig", env.Config)
	}
	if f, why := check.ConfigProblem(cfg); why != "" {
		return nil, errcode.Errorf(CodeConfig, "authz.cedar: config.%s: %s", f, why)
	}
	decide, err := decisionPhase(env)
	if err != nil {
		return nil, err
	}
	eng := env.Engine
	if eng == nil && cfg.Policies != "" {
		// Stage J parses inline policies before every activation; parse
		// them here too for a Build without them, refusing what stage J
		// refuses.
		ce, fs, err := check.New().Inline(ctx, cfg)
		switch {
		case err != nil:
			return nil, err
		case len(fs) > 0:
			return nil, errcode.Errorf(fs[0].Code, "authz.cedar: config.%s: %s", fs[0].Path, fs[0].Message)
		}
		eng = ce
	}
	if eng == nil {
		return nil, ErrNoEngine
	}
	prog, ok := eng.Value.(*check.Program)
	if !ok || prog == nil {
		return nil, fmt.Errorf("%w: the engine is %T", ErrNoEngine, eng.Value)
	}
	if prog.ReadsBody && decide != phase.OnRequestBody {
		return nil, errcode.Errorf(hub.CodeEngineCompile, "authz.cedar: the policies read context.request.body, which %s does not provide", decide)
	}
	return &Filter{Decider: auth.NewAuthz(env.Metrics), prog: prog, decide: decide, body: decide == phase.OnRequestBody}, nil
}

// decisionPhase returns the Phase the authorizer decides in: onRequestBody
// when env subscribes the Policy to it, else onRequestHeaders. Upstream
// scope, or a Phase set with neither, is RZ-CFG-020.
func decisionPhase(env filter.BuildEnv) (phase.Phase, error) {
	switch {
	case env.Scope == phase.ScopeUpstream:
		return 0, errcode.Errorf(CodeScope, "authz.cedar: not allowed at Upstream scope (allowed: Gateway, Route)")
	case env.Phases.Has(phase.OnRequestBody):
		return phase.OnRequestBody, nil
	case env.Phases.Has(phase.OnRequestHeaders):
		return phase.OnRequestHeaders, nil
	default:
		return 0, errcode.Errorf(CodeScope, "authz.cedar: subscribed to neither onRequestHeaders nor onRequestBody")
	}
}

// Filter is a compiled authz.cedar Policy. The embedded Decider counts its
// decisions and builds its answers. It is immutable and safe for
// concurrent use.
type Filter struct {
	*auth.Decider
	prog   *check.Program
	decide phase.Phase
	body   bool
}

var _ filter.JSONReader = (*Filter)(nil)

// ReadsRequestJSON reports whether the authorizer decides over the request
// body: an inline policy may read it, or readsBody says that the bundle's do.
func (f *Filter) ReadsRequestJSON() bool { return f.body }

// Handle decides in its Phase and continues in every other one (package
// documentation, "Decision", "Body" and "Memory").
func (f *Filter) Handle(ctx context.Context, p phase.Phase, x filter.Exchange) filter.Result {
	if p != f.decide {
		return filter.Next()
	}
	if f.body {
		if r, ok := f.ReadBody(ctx, x); !ok {
			return r
		}
	}
	in, err := expr.BaseJSON(x.Vars(), f.body)
	if err != nil {
		return f.Undecided(x, "", &evalError{kind: errTypeInput, err: err})
	}
	read, _ := f.prog.Context.Of(in).(map[string]any)
	if body := bodyOf(read); body != nil {
		held := sizeOf(body).bytes() + quoteSize(body, f.prog.Parsed)
		if err := x.Reserve(held); err != nil {
			return filter.Undecided("", err)
		}
		defer x.Release(held)
	}
	allow, err := f.evaluate(x.Vars(), in, read)
	switch {
	case err != nil:
		return f.Undecided(x, "", err)
	case allow:
		return f.Allow(x)
	default:
		return f.Deny(x, CodeDenied)
	}
}

// evaluate reports whether the policies allow the request whose base variables are
// vars, as JSON in, of which they read the part read, by Cedar's rule: one permits it
// and none forbids it. It keeps nothing of what it makes of them. The first error of a
// policy ends it, as an *evalError, and so does a request whose sets take too long.
func (f *Filter) evaluate(vars *expr.Vars, in, read map[string]any) (allow bool, err error) {
	w := newWork(sizeOf(read).count, len(f.prog.Asked))
	req, ents, err := request(vars, in, read, f.prog.Entities, w)
	if err == nil {
		err = w.look(f.prog.Asked, eval.Env{Entities: ents, Principal: req.Principal, Action: req.Action, Resource: req.Resource, Context: req.Context})
	}
	if err != nil {
		return false, &evalError{kind: errTypeInput, err: err}
	}
	forbidden := false
	for _, run := range f.prog.Runs {
		decision, d := cedar.Authorize(run, ents, req)
		switch {
		case len(d.Errors) > 0:
			e := d.Errors[0]
			return false, &evalError{kind: errTypePolicy, err: fmt.Errorf("policy %s at %s errs", e.PolicyID, position(e.Position))}
		case decision == cedar.Allow:
			allow = true
		case len(d.Reasons) > 0:
			forbidden = true // Only a forbid has a reason for a denial.
		}
	}
	return allow && !forbidden, nil
}

// request builds the Cedar request of a request whose base variables are
// vars, as JSON in, over the declared entities (package documentation,
// "Request"), with the part read of them as its context, within the work w:
// errCompared where that is too little.
func request(vars *expr.Vars, in, read map[string]any, declared types.EntityMap, w *work) (cedar.Request, entityLayer, error) {
	rec, err := contextRecord(read, w)
	if err != nil {
		return cedar.Request{}, entityLayer{}, err
	}
	principal := types.Entity{UID: types.NewEntityUID(TypeAnonymous, ""), Attributes: types.NewRecord(nil)}
	switch {
	case vars != nil && vars.Consumer != nil:
		c := vars.Consumer
		attrs := types.RecordMap{}
		if c.Tier != "" {
			attrs["tier"] = types.String(c.Tier)
		}
		tags := make([]types.Value, 0, len(c.Tags))
		for _, t := range c.Tags {
			tags = append(tags, types.String(t))
		}
		attrs["tags"] = types.NewSet(tags...)
		principal = types.Entity{UID: types.NewEntityUID(TypeConsumer, types.String(c.Name)), Attributes: types.NewRecord(attrs)}
	default:
		if iss, sub, ok := issuerSubject(in); ok {
			principal = types.Entity{UID: types.NewEntityUID(TypeSubject, types.String(iss+"#"+sub)), Attributes: types.NewRecord(nil)}
		}
	}
	principal = merge(principal, declared)

	method, path, route := "", "", ""
	if vars != nil && vars.Request != nil {
		method, path = vars.Request.Method, vars.Request.Path
	}
	if vars != nil && vars.Route != nil {
		route = vars.Route.Name
	}
	routeUID := types.NewEntityUID(TypeRoute, types.String(route))
	parents := []types.EntityUID{routeUID}
	if r, ok := declared[routeUID]; ok {
		parents = append(parents, r.Parents.Slice()...)
	}
	resource := types.Entity{UID: types.NewEntityUID(TypePath, types.String(path)), Attributes: types.NewRecord(nil)}
	if r, ok := declared[resource.UID]; ok {
		parents = append(parents, r.Parents.Slice()...)
		resource.Attributes = r.Attributes
	}
	resource.Parents = types.NewEntityUIDSet(parents...)

	req := cedar.Request{
		Principal: principal.UID,
		Action:    types.NewEntityUID(TypeAction, types.String(method)),
		Resource:  resource.UID,
		Context:   rec,
	}
	return req, entityLayer{base: declared, principal: principal, resource: resource}, nil
}

// merge returns e merged with the declared entity of its uid: the
// declared parents, and the declared attributes overridden by e's.
func merge(e types.Entity, declared types.EntityMap) types.Entity {
	d, ok := declared[e.UID]
	if !ok {
		return e
	}
	attrs := types.RecordMap{}
	for k, v := range d.Attributes.All() {
		attrs[k] = v
	}
	for k, v := range e.Attributes.All() {
		attrs[k] = v
	}
	e.Attributes, e.Parents = types.NewRecord(attrs), d.Parents
	return e
}

// issuerSubject returns the string iss and sub claims of a verified JWT in
// in's auth, and whether both are there.
func issuerSubject(in map[string]any) (string, string, bool) {
	a, ok := in["auth"].(map[string]any)
	if !ok || a["method"] != "jwt" {
		return "", "", false
	}
	claims, ok := a["claims"].(map[string]any)
	if !ok {
		return "", "", false
	}
	iss, ok1 := claims["iss"].(string)
	sub, ok2 := claims["sub"].(string)
	return iss, sub, ok1 && ok2
}

// entityLayer is the entities of one request: its principal and resource
// over the Policy's declared entities.
type entityLayer struct {
	base                types.EntityMap
	principal, resource types.Entity
}

var _ types.EntityGetter = entityLayer{}

// Get returns the request's principal or resource, else a declared
// entity.
func (l entityLayer) Get(uid types.EntityUID) (types.Entity, bool) {
	switch uid {
	case l.principal.UID:
		return l.principal, true
	case l.resource.UID:
		return l.resource, true
	default:
		return l.base.Get(uid)
	}
}

// position renders a policy position as file:line:column.
func position(p cedar.Position) string {
	return p.Filename + ":" + strconv.Itoa(p.Line) + ":" + strconv.Itoa(p.Column)
}

// evalError is an authorization that cannot decide. It names the span's
// error.type; its text names the policy and position only, never request
// data.
type evalError struct {
	kind string
	err  error
}

// Error returns the cause's text.
func (e *evalError) Error() string { return e.err.Error() }

// Unwrap returns the cause.
func (e *evalError) Unwrap() error { return e.err }

// ErrorType returns the span's error.type.
func (e *evalError) ErrorType() string { return e.kind }
