// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package check is the offline check of the ai.semantic-cache Policy type
// (docs/architecture/06-ai-llm-gateway.md "Semantic Cache";
// docs/architecture/02-configuration-model.md "Registered from feature
// documents"): the rule of its config that the schema cannot state, which
// stage H runs in every binary through
// internal/filter/builtin/checks.Table(), and which Problem gives the
// Filter's Build. The schema holds the least dimensions and what is
// required; the AIProvider that embeds, and its dialect, are rules of stage
// H itself (RZ-CFG-009, RZ-CFG-005). It lives apart from the Filter, which
// reaches the State Store, so checks.Table() links it alone into every
// binary (docs/engineering/02-repository-layout-and-conventions.md "Package
// layers").
package check

import (
	"errors"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// CodeConfig is RZ-CFG-005: a config the Filter cannot use.
const CodeConfig = "RZ-CFG-005"

// messageTimeout is the message of a timeout that ends every embedding call
// before it starts.
const messageTimeout = "embedding.timeout is not above zero, so every embedding call would fail"

// timeoutPath is the path of the timeout under spec.config.
func timeoutPath() diag.Path { return diag.Path{diag.Field("embedding"), diag.Field("timeout")} }

// timesOut reports a config whose embedding call has no time to run. An
// absent timeout is the default of the schema.
func timesOut(cfg *v1alpha1.AISemanticCacheConfig) bool {
	return cfg.Embedding.Timeout != nil && *cfg.Embedding.Timeout <= 0
}

// Problem returns the rule cfg breaks as the RZ-CFG-005 that the Filter's
// Factory refuses it with; nil for a config Check accepts.
func Problem(cfg *v1alpha1.AISemanticCacheConfig) error {
	if !timesOut(cfg) {
		return nil
	}
	return errcode.Wrap(CodeConfig, errors.New("config."+messageTimeout))
}

var _ hub.PolicyCheck = Check

// Check is the offline check of an ai.semantic-cache Policy (a
// hub.PolicyCheck run at stage H by every binary): an embedding.timeout of
// zero is RZ-CFG-005 at its path under spec.config. A resource whose Config
// is not a decoded AISemanticCacheConfig yields nothing.
func Check(r *hub.Resource, loc func(diag.Path) diag.Location, add func(diag.Diagnostic)) {
	if r == nil || add == nil {
		return
	}
	cfg, ok := r.Config.(*v1alpha1.AISemanticCacheConfig)
	if !ok || cfg == nil || !timesOut(cfg) {
		return
	}
	p := append(diag.Path{diag.Field("spec"), diag.Field("config")}, timeoutPath()...)
	var l diag.Location
	if loc != nil {
		l = loc(p)
	}
	add(diag.Diagnostic{
		Code: CodeConfig, Severity: diag.SeverityError, Location: l,
		Resource: r.ResourceID(), Path: p, Message: messageTimeout, Hint: "write a timeout such as 2s",
	})
}
