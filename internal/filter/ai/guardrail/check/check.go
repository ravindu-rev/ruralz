// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package check is the offline check of the ai.guardrail Policy type
// (docs/architecture/06-ai-llm-gateway.md "Guardrail hooks";
// docs/architecture/02-configuration-model.md "Registered from feature
// documents"): the rules of its detectors that the schema cannot state,
// which stage H runs in every binary through
// internal/filter/builtin/checks.Table(), and which Problem gives the
// Filter's Build. The schema holds what is required and exactly one kind per
// detector; the AIProvider that moderates, and its dialect, are rules of
// stage H itself (RZ-CFG-009, RZ-CFG-005). It lives apart from the Filter,
// which calls providers, so checks.Table() links it alone into every binary
// (docs/engineering/02-repository-layout-and-conventions.md "Package
// layers").
package check

import (
	"errors"
	"regexp"
	"regexp/syntax"
	"strconv"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// CodeConfig is RZ-CFG-005, the code of every rule: a config the Filter
// cannot use.
const CodeConfig = "RZ-CFG-005"

// MaxPatternBytes is the size of a detector's pattern (target). The schema
// counts its code points alone.
const MaxPatternBytes = 1 << 10

// finding is one rule a config breaks, at a path under spec.config.
type finding struct {
	path          diag.Path
	message, hint string
}

// findings returns the rules cfg breaks, in config order: per detector, a
// pattern over MaxPatternBytes or that is not valid RE2, an empty phrase of
// a denyList and a moderation without time to run; then an action that
// redacts what a moderation, whose result names no position, finds.
func findings(cfg *v1alpha1.AIGuardrailConfig) []finding {
	var out []finding
	moderated := ""
	for i := range cfg.Detectors {
		d := &cfg.Detectors[i]
		at := func(elems ...diag.PathElem) diag.Path {
			return append(diag.Path{diag.Field("detectors"), diag.Keyed("name", d.Name)}, elems...)
		}
		if d.Pattern != "" {
			if why := patternProblem(d.Pattern); why != "" {
				out = append(out, finding{at(diag.Field("pattern")), "pattern " + why, "write an RE2 expression of at most 1 KiB"})
			}
		}
		for _, phrase := range d.DenyList {
			if phrase == "" {
				out = append(out, finding{at(diag.Field("denyList"), diag.Item(phrase)), "denyList holds an empty phrase, which every text contains", "remove it"})
			}
		}
		if m := d.Moderation; m != nil {
			if m.Timeout != nil && *m.Timeout <= 0 {
				out = append(out, finding{
					at(diag.Field("moderation"), diag.Field("timeout")), "timeout is not above zero, so every moderation call would fail", "write a timeout such as 2s",
				})
			}
			if moderated == "" {
				moderated = d.Name
			}
		}
	}
	if moderated != "" && cfg.Action != nil && *cfg.Action == v1alpha1.GuardrailActionRedact {
		out = append(out, finding{
			diag.Path{diag.Field("action")},
			"action redact cannot redact what detector " + diag.Quote(moderated) + " finds: a moderation names no position",
			"use action block or flag, or a Policy of its own for the moderation",
		})
	}
	return out
}

// patternProblem says why pattern is no detector's pattern, or "".
func patternProblem(pattern string) string {
	if n := len(pattern); n > MaxPatternBytes {
		return "is " + strconv.Itoa(n) + " bytes, more than " + strconv.Itoa(MaxPatternBytes)
	}
	_, err := regexp.Compile(pattern)
	var se *syntax.Error
	switch {
	case err == nil:
		return ""
	case errors.As(err, &se):
		return "is not valid RE2: " + se.Code.String() + ": " + diag.Quote(se.Expr)
	default:
		return "is not valid RE2"
	}
}

// Problem returns the first rule cfg breaks as the RZ-CFG-005 that the
// Filter's Factory refuses it with; nil for a config Check accepts.
func Problem(cfg *v1alpha1.AIGuardrailConfig) error {
	fs := findings(cfg)
	if len(fs) == 0 {
		return nil
	}
	return errcode.Wrap(CodeConfig, errors.New("config."+fs[0].path.String()+": "+fs[0].message))
}

var _ hub.PolicyCheck = Check

// Check is the offline check of an ai.guardrail Policy (a hub.PolicyCheck
// run at stage H by every binary): each rule findings lists is one
// RZ-CFG-005 error at its path under spec.config. A resource whose Config is
// not a decoded AIGuardrailConfig yields nothing.
func Check(r *hub.Resource, loc func(diag.Path) diag.Location, add func(diag.Diagnostic)) {
	if r == nil || add == nil {
		return
	}
	cfg, ok := r.Config.(*v1alpha1.AIGuardrailConfig)
	if !ok || cfg == nil {
		return
	}
	for _, f := range findings(cfg) {
		p := append(diag.Path{diag.Field("spec"), diag.Field("config")}, f.path...)
		var l diag.Location
		if loc != nil {
			l = loc(p)
		}
		add(diag.Diagnostic{
			Code: CodeConfig, Severity: diag.SeverityError, Location: l,
			Resource: r.ResourceID(), Path: p, Message: f.message, Hint: f.hint,
		})
	}
}
