// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// ptr returns a pointer to v, as a config holds a field that is set.
func ptr[T any](v T) *T { return &v }

// trustedPin is a pin of trusted documents, and bundleOf the Bundle in which it has
// the documents.
func trustedPin() *v1alpha1.PinnedContent {
	return &v1alpha1.PinnedContent{File: "graphql/trusted.json", Digest: "sha256:" + strings.Repeat("a", 64)}
}

func bundleOf(tb testing.TB, documents ...string) *hub.Bundle {
	tb.Helper()
	m := map[string]string{}
	for _, d := range documents {
		m[gql.Hash(d)] = d
	}
	data, err := json.Marshal(m)
	if err != nil {
		tb.Fatal(err)
	}
	trusted, findings := gql.ParseTrusted(data)
	if findings != nil {
		tb.Fatalf("the trusted documents are wrong: %v", findings)
	}
	return hub.NewBundle(nil).WithPinned(map[hub.PinnedKey]any{
		{Field: hub.PinnedTrustedDocuments, Name: hub.PinnedName(trustedPin())}: trusted,
	})
}

// build returns the Filter of cfg.
func build(tb testing.TB, cfg *v1alpha1.ValidationGraphQLConfig, b *hub.Bundle) *Filter {
	tb.Helper()
	f, err := Factory{}.Build(tb.Context(), filter.BuildEnv{Config: cfg, Bundle: b})
	if err != nil {
		tb.Fatalf("Build: %v", err)
	}
	return f.(*Filter)
}

// operation returns the exchange of a request that the data plane has read.
func operation(tb testing.TB, r *gql.Request, docs gql.Documents) *filtertest.Exchange {
	tb.Helper()
	a, err := gql.Admit(tb.Context(), r, docs)
	if err != nil {
		tb.Fatalf("Admit: %v", err)
	}
	return &filtertest.Exchange{Hdr: http.Header{}, ProtocolV: a}
}

// wantRefusal checks that r answers the request with a GraphQL error of code, and
// returns its message.
func wantRefusal(tb testing.TB, r filter.Result, status int, code string) string {
	tb.Helper()
	if r.Outcome != filter.Respond || r.Response == nil {
		tb.Fatalf("the Filter returns %+v, want an answer", r)
	}
	var result struct {
		Errors []struct {
			Message    string
			Extensions struct{ Code string }
		}
	}
	if err := json.Unmarshal(r.Response.Body, &result); err != nil || len(result.Errors) != 1 {
		tb.Fatalf("the answer is %q, want a result with one error", r.Response.Body)
	}
	recorded := code
	if !strings.HasPrefix(code, "RZ-") {
		recorded = ""
	}
	if got := result.Errors[0].Extensions.Code; r.Response.Status != status || got != code || r.Response.Code != recorded {
		tb.Errorf("the answer is %d with %s, recorded as %q, want %d with %s, recorded as %q", r.Response.Status, got, r.Response.Code, status, code, recorded)
	}
	return result.Errors[0].Message
}

