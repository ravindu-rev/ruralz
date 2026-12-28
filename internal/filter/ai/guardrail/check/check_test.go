// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package check

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// check returns what Check reports on cfg, as "<path>: <message>".
func check(t *testing.T, cfg any) []string {
	t.Helper()
	r := &hub.Resource{ID: hub.ID{Kind: v1alpha1.KindPolicy, Name: "guard"}, Config: cfg}
	var out []string
	Check(r, func(p diag.Path) diag.Location { return diag.Location{File: p.String()} }, func(d diag.Diagnostic) {
		if d.Code != CodeConfig || d.Severity != diag.SeverityError || d.Location.File != d.Path.String() || d.Resource == nil || d.Resource.Name != "guard" {
			t.Errorf("Check reported %+v, want an %s error at its own path", d, CodeConfig)
		}
		out = append(out, strings.TrimPrefix(d.Path.String(), "spec.config.")+": "+d.Message)
	})
	return out
}

// TestCheck: every rule of a detector the schema cannot state is reported
// at its own field: a pattern over 1 KiB in bytes or that RE2 refuses, an
// empty phrase of a denyList and a moderation without time to run; and
// action redact beside a moderation, whose result has no position.
func TestCheck(t *testing.T) {
	pattern := func(name, p string) v1alpha1.GuardrailDetector {
		return v1alpha1.GuardrailDetector{Name: name, Pattern: p}
	}
	phrases := func(name string, list ...string) v1alpha1.GuardrailDetector {
		return v1alpha1.GuardrailDetector{Name: name, DenyList: list}
	}
	moderation := func(name string, timeout ...time.Duration) v1alpha1.GuardrailDetector {
		m := &v1alpha1.GuardrailModeration{Provider: "openai", Model: "omni-moderation-latest"}
		for _, d := range timeout {
			v := v1alpha1.Duration(d)
			m.Timeout = &v
		}
		return v1alpha1.GuardrailDetector{Name: name, Moderation: m}
	}
	const redact, block, flag = v1alpha1.GuardrailActionRedact, v1alpha1.GuardrailActionBlock, v1alpha1.GuardrailActionFlag
	tests := []struct {
		name      string
		action    v1alpha1.GuardrailAction
		detectors []v1alpha1.GuardrailDetector
		want      []string
	}{
		{"one of each kind", "", []v1alpha1.GuardrailDetector{pattern("card", `\b\d{16}\b`), phrases("names", "Project X", "é"), moderation("mod")}, nil},
		{"redact what has a position", redact, []v1alpha1.GuardrailDetector{pattern("card", `\d+`), phrases("names", "x")}, nil},
		{"block beside a moderation", block, []v1alpha1.GuardrailDetector{moderation("mod", time.Second)}, nil},
		{"flag beside a moderation", flag, []v1alpha1.GuardrailDetector{moderation("mod", time.Second)}, nil},
		{"pattern of 1 KiB", "", []v1alpha1.GuardrailDetector{pattern("long", strings.Repeat("a", MaxPatternBytes))}, nil},
		{"pattern of 1 KiB of code points in 2 KiB", "", []v1alpha1.GuardrailDetector{pattern("long", strings.Repeat("é", MaxPatternBytes))}, []string{
			"detectors[name=long].pattern: pattern is 2048 bytes, more than 1024",
		}},
		{"pattern with a lookahead", "", []v1alpha1.GuardrailDetector{pattern("ahead", `(?=x)y`)}, []string{
			"detectors[name=ahead].pattern: pattern is not valid RE2: invalid or unsupported Perl syntax: \"(?=\"",
		}},
		{"pattern with a backreference", "", []v1alpha1.GuardrailDetector{pattern("back", `(a)\1`)}, []string{
			"detectors[name=back].pattern: pattern is not valid RE2: invalid escape sequence: \"\\\\1\"",
		}},
		{"pattern RE2 does not repeat so often", "", []v1alpha1.GuardrailDetector{pattern("many", `a{1001}`)}, []string{
			"detectors[name=many].pattern: pattern is not valid RE2: invalid repeat count: \"{1001}\"",
		}},
		{"empty phrase", "", []v1alpha1.GuardrailDetector{phrases("names", "x", "")}, []string{
			`detectors[name=names].denyList[item=""]: denyList holds an empty phrase, which every text contains`,
		}},
		{"moderation without time", "", []v1alpha1.GuardrailDetector{moderation("mod", 0)}, []string{
			"detectors[name=mod].moderation.timeout: timeout is not above zero, so every moderation call would fail",
		}},
		{"redact beside a moderation", redact, []v1alpha1.GuardrailDetector{pattern("card", `\d+`), moderation("mod"), moderation("second")}, []string{
			`action: action redact cannot redact what detector "mod" finds: a moderation names no position`,
		}},
		{"every finding in order", redact, []v1alpha1.GuardrailDetector{pattern("a", "("), phrases("b", ""), moderation("c", 0)}, []string{
			"detectors[name=a].pattern: pattern is not valid RE2: missing closing ): \"(\"",
			`detectors[name=b].denyList[item=""]: denyList holds an empty phrase, which every text contains`,
			"detectors[name=c].moderation.timeout: timeout is not above zero, so every moderation call would fail",
			`action: action redact cannot redact what detector "c" finds: a moderation names no position`,
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &v1alpha1.AIGuardrailConfig{Detectors: tt.detectors}
			if tt.action != "" {
				cfg.Action = &tt.action
			}
			if got := check(t, cfg); !slices.Equal(got, tt.want) {
				t.Errorf("Check =\n %s\nwant\n %s", strings.Join(got, "\n "), strings.Join(tt.want, "\n "))
			}
			err := Problem(cfg)
			if len(tt.want) == 0 {
				if err != nil {
					t.Errorf("Problem = %v, want nil as Check accepts the config", err)
				}
				return
			}
			if code, _ := errcode.CodeOf(err); code != CodeConfig || !strings.Contains(err.Error(), "config."+tt.want[0]) {
				t.Errorf("Problem = %v, want an %s error with the first finding", err, CodeConfig)
			}
		})
	}
}

// TestCheckIgnoresOthers: a resource without a decoded ai.guardrail config
// yields nothing, and neither does a call with nothing to report to.
func TestCheckIgnoresOthers(t *testing.T) {
	for name, cfg := range map[string]any{
		"none": nil, "nil config": (*v1alpha1.AIGuardrailConfig)(nil), "another type": &v1alpha1.HeadersConfig{},
	} {
		if got := check(t, cfg); got != nil {
			t.Errorf("%s: Check = %v, want nothing", name, got)
		}
	}
	Check(nil, nil, func(d diag.Diagnostic) { t.Errorf("Check(nil) reported %v", d) })
	Check(&hub.Resource{Config: &v1alpha1.AIGuardrailConfig{Detectors: []v1alpha1.GuardrailDetector{{Pattern: "("}}}}, nil, nil)
}
