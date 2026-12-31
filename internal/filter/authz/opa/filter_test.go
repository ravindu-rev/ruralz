// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-policy-agent/opa/v1/ast"
	"github.com/open-policy-agent/opa/v1/storage"
	"github.com/open-policy-agent/opa/v1/topdown"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/authz/opa/check"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Phase sets of the placements the registry selects.
const (
	headersOnly = phase.Set(1 << phase.OnRequestHeaders)
	bodyOnly    = phase.Set(1 << phase.OnRequestBody)
)

// decisions records ruralz_auth_decisions_total.
type decisions struct {
	mu     sync.Mutex
	allows int
	denies []string
}

func (d *decisions) Allow(emit.Stripe) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.allows++
}

func (d *decisions) Deny(_ emit.Stripe, code string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.denies = append(d.denies, code)
}

// memo is a snapshot's Shared table.
type memo struct {
	mu sync.Mutex
	m  map[any]any
}

func (s *memo) Get(key any, build func() (any, error)) (any, error) {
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

// env returns the BuildEnv of an authz.opa Policy with module, deciding
// by data.ruralz.allow, at Route scope, subscribed to phases, its engine
// compiled as stage J does.
func env(tb testing.TB, module string, data map[string]any, phases phase.Set, rec *decisions) filter.BuildEnv {
	tb.Helper()
	cfg := &v1alpha1.AuthzOPAConfig{Module: module, Query: "data.ruralz.allow", Data: data}
	ce, fs, err := check.New().Inline(context.Background(), cfg)
	if err != nil || len(fs) > 0 {
		tb.Fatalf("Inline: %+v, %v", fs, err)
	}
	e := filter.BuildEnv{
		Policy: &v1alpha1.Policy{Metadata: v1alpha1.ObjectMeta{Name: "opa"}, Spec: v1alpha1.PolicySpec{Type: Type}},
		Config: cfg, Scope: phase.ScopeRoute, Phases: phases, Engine: ce, Shared: &memo{},
	}
	if rec != nil {
		e.Metrics = &emit.PolicyMetrics{Auth: rec}
	}
	return e
}

// standing returns a clock that stands still.
func standing() *clocktest.Fake { return clocktest.New(time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)) }

// build builds the Filter of env, or stops the test. A Factory without a
// clock gets one that stands still, so that no evaluation passes its
// deadline on a busy machine.
func build(tb testing.TB, f Factory, e filter.BuildEnv) *Filter {
	tb.Helper()
	if f.Clock == nil {
		f.Clock = standing()
	}
	flt, err := f.Build(context.Background(), e)
	if err != nil {
		tb.Fatalf("Build: %v", err)
	}
	return flt.(*Filter)
}

// vars returns an authenticated request of Consumer acme, Tier gold, with
// JWT claims and a JSON body.
func vars(tb testing.TB) *expr.Vars {
	tb.Helper()
	return &expr.Vars{
		Request: &expr.Request{
			Method: "GET", Scheme: "https", Host: "api.shop.example", Path: "/v1/orders/42",
			Header:     http.Header{"X-Tenant": {"acme"}, "Host": {"api.shop.example"}},
			PathParams: []expr.Param{{Name: "id", Value: "42", Raw: "42"}},
			Body:       celtest.JSON(tb, `{"amount": 250, "items": ["a", "b"]}`),
		},
		Source:   &expr.Source{IP: netip.MustParseAddr("192.0.2.1"), Port: 44321},
		Route:    &expr.Route{Name: "orders", Labels: map[string]string{"team": "core"}},
		Consumer: &expr.Consumer{Name: "acme", Tier: "gold", Tags: []string{"beta"}, Quotas: []string{"daily"}},
		Auth:     &expr.Auth{Method: filter.MethodJWT, Claims: celtest.JSON(tb, `{"iss": "https://idp.example", "sub": "u1", "flag": "yes"}`)},
	}
}

// exchange returns an Exchange over v.
func exchange(v *expr.Vars, msg filter.Message) *filtertest.Exchange {
	if msg == nil {
		msg = &filtertest.Message{}
	}
	return &filtertest.Exchange{VarsV: v, Msg: msg}
}

