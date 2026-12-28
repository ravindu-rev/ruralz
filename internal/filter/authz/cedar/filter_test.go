// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package cedar

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/authz/cedar/check"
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

// env returns the BuildEnv of an authz.cedar Policy at Route scope.
func env(tb testing.TB, cfg *v1alpha1.AuthzCedarConfig, phases phase.Set, rec *decisions) filter.BuildEnv {
	tb.Helper()
	ce, fs, err := check.New().Inline(context.Background(), cfg)
	if err != nil || len(fs) > 0 {
		tb.Fatalf("Inline: %+v, %v", fs, err)
	}
	e := filter.BuildEnv{
		Policy: &v1alpha1.Policy{Metadata: v1alpha1.ObjectMeta{Name: "cedar"}, Spec: v1alpha1.PolicySpec{Type: Type}},
		Config: cfg, Scope: phase.ScopeRoute, Phases: phases, Engine: ce,
	}
	if rec != nil {
		e.Metrics = &emit.PolicyMetrics{Auth: rec}
	}
	return e
}

// build builds the Filter of policies, or stops the test.
func build(tb testing.TB, policies string, entities []v1alpha1.CedarEntity, phases phase.Set, rec *decisions) *Filter {
	tb.Helper()
	f, err := Factory{}.Build(context.Background(), env(tb, &v1alpha1.AuthzCedarConfig{Policies: policies, Entities: entities}, phases, rec))
	if err != nil {
		tb.Fatalf("Build: %v", err)
	}
	return f.(*Filter)
}

// vars returns a request of Consumer acme, Tier gold, on Route orders.
func vars(tb testing.TB) *expr.Vars {
	tb.Helper()
	return &expr.Vars{
		Request: &expr.Request{
			Method: "POST", Scheme: "https", Host: "api.shop.example", Path: "/v1/orders/42",
			Header: http.Header{"X-Tenant": {"acme"}},
			Body:   celtest.JSON(tb, `{"amount": 250, "ratio": 0.25, "big": 1.123456, "items": ["a", "b", "a"], "note": null}`),
		},
		Source:   &expr.Source{IP: netip.MustParseAddr("192.0.2.1"), Port: 44321},
		Route:    &expr.Route{Name: "orders"},
		Consumer: &expr.Consumer{Name: "acme", Tier: "gold", Tags: []string{"beta", "eu"}},
		Auth:     &expr.Auth{Method: filter.MethodAPIKey, Claims: celtest.JSON(tb, `{}`)},
	}
}

// handle runs f on v in its decision Phase.
func handle(t *testing.T, f *Filter, v *expr.Vars) filter.Result {
	t.Helper()
	return f.Handle(t.Context(), f.decide, &filtertest.Exchange{VarsV: v, Msg: &filtertest.Message{}})
}

// TestMapping covers the request mapping: principal, action, resource and
// its Route parent, and the context's values.
func TestMapping(t *testing.T) {
	for _, tt := range []struct {
		name, policy string
		edit         func(v *expr.Vars)
		phases       phase.Set
	}{
		{"consumer principal", `permit(principal == Ruralz::Consumer::"acme", action, resource) when { principal.tier == "gold" && principal.tags.contains("eu") };`, nil, headersOnly},
		{"action", `permit(principal, action == Ruralz::Action::"POST", resource);`, nil, headersOnly},
		{"resource and route", `permit(principal, action, resource in Ruralz::Route::"orders") when { resource == Ruralz::Path::"/v1/orders/42" };`, nil, headersOnly},
		{"subject principal", `permit(principal == Ruralz::Subject::"https://idp.example#u1", action, resource);`, func(v *expr.Vars) {
			v.Consumer = nil
			v.Auth = &expr.Auth{Method: filter.MethodJWT, Claims: celtest.JSON(t, `{"iss": "https://idp.example", "sub": "u1"}`)}
		}, headersOnly},
		{"anonymous principal", `permit(principal == Ruralz::Anonymous::"", action, resource);`, func(v *expr.Vars) { v.Consumer, v.Auth = nil, nil }, headersOnly},
		{"tier unset is absent", `permit(principal, action, resource) unless { principal has tier };`, func(v *expr.Vars) {
			v.Consumer = &expr.Consumer{Name: "acme"}
		}, headersOnly},
		{"ip", `permit(principal, action, resource) when { context.source.ip.isInRange(ip("192.0.2.0/24")) };`, nil, headersOnly},
		{"headers", `permit(principal, action, resource) when { context.request.headers["x-tenant"] == "acme" };`, nil, headersOnly},
		{"long", `permit(principal, action, resource) when { context.request.body.amount == 250 };`, nil, bodyOnly},
		{"decimal", `permit(principal, action, resource) when { context.request.body.ratio == decimal("0.25") };`, nil, bodyOnly},
		{"string past four digits", `permit(principal, action, resource) when { context.request.body.big == "1.123456" };`, nil, bodyOnly},
		{"set", `permit(principal, action, resource) when { context.request.body.items == ["b", "a"] };`, nil, bodyOnly},
		{"null absent", `permit(principal, action, resource) unless { context.request.body has note };`, nil, bodyOnly},
		{"claims absent without jwt", `permit(principal, action, resource) when { context.auth.method == "api-key" };`, nil, headersOnly},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := &decisions{}
			v := vars(t)
			if tt.edit != nil {
				tt.edit(v)
			}
			f := build(t, tt.policy, nil, tt.phases, rec)
			if res := handle(t, f, v); res.Outcome != filter.Continue || rec.allows != 1 {
				t.Errorf("result %+v, decisions %+v, want an allow", res, rec)
			}
		})
	}
}