// TestLimits checks each field of the config that bounds an operation, at its
// bound and one over, and the default of each that is left out.
func TestLimits(t *testing.T) {
	nested := func(n int) string { return strings.Repeat("{a", n) + strings.Repeat("}", n) }
	aliased := func(n int) string {
		var b strings.Builder
		for i := range n {
			b.WriteString(" b" + strings.Repeat("x", i) + ":a")
		}
		return "{" + b.String() + "}"
	}
	fields := func(n int) string { return "{" + strings.Repeat("a ", n) + "}" }
	for _, tt := range []struct {
		name     string
		cfg      *v1alpha1.ValidationGraphQLConfig
		at, over string
		want     string // in the message
	}{
		{"maxDepth", &v1alpha1.ValidationGraphQLConfig{MaxDepth: ptr[int32](3)}, nested(3), nested(4), "4 levels deep, over the limit of 3"},
		{"maxDepth by default", nil, nested(12), nested(13), "13 levels deep, over the limit of 12"},
		{"maxAliases", &v1alpha1.ValidationGraphQLConfig{MaxAliases: ptr[int32](2)}, aliased(2), aliased(3), "3 aliases, over the limit of 2"},
		{"maxAliases of 0", &v1alpha1.ValidationGraphQLConfig{MaxAliases: ptr[int32](0)}, "{a}", aliased(1), "1 alias, over the limit of 0"},
		{"maxAliases by default", nil, aliased(30), aliased(31), "31 aliases, over the limit of 30"},
		{"maxFields", &v1alpha1.ValidationGraphQLConfig{MaxFields: ptr[int32](4)}, fields(4), fields(5), "5 fields, over the limit of 4"},
		{"maxFields by default", nil, fields(1000), fields(1001), "1001 fields, over the limit of 1000"},
		{"introspection", &v1alpha1.ValidationGraphQLConfig{Introspection: ptr(false)}, "{__typename}", "{__schema{types{name}}}", "introspection"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := build(t, tt.cfg, nil)
			if r := f.Handle(t.Context(), phase.OnRequestBody, operation(t, &gql.Request{Query: tt.at}, nil)); r.Outcome != filter.Continue {
				t.Errorf("an operation at the limit is answered %q", r.Response.Body)
			}
			r := f.Handle(t.Context(), phase.OnRequestBody, operation(t, &gql.Request{Query: tt.over}, nil))
			if message := wantRefusal(t, r, http.StatusBadRequest, "RZ-RT-033"); !strings.Contains(message, tt.want) {
				t.Errorf("the message is %q, want %q in it", message, tt.want)
			}
		})
	}
	t.Run("introspection by default", func(t *testing.T) {
		if r := build(t, nil, nil).Handle(t.Context(), phase.OnRequestBody, operation(t, &gql.Request{Query: "{__schema{types{name}}}"}, nil)); r.Outcome != filter.Continue {
			t.Errorf("the operation is answered %q", r.Response.Body)
		}
	})
}

// TestDocuments checks which documents run under automaticPersistedQueries and
// trustedDocuments.
func TestDocuments(t *testing.T) {
	const known = "{a}"
	cache := gql.NewCache(1 << 20)
	if err := cache.Register(t.Context(), gql.Hash(known), known); err != nil {
		t.Fatal(err)
	}
	trusted := &v1alpha1.ValidationGraphQLConfig{TrustedDocuments: trustedPin()}
	for _, tt := range []struct {
		name   string
		cfg    *v1alpha1.ValidationGraphQLConfig
		r      gql.Request
		status int // 0 for an operation that runs
		code   string
	}{
		{"a hash", nil, gql.Request{Hash: gql.Hash(known)}, 0, ""},
		{"a hash, on", &v1alpha1.ValidationGraphQLConfig{AutomaticPersistedQueries: ptr(true)}, gql.Request{Hash: gql.Hash(known)}, 0, ""},
		{"a hash, off", &v1alpha1.ValidationGraphQLConfig{AutomaticPersistedQueries: ptr(false)}, gql.Request{Hash: gql.Hash(known)}, http.StatusOK, gql.CodeQueryNotSupported},
		{"a document, off", &v1alpha1.ValidationGraphQLConfig{AutomaticPersistedQueries: ptr(false)}, gql.Request{Query: known}, 0, ""},
		{"a trusted document", trusted, gql.Request{Query: "{t}"}, 0, ""},
		{"a document that is not trusted", trusted, gql.Request{Query: known}, http.StatusBadRequest, "RZ-RT-033"},
		{"a hash of a document that is not trusted", trusted, gql.Request{Hash: gql.Hash(known)}, http.StatusBadRequest, "RZ-RT-033"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := build(t, tt.cfg, bundleOf(t, "{t}")).Handle(t.Context(), phase.OnRequestBody, operation(t, &tt.r, cache))
			if tt.status != 0 {
				wantRefusal(t, r, tt.status, tt.code)
			} else if r.Outcome != filter.Continue {
				t.Errorf("the request is answered %q", r.Response.Body)
			}
		})
	}
}

// TestAnswerMediaType checks that a refusal has the media type which the client
// takes a GraphQL result in, and that no cache keeps it.
func TestAnswerMediaType(t *testing.T) {
	f := build(t, &v1alpha1.ValidationGraphQLConfig{MaxDepth: ptr[int32](1)}, nil)
	for accept, want := range map[string]string{
		"": "application/json", "*/*": "application/json", "application/graphql-response+json": "application/graphql-response+json",
	} {
		x := operation(t, &gql.Request{Query: "{a{b}}"}, nil)
		if accept != "" {
			x.Hdr.Set("Accept", accept)
		}
		r := f.Handle(t.Context(), phase.OnRequestBody, x)
		wantRefusal(t, r, http.StatusBadRequest, "RZ-RT-033")
		if h := r.Response.Header; h.Get("Content-Type") != want || h.Get("Cache-Control") != "no-store" {
			t.Errorf("Accept %q: the answer has the fields %v, want the Content-Type %s and no-store", accept, h, want)
		}
	}
}