// TestDecision covers the query's answers: only true allows; false,
// undefined and a value that is no boolean deny with 403 RZ-AUTH-011.
func TestDecision(t *testing.T) {
	for _, tt := range []struct {
		name, module string
		allow        bool
	}{
		{"true", "package ruralz\nallow if input.consumer.tier == \"gold\"", true},
		{"false", "package ruralz\ndefault allow := false\nallow if input.consumer.tier == \"silver\"", false},
		{"undefined", "package ruralz\nallow if input.consumer.tier == \"silver\"", false},
		{"not a boolean", "package ruralz\nallow := \"yes\"", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := &decisions{}
			f := build(t, Factory{}, env(t, tt.module, nil, headersOnly, rec))
			res := f.Handle(t.Context(), phase.OnRequestHeaders, exchange(vars(t), nil))
			switch {
			case tt.allow && (res.Outcome != filter.Continue || rec.allows != 1):
				t.Errorf("result %+v, decisions %+v, want an allow", res, rec)
			case !tt.allow && (res.Outcome != filter.Respond || res.Response == nil || len(rec.denies) != 1 || rec.denies[0] != CodeDenied):
				t.Errorf("result %+v, decisions %+v, want 403 RZ-AUTH-011", res, rec)
			}
		})
	}
}

// TestInputMirrorsCEL checks that input holds the base variables as CEL
// reads them (expr.BaseJSON's own test covers request.body's absence
// outside onRequestBody).
func TestInputMirrorsCEL(t *testing.T) {
	module := `package ruralz
allow if {
	input.request.method == "GET"
	input.request.path == "/v1/orders/42"
	input.request.headers["x-tenant"] == "acme"
	not input.request.headers.host
	input.request.pathParams.id == "42"
	input.source.ip == "192.0.2.1"
	input.source.port == 44321
	input.route.name == "orders"
	input.route.labels.team == "core"
	input.consumer.name == "acme"
	input.consumer.tags == ["beta"]
	input.auth.method == "jwt"
	input.auth.claims.flag == "yes"
}`
	f := build(t, Factory{}, env(t, module, nil, headersOnly, nil))
	if res := f.Handle(t.Context(), phase.OnRequestHeaders, exchange(vars(t), nil)); res.Outcome != filter.Continue {
		t.Errorf("result %+v, want the input the module expects", res)
	}
	anon := vars(t)
	anon.Consumer, anon.Auth = nil, nil
	f = build(t, Factory{}, env(t, "package ruralz\nallow if { input.consumer == null; input.auth == null }", nil, headersOnly, nil))
	if res := f.Handle(t.Context(), phase.OnRequestHeaders, exchange(anon, nil)); res.Outcome != filter.Continue {
		t.Errorf("result %+v, want consumer and auth null", res)
	}
}

// TestBodyPhase checks a module that reads the body: it decides in
// onRequestBody only, refuses a placement without it, and answers a body
// gate failure before the query.
func TestBodyPhase(t *testing.T) {
	module := "package ruralz\nallow if input.request.body.amount < 1000"
	if _, err := (Factory{}).Build(t.Context(), env(t, module, nil, headersOnly, nil)); err == nil {
		t.Fatal("Build of a body module in onRequestHeaders succeeded")
	} else if code, _ := errcode.CodeOf(err); code != hub.CodeEngineCompile {
		t.Fatalf("Build = %v, want RZ-CFG-053", err)
	}
	rec := &decisions{}
	f := build(t, Factory{}, env(t, module, nil, bodyOnly, rec))
	if res := f.Handle(t.Context(), phase.OnRequestHeaders, exchange(vars(t), nil)); res.Outcome != filter.Continue || rec.allows != 0 {
		t.Errorf("onRequestHeaders result %+v, want Next", res)
	}
	if res := f.Handle(t.Context(), phase.OnRequestBody, exchange(vars(t), nil)); res.Outcome != filter.Continue || rec.allows != 1 {
		t.Errorf("onRequestBody result %+v, want an allow over amount 250", res)
	}
	for _, gate := range []error{filter.ErrTooLarge, filter.ErrBudget} {
		res := f.Handle(t.Context(), phase.OnRequestBody, exchange(vars(t), &filtertest.Message{DecodedErr: gate}))
		if res.Outcome != filter.CannotDecide || !errors.Is(res.Err, gate) {
			t.Errorf("gate %v: result %+v", gate, res)
		}
	}
	if len(rec.denies) != 0 {
		t.Errorf("denials %v, want none for a body the gate refused", rec.denies)
	}
}