// TestDeclaredEntities checks the merge with declared entities: the
// principal takes a declared Consumer's parents, closed over its
// ancestors, and the request's attributes override declared ones; the
// resource takes its Route's ancestors.
func TestDeclaredEntities(t *testing.T) {
	entities := []v1alpha1.CedarEntity{
		{
			UID: v1alpha1.CedarEntityUID{Type: "Ruralz::Consumer", ID: "acme"}, Attrs: map[string]any{"tier": "bronze", "region": "eu"},
			Parents: []v1alpha1.CedarEntityUID{{Type: "Group", ID: "gold"}},
		},
		{UID: v1alpha1.CedarEntityUID{Type: "Group", ID: "gold"}, Parents: []v1alpha1.CedarEntityUID{{Type: "Group", ID: "customers"}}},
		{UID: v1alpha1.CedarEntityUID{Type: "Ruralz::Route", ID: "orders"}, Parents: []v1alpha1.CedarEntityUID{{Type: "Area", ID: "shop"}}},
	}
	policy := `permit(principal in Group::"customers", action, resource in Area::"shop")
when { principal.tier == "gold" && principal.region == "eu" };`
	rec := &decisions{}
	f := build(t, policy, entities, headersOnly, rec)
	if res := handle(t, f, vars(t)); res.Outcome != filter.Continue || rec.allows != 1 {
		t.Errorf("result %+v, decisions %+v, want an allow", res, rec)
	}
}

// TestDeny checks a deny: 403 RZ-AUTH-012, counted.
func TestDeny(t *testing.T) {
	rec := &decisions{}
	f := build(t, `permit(principal, action == Ruralz::Action::"GET", resource);`, nil, headersOnly, rec)
	res := handle(t, f, vars(t))
	if res.Outcome != filter.Respond || len(rec.denies) != 1 || rec.denies[0] != CodeDenied {
		t.Errorf("result %+v, decisions %+v, want 403 RZ-AUTH-012", res, rec)
	}
}

// TestPolicyErrorCannotDecide checks that a policy error cannot decide,
// even one an allow beside it would hide: 403 RZ-AUTH-015, naming the
// policy and position only.
func TestPolicyErrorCannotDecide(t *testing.T) {
	rec := &decisions{}
	f := build(t, `permit(principal, action, resource);
forbid(principal, action, resource) when { context.request.headers.missing == "x" };`, nil, headersOnly, rec)
	res := handle(t, f, vars(t))
	if res.Outcome != filter.CannotDecide || len(rec.denies) != 1 || rec.denies[0] != "RZ-AUTH-015" {
		t.Fatalf("result %+v, decisions %+v, want 403 RZ-AUTH-015", res, rec)
	}
	var ee *evalError
	if !errors.As(res.Err, &ee) || ee.ErrorType() != errTypePolicy || !strings.Contains(res.Err.Error(), "policies:1") {
		t.Errorf("error %v, want a cedar_error naming policies:1", res.Err)
	}
}

