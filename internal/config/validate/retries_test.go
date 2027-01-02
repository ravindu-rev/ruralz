// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestRetryDefaults holds the defaults that the rules of spec.retries read to those of
// the schema, which stage G fills in.
func TestRetryDefaults(t *testing.T) {
	files := readDirs(t, baseDir)
	files["extra.yaml"] = "apiVersion: ruralz/v1beta1\nkind: Upstream\nmetadata: {name: u}\nspec:\n  protocol: http\n" +
		"  endpoints: [{address: \"a.shop.svc:8080\"}]\n  retries: {backoff: {}, budget: {}}\n"
	b, _ := loadFiles(t, files)
	r, _ := b.Get(hub.ID{Kind: v1alpha1.KindUpstream, Name: "u"})
	up, ok := hub.Object[v1alpha1.Upstream](r)
	if !ok {
		t.Fatal("the Bundle has no Upstream u")
	}
	got := up.Spec.Retries
	if *got.Attempts != defaultAttempts || *got.Budget.Percent != defaultBudgetPercent || *got.Budget.Min != defaultBudgetMin {
		t.Errorf("the schema gives %d attempts and a budget of %d%% and %d, want %d, %d%% and %d", *got.Attempts, *got.Budget.Percent, *got.Budget.Min,
			defaultAttempts, defaultBudgetPercent, defaultBudgetMin)
	}
	if base, most := time.Duration(*got.Backoff.Base), time.Duration(*got.Backoff.Max); base != defaultBackoffBase || most != defaultBackoffMax {
		t.Errorf("the schema gives a backoff from %v to %v, want %v to %v", base, most, defaultBackoffBase, defaultBackoffMax)
	}
	if got.HedgeDelay != nil {
		t.Errorf("the schema gives a hedgeDelay of %v, want none", time.Duration(*got.HedgeDelay))
	}
}

// TestHedgedCalls covers the descriptors of a grpc Upstream with hedgeDelay
// (docs/architecture/09-traffic-management-and-resilience.md "Hedging"): a unary method
// with an idempotency level among them is what it hedges. A set that is not at hand is
// judged when it is, and that of an http Upstream says nothing of its requests.
func TestHedgedCalls(t *testing.T) {
	const level = " { option idempotency_level = "
	sets := map[string]*transcode.Shared{}
	for name, methods := range map[string]string{
		"none":   "rpc Get(Cart) returns (Cart); rpc Add(Cart) returns (Cart)" + level + "IDEMPOTENCY_UNKNOWN; }",
		"stream": "rpc Get(Cart) returns (Cart); rpc Watch(Cart) returns (stream Cart)" + level + "NO_SIDE_EFFECTS; } rpc Put(stream Cart) returns (Cart)" + level + "IDEMPOTENT; }",
		"reads":  "rpc Add(Cart) returns (Cart); rpc Get(Cart) returns (Cart)" + level + "NO_SIDE_EFFECTS; }",
		"writes": "rpc Put(Cart) returns (Cart)" + level + "IDEMPOTENT; }",
		"empty":  "",
	} {
		sets[name] = transcode.Share(descriptortest.Parse(t, descriptortest.Source{Name: name + ".proto", Text: `
			syntax = "proto3";
			package shop.v1;
			message Cart { string id = 1; }
			service Carts {` + methods + "}"}))
	}
	const want = "extra.yaml:8:25 error RZ-CFG-005 Upstream/cart spec.retries.hedgeDelay: no unary method in the descriptors declares an idempotency_level, so no call would be hedged " +
		"(give the methods that a server may get twice at the same time an idempotency_level of NO_SIDE_EFFECTS or IDEMPOTENT) (descriptors pinned in extra.yaml:7:23)\n"
	v := newValidator(t, nil)
	for _, tc := range []struct{ name, protocol, set, want string }{
		{"no level", "grpc", "none", want},
		{"a level of streams alone", "grpc", "stream", want},
		{"no method", "grpc", "empty", want},
		{"a method that reads", "grpc", "reads", ""},
		{"a method that writes the same again", "grpc", "writes", ""},
		{"a set that is not at hand", "grpc", "unread", ""},
		{"an http Upstream", "http", "none", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := readDirs(t, baseDir)
			files["extra.yaml"] = strings.TrimPrefix(pinning("cart", tc.protocol, tc.set), "---\n") + "  retries: {hedgeDelay: 80ms}\n"
			b, table := loadFiles(t, files)
			if _, ds := stageH(t, v, b.WithPinned(pinnedSets(b, sets)), table, 2); diagText(t, ds) != tc.want {
				t.Errorf("stage H:\n%s\nwant\n%s", diagText(t, ds), tc.want)
			}
		})
	}
}