// bundleEnv is env for a Policy whose module came as a policy artifact, with
// readsBody as the config declares it, subscribed to the Phases the registry
// gives it for that.
func bundleEnv(tb testing.TB, module string, readsBody bool, rec *decisions) filter.BuildEnv {
	tb.Helper()
	cfg := &v1alpha1.AuthzOPAConfig{Bundle: "registry.example/p@sha256:" + strings.Repeat("a", 64), Query: "data.ruralz.allow", ReadsBody: &readsBody}
	ce, fs, err := check.New().Artifact(context.Background(), cfg, []hub.PolicyLayer{{MediaType: hub.MediaTypeRego, Title: "p.rego", Data: []byte(module)}})
	if err != nil || len(fs) > 0 {
		tb.Fatalf("Artifact: %+v, %v", fs, err)
	}
	phases := headersOnly
	if readsBody {
		phases = bodyOnly
	}
	e := env(tb, "package ruralz\nallow := true", nil, phases, rec)
	e.Config, e.Engine = cfg, ce
	return e
}

// TestReadsRequestJSON checks what the Filter says of itself to the snapshot
// compiler: it reads the JSON of the request body when its inline module may,
// or when the config declares it of a bundle, whatever the bundle then does.
func TestReadsRequestJSON(t *testing.T) {
	const reads, head = "package ruralz\nallow if input.request.body.ok", "package ruralz\nallow if input.request.method == \"GET\""
	for name, tt := range map[string]struct {
		env  filter.BuildEnv
		want bool
	}{
		"inline module that reads it":        {env(t, reads, nil, bodyOnly, nil), true},
		"inline module that does not":        {env(t, head, nil, headersOnly, nil), false},
		"bundle that declares it":            {bundleEnv(t, reads, true, nil), true},
		"bundle that declares it needlessly": {bundleEnv(t, head, true, nil), true},
		"bundle that does not":               {bundleEnv(t, head, false, nil), false},
	} {
		if got := build(t, Factory{}, tt.env).ReadsRequestJSON(); got != tt.want {
			t.Errorf("%s: ReadsRequestJSON() = %t, want %t", name, got, tt.want)
		}
	}
}

// TestBodyThatIsNotItsJSON checks a body that claims to be JSON and is not
// strict JSON, which only an earlier Policy can have written: it cannot
// decide, whatever the rule makes of a null body, inline and as a bundle. A
// null body, an empty one or one of another media type, is the rule's to
// judge.
func TestBodyThatIsNotItsJSON(t *testing.T) {
	// Each of the modules admits a request whose body it reads as null.
	for name, module := range map[string]string{
		"a deny rule":         "package ruralz\ndefault allow := false\nallow if not deny\ndeny if input.request.body.role == \"admin\"",
		"a rule without body": "package ruralz\nallow if input.request.body == null",
	} {
		for kind, e := range map[string]func(rec *decisions) filter.BuildEnv{
			"inline": func(rec *decisions) filter.BuildEnv { return env(t, module, nil, bodyOnly, rec) },
			"bundle": func(rec *decisions) filter.BuildEnv { return bundleEnv(t, module, true, rec) },
		} {
			t.Run(name+"/"+kind, func(t *testing.T) {
				rec := &decisions{}
				f := build(t, Factory{}, e(rec))
				v := vars(t)
				v.Request.Body = nil
				if res := f.Handle(t.Context(), phase.OnRequestBody, exchange(v, nil)); res.Outcome != filter.Continue || rec.allows != 1 {
					t.Fatalf("null body: %+v, want an allow", res)
				}
				res := f.Handle(t.Context(), phase.OnRequestBody, exchange(v, &filtertest.Message{DecodedErr: filter.ErrInvalidJSON}))
				if res.Outcome != filter.CannotDecide || res.Code != "RZ-AUTH-015" || !errors.Is(res.Err, filter.ErrInvalidJSON) {
					t.Errorf("result %+v, want cannot decide, RZ-AUTH-015", res)
				}
				if rec.allows != 1 || !slices.Equal(rec.denies, []string{"RZ-AUTH-015"}) {
					t.Errorf("%d allows, denials %v, want the refusal counted", rec.allows, rec.denies)
				}
			})
		}
	}
}

// TestEvaluationErrorCannotDecide checks strict built-in errors: a
// built-in's error cannot decide, 403 RZ-AUTH-015, its text free of the
// input.
func TestEvaluationErrorCannotDecide(t *testing.T) {
	rec := &decisions{}
	f := build(t, Factory{}, env(t, "package ruralz\nallow if to_number(input.request.headers[\"x-tenant\"]) > 0", nil, headersOnly, rec))
	res := f.Handle(t.Context(), phase.OnRequestHeaders, exchange(vars(t), nil))
	if res.Outcome != filter.CannotDecide || len(rec.denies) != 1 || rec.denies[0] != "RZ-AUTH-015" {
		t.Fatalf("result %+v, decisions %+v, want 403 RZ-AUTH-015", res, rec)
	}
	var ee *evalError
	if !errors.As(res.Err, &ee) || ee.ErrorType() != errTypeEval {
		t.Errorf("error %v, want a rego_error", res.Err)
	}
	if strings.Contains(res.Err.Error(), "acme") {
		t.Errorf("error %q quotes the input", res.Err)
	}
}