// TestBodyPhase checks policies that read the body: refused where the
// body is not available, deciding in onRequestBody, and answering a body
// gate failure before the authorizer.
func TestBodyPhase(t *testing.T) {
	policy := `permit(principal, action, resource) when { context.request.body.amount < 1000 };`
	_, err := Factory{}.Build(t.Context(), env(t, &v1alpha1.AuthzCedarConfig{Policies: policy}, headersOnly, nil))
	if code, _ := errcode.CodeOf(err); code != hub.CodeEngineCompile {
		t.Fatalf("Build in onRequestHeaders = %v, want RZ-CFG-053", err)
	}
	f := build(t, policy, nil, bodyOnly, nil)
	if res := f.Handle(t.Context(), phase.OnRequestHeaders, &filtertest.Exchange{VarsV: vars(t), Msg: &filtertest.Message{}}); res.Outcome != filter.Continue {
		t.Errorf("onRequestHeaders result %+v, want Next", res)
	}
	for _, gate := range []error{filter.ErrTooLarge, filter.ErrBudget} {
		res := f.Handle(t.Context(), phase.OnRequestBody, &filtertest.Exchange{VarsV: vars(t), Msg: &filtertest.Message{DecodedErr: gate}})
		if res.Outcome != filter.CannotDecide || !errors.Is(res.Err, gate) {
			t.Errorf("gate %v: result %+v", gate, res)
		}
	}
}

// buildBundle builds the Filter of policies that came as a policy artifact,
// with readsBody as the config declares it, subscribed to the Phases the
// registry gives it for that.
func buildBundle(tb testing.TB, policies string, readsBody bool, rec *decisions) *Filter {
	tb.Helper()
	cfg := &v1alpha1.AuthzCedarConfig{Bundle: "registry.example/p@sha256:" + strings.Repeat("a", 64), ReadsBody: &readsBody}
	ce, fs, err := check.New().Artifact(context.Background(), cfg, []hub.PolicyLayer{{MediaType: hub.MediaTypeCedar, Title: "p.cedar", Data: []byte(policies)}})
	if err != nil || len(fs) > 0 {
		tb.Fatalf("Artifact: %+v, %v", fs, err)
	}
	phases := headersOnly
	if readsBody {
		phases = bodyOnly
	}
	e := env(tb, &v1alpha1.AuthzCedarConfig{Policies: "permit(principal, action, resource);"}, phases, rec)
	e.Config, e.Engine = cfg, ce
	f, err := Factory{}.Build(context.Background(), e)
	if err != nil {
		tb.Fatalf("Build: %v", err)
	}
	return f.(*Filter)
}

// TestReadsRequestJSON checks what the Filter says of itself to the snapshot
// compiler: it reads the JSON of the request body when an inline policy may,
// or when the config declares it of a bundle, whatever the bundle then does.
func TestReadsRequestJSON(t *testing.T) {
	const reads, head = `permit(principal, action, resource) when { context.request.body.ok };`, `permit(principal, action, resource);`
	for name, tt := range map[string]struct {
		f    *Filter
		want bool
	}{
		"inline policy that reads it":        {build(t, reads, nil, bodyOnly, nil), true},
		"inline policy that does not":        {build(t, head, nil, headersOnly, nil), false},
		"bundle that declares it":            {buildBundle(t, reads, true, nil), true},
		"bundle that declares it needlessly": {buildBundle(t, head, true, nil), true},
		"bundle that does not":               {buildBundle(t, head, false, nil), false},
	} {
		if got := tt.f.ReadsRequestJSON(); got != tt.want {
			t.Errorf("%s: ReadsRequestJSON() = %t, want %t", name, got, tt.want)
		}
	}
}