// broken is a Checker that fails for a reason of its own.
type broken struct{}

// Check implements graphql.Checker.
func (broken) Check(gql.Rules) error { return errors.New("broken") }

// TestOtherRequests checks what the Filter leaves alone: a Phase without the
// operation, and a request of a Route with a fixed operation, which has none of a
// client. A check that fails for another reason than the operation is not decided.
func TestOtherRequests(t *testing.T) {
	f := build(t, &v1alpha1.ValidationGraphQLConfig{MaxDepth: ptr[int32](1)}, nil)
	deep := operation(t, &gql.Request{Query: "{a{b}}"}, nil)
	for _, p := range []phase.Phase{phase.OnRequestHeaders, phase.OnResponse, phase.OnLog} {
		if r := f.Handle(t.Context(), p, deep); r.Outcome != filter.Continue {
			t.Errorf("the Filter acts in %v: %+v", p, r)
		}
	}
	if r := f.Handle(t.Context(), phase.OnRequestBody, &filtertest.Exchange{Hdr: http.Header{}}); r.Outcome != filter.Continue {
		t.Errorf("a request without an operation of a client is answered: %+v", r)
	}
	if r := f.Handle(t.Context(), phase.OnRequestBody, &filtertest.Exchange{Hdr: http.Header{}, ProtocolV: broken{}}); r.Outcome != filter.CannotDecide || r.Err == nil {
		t.Errorf("a check that fails is %+v, want one that is not decided", r)
	}
}

// TestBuild checks what the Factory makes of a config, and what it refuses.
func TestBuild(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	pinned := &v1alpha1.ValidationGraphQLConfig{TrustedDocuments: trustedPin(), MaxDepth: ptr[int32](5)}
	if rules := build(t, pinned, bundleOf(t, "{a}", "{b}")).Rules(); rules.Trusted == nil || rules.Trusted.Len() != 2 || rules.Limits.MaxDepth != 5 || rules.Limits.MaxAliases != gql.DefaultLimits().MaxAliases {
		t.Errorf("the rules are %+v, want those of the config", rules)
	}
	for _, cfg := range []*v1alpha1.ValidationGraphQLConfig{nil, {}} {
		if rules := build(t, cfg, nil).Rules(); rules != gql.DefaultRules() {
			t.Errorf("the rules of %+v are %+v, want the defaults", cfg, rules)
		}
	}
	for _, tt := range []struct {
		name string
		ctx  context.Context
		env  filter.BuildEnv
		code string // "" for a fault without one
		text string
	}{
		{"a canceled compile", canceled, filter.BuildEnv{Config: &v1alpha1.ValidationGraphQLConfig{}}, "", "canceled"},
		{"the config of another type", t.Context(), filter.BuildEnv{Config: &v1alpha1.ValidationJSONSchemaConfig{}}, CodeConfig, "ValidationJSONSchemaConfig"},
		{"no config", t.Context(), filter.BuildEnv{}, CodeConfig, "<nil>"},
		{"a limit below its least", t.Context(), filter.BuildEnv{Config: &v1alpha1.ValidationGraphQLConfig{MaxFields: ptr[int32](0)}}, CodeConfig, "maxFields"},
		{"trusted documents without a Bundle", t.Context(), filter.BuildEnv{Config: pinned}, "", "trustedDocuments"},
		{"trusted documents that are not at hand", t.Context(), filter.BuildEnv{Config: pinned, Bundle: hub.NewBundle(nil)}, "", "trustedDocuments"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, err := Factory{}.Build(tt.ctx, tt.env)
			if err == nil || f != nil {
				t.Fatalf("Build = %v, %v, want an error", f, err)
			}
			if code, _ := errcode.CodeOf(err); code != tt.code || !strings.Contains(err.Error(), tt.text) {
				t.Errorf("Build = %v, want %q with %q in it", err, tt.code, tt.text)
			}
		})
	}
}