// endlessModule is Rego whose evaluation goes on for days, and calls no built-in after the
// first one.
const endlessModule = `package ruralz
allow if {
	all := numbers.range(1, 10000)
	x := all[_]
	y := all[_]
	z := all[_]
	[x, y, z] = [0, 0, 0]
}`

// TestDeadlineFollowsTheClock checks that the deadline is one of the
// Node's clock: while it stands still, an evaluation decides however long
// the machine takes for it, and once 5 ms of it passed, one that never ends
// cannot decide.
func TestDeadlineFollowsTheClock(t *testing.T) {
	clk := standing()
	slow := build(t, Factory{Clock: clk}, env(t, "package ruralz\nallow if count(numbers.range(1, 20000)) == 20000", nil, headersOnly, &decisions{}))
	if res := slow.Handle(t.Context(), phase.OnRequestHeaders, exchange(vars(t), nil)); res.Outcome != filter.Continue {
		t.Errorf("a slow evaluation = %+v, want its decision", res)
	}
	if n := clk.Pending(); n != 0 {
		t.Errorf("%d timers left after the decision", n)
	}

	endless := build(t, Factory{Clock: clk}, env(t, endlessModule, nil, headersOnly, &decisions{}))
	done := make(chan filter.Result, 1)
	go func() { done <- endless.Handle(t.Context(), phase.OnRequestHeaders, exchange(vars(t), nil)) }()
	for clk.Pending() == 0 {
		time.Sleep(time.Millisecond)
	}
	clk.Advance(Deadline)
	res := <-done
	var ee *evalError
	if res.Outcome != filter.CannotDecide || !errors.As(res.Err, &ee) || ee.ErrorType() != errTypeDeadline {
		t.Errorf("an evaluation past the deadline = %+v, want one that cannot decide", res)
	}
}

// TestCancelledEvaluationStops checks that topdown stops at the deadline:
// a query that would run for a very long time returns a deadline error,
// never a decision, once its context ends.
func TestCancelledEvaluationStops(t *testing.T) {
	rec := &decisions{}
	f := build(t, Factory{Deadline: time.Hour}, env(t, endlessModule, nil, headersOnly, rec))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	res := f.Handle(ctx, phase.OnRequestHeaders, exchange(vars(t), nil))
	var ee *evalError
	if res.Outcome != filter.CannotDecide || !errors.As(res.Err, &ee) || ee.ErrorType() != errTypeDeadline {
		t.Fatalf("result %+v, want a deadline that cannot decide", res)
	}
	if f.deadline != time.Hour {
		t.Errorf("deadline %v, want the Factory's", f.deadline)
	}
	if d := build(t, Factory{}, env(t, "package ruralz\nallow := true", nil, headersOnly, nil)).deadline; d != Deadline {
		t.Errorf("default deadline %v, want %v", d, Deadline)
	}
}

// TestPreparedQueryShared checks that one engine and query prepare once
// per snapshot and carry over to the next, and that another query
// prepares anew.
func TestPreparedQueryShared(t *testing.T) {
	e := env(t, "package ruralz\nallow := true\nother := false", nil, headersOnly, nil)
	a := build(t, Factory{}, e)
	b := build(t, Factory{}, e)
	if a.query != b.query {
		t.Error("two Policies of one engine and query prepared twice in one snapshot")
	}
	next := e
	next.Shared, next.Previous = &memo{}, a
	if c := build(t, Factory{}, next); c.query != a.query {
		t.Error("the next snapshot did not carry the prepared query over")
	}
	other := e
	other.Config = &v1alpha1.AuthzOPAConfig{Module: "package ruralz\nallow := true\nother := false", Query: "data.ruralz.other"}
	if d := build(t, Factory{}, other); d.query == a.query {
		t.Error("another query shares the prepared query")
	}
}