// TestBodyThatIsNotItsJSON checks a body that claims to be JSON and is not
// strict JSON, which only an earlier Policy can have written: it cannot
// decide, although the policies would admit a request without a body
// attribute, inline and as a bundle. An empty body, or one of another media
// type, is an absent attribute, the policies' to judge.
func TestBodyThatIsNotItsJSON(t *testing.T) {
	const policies = `permit(principal, action, resource);
forbid(principal, action, resource) when { context.request has body && context.request.body.role == "admin" };`
	for kind, build := range map[string]func(rec *decisions) *Filter{
		"inline": func(rec *decisions) *Filter { return build(t, policies, nil, bodyOnly, rec) },
		"bundle": func(rec *decisions) *Filter { return buildBundle(t, policies, true, rec) },
	} {
		t.Run(kind, func(t *testing.T) {
			rec := &decisions{}
			f := build(rec)
			v := vars(t)
			v.Request.Body = nil
			if res := f.Handle(t.Context(), phase.OnRequestBody, &filtertest.Exchange{VarsV: v, Msg: &filtertest.Message{}}); res.Outcome != filter.Continue || rec.allows != 1 {
				t.Fatalf("absent body: %+v, want an allow", res)
			}
			res := f.Handle(t.Context(), phase.OnRequestBody, &filtertest.Exchange{VarsV: v, Msg: &filtertest.Message{DecodedErr: filter.ErrInvalidJSON}})
			if res.Outcome != filter.CannotDecide || res.Code != "RZ-AUTH-015" || !errors.Is(res.Err, filter.ErrInvalidJSON) {
				t.Errorf("result %+v, want cannot decide, RZ-AUTH-015", res)
			}
			if rec.allows != 1 || !slices.Equal(rec.denies, []string{"RZ-AUTH-015"}) {
				t.Errorf("%d allows, denials %v, want the refusal counted", rec.allows, rec.denies)
			}
		})
	}
}

// TestBuildRefusals covers Build's refusals and its inline fallback.
func TestBuildRefusals(t *testing.T) {
	good := env(t, &v1alpha1.AuthzCedarConfig{Policies: "permit(principal, action, resource);"}, headersOnly, nil)
	for _, tt := range []struct {
		name string
		edit func(e *filter.BuildEnv)
		code string
		is   error
	}{
		{"other config", func(e *filter.BuildEnv) { e.Config = &v1alpha1.AuthzCELConfig{} }, CodeConfig, nil},
		{"upstream scope", func(e *filter.BuildEnv) { e.Scope = phase.ScopeUpstream }, CodeScope, nil},
		{"policies and bundle", func(e *filter.BuildEnv) {
			e.Config = &v1alpha1.AuthzCedarConfig{Policies: "permit(principal, action, resource);", Bundle: "r.example/p@sha256:" + strings.Repeat("a", 64)}
		}, CodeConfig, nil},
		{"bundle without its engine", func(e *filter.BuildEnv) {
			e.Config, e.Engine = &v1alpha1.AuthzCedarConfig{Bundle: "r.example/p@sha256:" + strings.Repeat("a", 64)}, nil
		}, "", ErrNoEngine},
		{"inline text that does not parse", func(e *filter.BuildEnv) {
			e.Config, e.Engine = &v1alpha1.AuthzCedarConfig{Policies: "permit("}, nil
		}, hub.CodeEngineCompile, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := good
			tt.edit(&e)
			_, err := Factory{}.Build(t.Context(), e)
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
	e := good
	e.Engine = nil
	if _, err := (Factory{}).Build(t.Context(), e); err != nil {
		t.Errorf("Build without the engine of inline policies: %v", err)
	}
}

// TestNumber covers the number mapping.
func TestNumber(t *testing.T) {
	dec := func(s string) types.Value {
		d, err := types.ParseDecimal(s)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	for _, tt := range []struct {
		in   string
		want types.Value
	}{
		{"7", types.Long(7)},
		{"-9223372036854775808", types.Long(-9223372036854775808)},
		{"9223372036854775808", types.String("9223372036854775808")},
		{"1.5", dec("1.5")},
		{"-0.0001", dec("-0.0001")},
		{"0.00001", types.String("0.00001")},
		{"1e3", types.String("1e3")},
		{"1.0e3", types.String("1.0e3")},
	} {
		if got := number(tt.in); !got.Equal(tt.want) {
			t.Errorf("number(%s) = %v, want %v", tt.in, got, tt.want)
		}
	}
	if v, ok := valueOf(json.Number("2")); !ok || !v.Equal(types.Long(2)) {
		t.Errorf("the value of 2 is %v, %v", v, ok)
	}
	if _, ok := valueOf(nil); ok {
		t.Error("null maps to a value")
	}
}
