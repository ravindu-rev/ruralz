// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"context"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/ai/provider"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// policy checks a Policy: an authored filterClass the registry refuses
// (RZ-CFG-005), a consumerQuota no Consumer defines with a unit the type
// counts (RZ-CFG-009), the pin of a validation.graphql trustedDocuments
// file (RZ-CFG-005), the dialects of the AIProviders that embed for an
// ai.semantic-cache Policy and moderate for an ai.guardrail one
// (RZ-CFG-005), the Routes of an ai.mcp Policy's tools (mcpTools), and the
// injected offline check of its type.
func (u *unit) policy(ctx context.Context) {
	p, ok := hub.Object[v1alpha1.Policy](u.r)
	if !ok || p == nil {
		return
	}
	if d, bad := u.v.reg.CheckFilterClass(p); bad {
		d.Location = u.f.path(d.Path)
		u.out.add(d)
	}
	if p.Spec.Type == v1alpha1.PolicyTypePlugin {
		u.pluginSecrets(p)
	}
	switch cfg := u.r.Config.(type) {
	case *v1alpha1.QuotaConfig:
		if cfg != nil {
			u.consumerQuota(cfg.ConsumerQuota, v1alpha1.QuotaUnitRequests)
		}
	case *v1alpha1.AITokenBudgetConfig:
		// limits take the place of consumerQuota; the schema holds that a
		// config has one of them.
		if cfg != nil && cfg.ConsumerQuota != "" {
			u.consumerQuota(cfg.ConsumerQuota, v1alpha1.QuotaUnitTokens, v1alpha1.QuotaUnitCurrency)
		}
	case *v1alpha1.ValidationGraphQLConfig:
		if cfg != nil {
			u.pinned(specPath(diag.Field("config"), diag.Field("trustedDocuments")), cfg.TrustedDocuments)
		}
	case *v1alpha1.AISemanticCacheConfig, *v1alpha1.AIGuardrailConfig:
		for _, call := range policyCalls(u.r) {
			if p.Spec.Type == v1alpha1.PolicyTypeAISemanticCache {
				u.dialectServes(call.at, call.provider, "embedding", "openai, gemini, mistral or ollama", provider.Embeds)
			} else {
				u.dialectServes(call.at, call.provider, "moderation", "openai or mistral", provider.Moderates)
			}
		}
	case *v1alpha1.AIMCPConfig:
		if cfg != nil {
			u.mcpTools(ctx, cfg)
		}
	default:
	}
	if u.r.Config != nil {
		u.check(p.Spec.Type)
	}
}

// check runs the injected offline check of the Policy type t on the unit's
// resource: a Policy of the type, or an AIProvider or an Upstream whose
// credentials share its fields.
func (u *unit) check(t v1alpha1.PolicyType) {
	check := u.v.checks[t]
	if check == nil {
		return
	}
	u.w.charge(1)
	check(u.r, u.f.path, func(d diag.Diagnostic) {
		if d.Resource == nil {
			d.Resource = u.r.ResourceID()
		}
		u.out.add(d)
	})
}

// quotaUnits returns the units a Consumer quota can count.
func quotaUnits() []v1alpha1.QuotaUnit {
	return []v1alpha1.QuotaUnit{v1alpha1.QuotaUnitRequests, v1alpha1.QuotaUnitTokens, v1alpha1.QuotaUnitCurrency}
}

// consumerQuota checks that some Consumer defines the quota name with one of
// the units want, requests for quota and tokens or currency for
// ai.token-budget: a missing one is RZ-CFG-009, hinted at the same name
// under another unit, else at the nearest name of a unit in want.
func (u *unit) consumerQuota(name string, want ...v1alpha1.QuotaUnit) {
	hint := ""
	units := make([]string, len(want))
	for i, unit := range want {
		if _, ok := u.ix.quotas[name][unit]; ok {
			return
		}
		units[i] = string(unit)
		if hint == "" {
			hint = u.ix.quotaNames[unit].hint(name)
		}
	}
	var related []diag.Related
	for _, unit := range quotaUnits() {
		if d, ok := u.ix.quotas[name][unit]; ok && !slices.Contains(want, unit) {
			hint = "Consumer " + quote(d.consumer) + " defines " + quote(name) + " with unit " + string(unit)
			related = []diag.Related{{Location: d.loc, Message: "defined in"}}
			break
		}
	}
	u.report(CodeReference, specPath(diag.Field("config"), diag.Field("consumerQuota")),
		"no Consumer defines quota "+quote(name)+" with unit "+strings.Join(units, " or "), hint, related)
}
