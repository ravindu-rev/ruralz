// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package identity

import (
	"reflect"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests for the compiled Consumer (name, tier, tags, labels, quota names,
// plus the by-name quota map QuotaByName that Consumers.Quota reads) and
// the Revoker hook of a Node without a revocation list (NopRevoker).

func TestCompileConsumer(t *testing.T) {
	tests := []struct {
		name string
		in   *v1alpha1.Consumer
		want wantConsumer
	}{
		{
			name: "full",
			in: &v1alpha1.Consumer{
				Metadata: v1alpha1.ObjectMeta{Name: "partner-beta", Labels: map[string]string{"team": "b2b"}},
				Spec: v1alpha1.ConsumerSpec{
					Tier: "gold",
					Tags: []string{"partner", "eu", "partner"},
					Quotas: []v1alpha1.Quota{
						{Name: "monthly", Unit: v1alpha1.QuotaUnitRequests, Limit: ptr(int64(10))},
						{Name: "daily-tokens", Unit: v1alpha1.QuotaUnitTokens, Limit: ptr(int64(20))},
						{Name: "monthly-cost", Unit: v1alpha1.QuotaUnitCurrency, Currency: "USD", Amount: ptr(v1alpha1.Decimal("500"))},
					},
				},
			},
			want: wantConsumer{
				name: "partner-beta", tier: "gold",
				tags: []string{"eu", "partner"}, labels: map[string]string{"team": "b2b"},
				quotas: []string{"daily-tokens", "monthly", "monthly-cost"},
				quotaByName: map[string]v1alpha1.Quota{
					"monthly":      {Name: "monthly", Unit: v1alpha1.QuotaUnitRequests, Limit: ptr(int64(10))},
					"daily-tokens": {Name: "daily-tokens", Unit: v1alpha1.QuotaUnitTokens, Limit: ptr(int64(20))},
					"monthly-cost": {Name: "monthly-cost", Unit: v1alpha1.QuotaUnitCurrency, Currency: "USD", Amount: ptr(v1alpha1.Decimal("500"))},
				},
			},
		},
		{
			name: "duplicate quota name keeps the first",
			in: &v1alpha1.Consumer{
				Metadata: v1alpha1.ObjectMeta{Name: "dup"},
				Spec: v1alpha1.ConsumerSpec{Quotas: []v1alpha1.Quota{
					{Name: "monthly", Unit: v1alpha1.QuotaUnitRequests, Limit: ptr(int64(1))},
					{Name: "monthly", Unit: v1alpha1.QuotaUnitTokens, Limit: ptr(int64(2))},
				}},
			},
			want: wantConsumer{
				name: "dup", tags: []string{}, labels: map[string]string{}, quotas: []string{"monthly"},
				quotaByName: map[string]v1alpha1.Quota{"monthly": {Name: "monthly", Unit: v1alpha1.QuotaUnitRequests, Limit: ptr(int64(1))}},
			},
		},
		{
			name: "empty collections are non-nil, no quota map",
			in:   &v1alpha1.Consumer{Metadata: v1alpha1.ObjectMeta{Name: "anon"}},
			want: wantConsumer{name: "anon", tags: []string{}, labels: map[string]string{}, quotas: []string{}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := CompileConsumer(tt.in)
			got := wantConsumer{name: c.Name, tier: c.Tier, tags: c.Tags, labels: c.Labels, quotas: c.Quotas, quotaByName: c.QuotaByName}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("CompileConsumer = %+v, want %+v", got, tt.want)
			}
			if c.Tags == nil || c.Labels == nil || c.Quotas == nil {
				t.Fatal("nil collection in the compiled view")
			}
		})
	}
}

// ptr returns a pointer to v.
func ptr[T any](v T) *T { return &v }

type wantConsumer struct {
	name, tier  string
	tags        []string
	labels      map[string]string
	quotas      []string
	quotaByName map[string]v1alpha1.Quota
}

// The view never aliases the Bundle: editing the source after compile
// leaves it unchanged (snapshots are immutable).
func TestCompileConsumerCopies(t *testing.T) {
	src := &v1alpha1.Consumer{
		Metadata: v1alpha1.ObjectMeta{Name: "a", Labels: map[string]string{"k": "v"}},
		Spec: v1alpha1.ConsumerSpec{
			Tags: []string{"b", "a"},
			Quotas: []v1alpha1.Quota{{
				Name: "q", Unit: v1alpha1.QuotaUnitRequests, Limit: ptr(int64(5)),
				Amount: ptr(v1alpha1.Decimal("7")), Window: ptr(v1alpha1.Duration(time.Hour)),
			}},
		},
	}
	c := CompileConsumer(src)
	src.Metadata.Labels["k"] = "changed"
	src.Spec.Tags[0] = "z"
	*src.Spec.Quotas[0].Limit, *src.Spec.Quotas[0].Amount, *src.Spec.Quotas[0].Window = 6, "8", 0
	q := c.QuotaByName["q"]
	if c.Labels["k"] != "v" || c.Tags[0] != "a" || c.Tags[1] != "b" || *q.Limit != 5 || *q.Amount != "7" || *q.Window != v1alpha1.Duration(time.Hour) {
		t.Fatalf("view aliases its source: labels %v tags %v quotas %v", c.Labels, c.Tags, c.QuotaByName)
	}
}

func TestConsumersQuotaMap(t *testing.T) {
	day := v1alpha1.Duration(24 * time.Hour)
	cs := CompileConsumers([]*v1alpha1.Consumer{
		{
			Metadata: v1alpha1.ObjectMeta{Name: "acme"},
			Spec: v1alpha1.ConsumerSpec{Quotas: []v1alpha1.Quota{
				{Name: "daily-tokens", Unit: v1alpha1.QuotaUnitTokens, Limit: ptr(int64(2000000)), Window: &day},
			}},
		},
		nil,
		{Metadata: v1alpha1.ObjectMeta{Name: "acme"}, Spec: v1alpha1.ConsumerSpec{Tier: "duplicate"}},
		{Metadata: v1alpha1.ObjectMeta{Name: "beta"}},
	})
	if cs.Len() != 2 {
		t.Fatalf("Len = %d, want 2", cs.Len())
	}
	if c, ok := cs.Get("acme"); !ok || c.Tier != "" {
		t.Fatalf("Get(acme) = %+v, %v; a duplicate name must keep the first", c, ok)
	}
	if len(cs.Map()) != 2 || cs.Map()["beta"] == nil {
		t.Fatalf("Map = %v", cs.Map())
	}
	tests := []struct {
		consumer, quota string
		ok              bool
		limit           int64
	}{
		{"acme", "daily-tokens", true, 2000000},
		{"acme", "monthly", false, 0},
		{"beta", "daily-tokens", false, 0},
		{"nobody", "daily-tokens", false, 0},
	}
	for _, tt := range tests {
		q, ok := cs.Quota(tt.consumer, tt.quota)
		if ok != tt.ok || (q.Limit == nil) == ok || (ok && *q.Limit != tt.limit) {
			t.Errorf("Quota(%s, %s) = %+v, %v; want limit %d, %v", tt.consumer, tt.quota, q, ok, tt.limit, tt.ok)
		}
		if ok && (q.Window == nil || *q.Window != day || q.Unit != v1alpha1.QuotaUnitTokens) {
			t.Errorf("Quota(%s, %s) = %+v", tt.consumer, tt.quota, q)
		}
		// Quota reads the view's map, which the quota Policies read directly.
		if c, found := cs.Get(tt.consumer); found {
			if vq, vok := c.QuotaByName[tt.quota]; vok != ok || vq != q {
				t.Errorf("view QuotaByName[%s] = %+v, %v; Quota gave %+v, %v", tt.quota, vq, vok, q, ok)
			}
		}
	}
}

// TestConsumerTiers covers what a cost is counted by: the Tiers of the
// Consumers, sorted and each once after the empty one, which is there
// without a Consumer too, and the index of its own Tier in each view, that
// of the first Consumer of a name alone.
func TestConsumerTiers(t *testing.T) {
	consumer := func(name, tier string) *v1alpha1.Consumer {
		return &v1alpha1.Consumer{Metadata: v1alpha1.ObjectMeta{Name: name}, Spec: v1alpha1.ConsumerSpec{Tier: tier}}
	}
	for _, tt := range []struct {
		name  string
		in    []*v1alpha1.Consumer
		tiers []string
		index map[string]int
	}{
		{name: "no Consumer", tiers: []string{""}, index: map[string]int{}},
		{name: "a Consumer without a Tier", in: []*v1alpha1.Consumer{consumer("anon", "")}, tiers: []string{""}, index: map[string]int{"anon": 0}},
		{
			name:  "Tiers of several Consumers",
			in:    []*v1alpha1.Consumer{consumer("a", "gold"), consumer("b", "free"), nil, consumer("c", ""), consumer("d", "gold"), consumer("a", "silver")},
			tiers: []string{"", "free", "gold"}, index: map[string]int{"a": 2, "b": 1, "c": 0, "d": 2},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := CompileConsumers(tt.in)
			if got := s.Tiers(); !reflect.DeepEqual(got, tt.tiers) {
				t.Errorf("Tiers() = %q, want %q", got, tt.tiers)
			}
			index := map[string]int{}
			for name, c := range s.Map() {
				index[name] = c.TierIndex
				if s.Tiers()[c.TierIndex] != c.Tier {
					t.Errorf("Consumer %s has the Tier %q and the index of %q", name, c.Tier, s.Tiers()[c.TierIndex])
				}
			}
			if !reflect.DeepEqual(index, tt.index) {
				t.Errorf("the indexes are %v, want %v", index, tt.index)
			}
		})
	}
}

func TestCompileBundle(t *testing.T) {
	if CompileBundle(nil).Len() != 0 {
		t.Fatal("nil Bundle compiled Consumers")
	}
	b := hub.NewBundle([]*hub.Resource{
		{ID: hub.ID{Kind: v1alpha1.KindConsumer, Name: "b"}, Object: consumer("b")},
		{ID: hub.ID{Kind: v1alpha1.KindConsumer, Name: "a"}, Object: consumer("a")},
		{ID: hub.ID{Kind: v1alpha1.KindRoute, Name: "r"}, Object: &v1alpha1.Route{}},
	})
	cs := CompileBundle(b)
	if cs.Len() != 2 {
		t.Fatalf("Len = %d, want 2", cs.Len())
	}
}

func TestNopRevokerNeverRevokes(t *testing.T) {
	var r Revoker = NopRevoker{}
	if r.RevokedJWT("iss", "kid", "jti", "sub", time.Unix(1_700_000_000, 0)) || r.RevokedKey("iss", "kid") ||
		r.RevokedAPIKey([32]byte{1}) || r.RevokedBasic("u") || r.RevokedCert([]byte{1}, nil) {
		t.Fatal("NopRevoker revoked a credential")
	}
}