// TestBuildRefusals covers Build's refusals and its inline fallback.
func TestBuildRefusals(t *testing.T) {
	good := env(t, "package ruralz\nallow := true", nil, headersOnly, nil)
	for _, tt := range []struct {
		name string
		edit func(e *filter.BuildEnv)
		code string
		is   error
	}{
		{"other config", func(e *filter.BuildEnv) { e.Config = &v1alpha1.AuthzCELConfig{} }, CodeConfig, nil},
		{"query into input", func(e *filter.BuildEnv) {
			e.Config = &v1alpha1.AuthzOPAConfig{Module: "package ruralz\nallow := true", Query: "input.x"}
		}, CodeConfig, nil},
		{"upstream scope", func(e *filter.BuildEnv) { e.Scope = phase.ScopeUpstream }, CodeScope, nil},
		{"no decision phase", func(e *filter.BuildEnv) { e.Phases = phase.Set(1 << phase.OnResponse) }, CodeScope, nil},
		{"module and bundle", func(e *filter.BuildEnv) {
			e.Config = &v1alpha1.AuthzOPAConfig{Module: "package a", Bundle: "r.example/p@sha256:" + strings.Repeat("a", 64), Query: "data.a"}
		}, CodeConfig, nil},
		{"bundle without its engine", func(e *filter.BuildEnv) {
			e.Config, e.Engine = &v1alpha1.AuthzOPAConfig{Bundle: "r.example/p@sha256:" + strings.Repeat("a", 64), Query: "data.a"}, nil
		}, "", ErrNoEngine},
		{"inline module that does not compile", func(e *filter.BuildEnv) {
			e.Config, e.Engine = &v1alpha1.AuthzOPAConfig{Module: "package a\nallow if http.send({})", Query: "data.a.allow"}, nil
		}, hub.CodeEngineCompile, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := good
			tt.edit(&e)
			_, err := (Factory{}).Build(t.Context(), e)
			if err == nil {
				t.Fatal("Build succeeded")
			}
			if tt.is != nil && !errors.Is(err, tt.is) {
				t.Errorf("Build = %v, want %v", err, tt.is)
			}
			if tt.code != "" {
				if code, _ := errcode.CodeOf(err); code != tt.code {
					t.Errorf("Build = %v, want %s", err, tt.code)
				}
			}
		})
	}
	// Without stage J's engine, an inline module compiles in Build.
	e := good
	e.Engine = nil
	if _, err := (Factory{}).Build(t.Context(), e); err != nil {
		t.Errorf("Build without the engine of an inline module: %v", err)
	}
}

// TestStore covers the read-only data store: reads by object key and
// array index, not found past the document, and refused writes.
func TestStore(t *testing.T) {
	v, err := ast.InterfaceToValue(map[string]any{"acl": map[string]any{"gold": []any{"acme", "beta"}}})
	if err != nil {
		t.Fatal(err)
	}
	s := newStore(v.(ast.Object))
	ctx := t.Context()
	txn, err := s.NewTransaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Read(ctx, txn, storage.Path{"acl", "gold", "1"})
	if err != nil || got.(ast.String) != "beta" {
		t.Errorf("Read(acl.gold[1]) = %v, %v", got, err)
	}
	for _, p := range []storage.Path{{"nope"}, {"acl", "gold", "2"}, {"acl", "gold", "01"}, {"acl", "gold", "0", "x"}} {
		if _, err := s.Read(ctx, txn, p); !storage.IsNotFound(err) {
			t.Errorf("Read(%v) = %v, want not found", p, err)
		}
	}
	if _, err := s.NewTransaction(ctx, storage.TransactionParams{Write: true}); err == nil {
		t.Error("a write transaction opened")
	}
	if err := s.Write(ctx, txn, storage.AddOp, storage.Path{"x"}, 1); err == nil {
		t.Error("a write succeeded")
	}
	if err := s.Truncate(ctx, txn, storage.TransactionParams{}, nil); err == nil {
		t.Error("Truncate succeeded")
	}
	if err := s.Commit(ctx, txn); err != nil {
		t.Error(err)
	}
	// The data reaches the query.
	f := build(t, Factory{}, env(t, "package ruralz\nallow if input.consumer.name in data.acl.gold",
		map[string]any{"acl": map[string]any{"gold": []any{"acme"}}}, headersOnly, nil))
	if res := f.Handle(t.Context(), phase.OnRequestHeaders, exchange(vars(t), nil)); res.Outcome != filter.Continue {
		t.Errorf("result %+v, want an allow by data", res)
	}
}

// TestRedact checks that an OPA error keeps its code and location only.
func TestRedact(t *testing.T) {
	err := redact(&topdown.Error{Code: topdown.BuiltinErr, Message: "to_number: invalid syntax: secret-value", Location: ast.NewLocation(nil, "module", 3, 9)})
	if strings.Contains(err.Error(), "secret-value") || !strings.Contains(err.Error(), topdown.BuiltinErr) {
		t.Errorf("redact = %q", err)
	}
	plain := errors.New("context deadline exceeded")
	if !errors.Is(redact(plain), plain) {
		t.Error("redact changed a plain error")
	}
}
