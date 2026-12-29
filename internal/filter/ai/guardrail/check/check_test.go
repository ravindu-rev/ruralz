// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package check

import (
	"regexp/syntax"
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
		if d.Code != CodeConfig || d.Severity != diag.SeverityError || d.File != d.Path.String() || d.Resource == nil || d.Resource.Name != "guard" {
			t.Errorf("Check reported %+v, want an %s error at its own path", d, CodeConfig)
		}
		out = append(out, strings.TrimPrefix(d.Path.String(), "spec.config.")+": "+d.Message)
	})
	return out
}

// TestCheck: every rule of a detector the schema cannot state is reported
// at its own field: a pattern over 1 KiB in bytes or that RE2 refuses, a
// phrase of a denyList that is empty or over 1 KiB and a moderation without
// time to run; then, at all detectors, more of them, of the moderations among
// them, of the instructions of their patterns or of the bytes of their phrases
// than a Policy may have;
// and action redact beside a moderation, whose result has no position.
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
	many := func(n int, d v1alpha1.GuardrailDetector) []v1alpha1.GuardrailDetector {
		return slices.Repeat([]v1alpha1.GuardrailDetector{d}, n)
	}
	kib := strings.Repeat("k", MaxPhraseBytes)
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
		{"phrase of 1 KiB", "", []v1alpha1.GuardrailDetector{phrases("names", kib)}, nil},
		{"phrases over 1 KiB, named by their place", "", []v1alpha1.GuardrailDetector{phrases("names", "x", kib+"k", kib+kib)}, []string{
			"detectors[name=names].denyList: phrase 2 of denyList is 1025 bytes, more than 1024",
			"detectors[name=names].denyList: phrase 3 of denyList is 2048 bytes, more than 1024",
		}},
		{"1 MiB of phrases", "", []v1alpha1.GuardrailDetector{phrases("a", slices.Repeat([]string{kib}, 1_000)...), phrases("b", slices.Repeat([]string{kib}, 24)...)}, nil},
		{"more phrases", "", []v1alpha1.GuardrailDetector{phrases("a", slices.Repeat([]string{kib}, 1_000)...), phrases("b", slices.Repeat([]string{kib}, 24)...), phrases("c", "x")}, []string{
			"detectors: the phrases of all denyLists together are 1048577 bytes, more than 1048576",
		}},
		{"1,000 detectors", "", many(MaxDetectors, phrases("a", "x")), nil},
		{"more detectors", "", many(MaxDetectors+1, phrases("a", "x")), []string{"detectors: there are 1001 detectors, more than 1000"}},
		{"8 moderations", "", append(many(MaxModerations, moderation("m")), phrases("a", "x")), nil},
		{"more moderations", "", append(many(MaxModerations+1, moderation("m")), phrases("a", "x")), []string{
			"detectors: there are 9 moderation detectors, more than 8",
		}},
		{"patterns of 32,768 instructions", "", many(32, pattern("a", "a{1000}a{22}")), nil},
		{"patterns of more", "", append(many(32, pattern("a", "a{1000}a{22}")), pattern("b", "x")), []string{
			"detectors: the patterns together take 32771 RE2 instructions, more than 32768",
		}},
		{"one pattern of too many", "", []v1alpha1.GuardrailDetector{pattern("a", "(?:"+strings.Repeat("a", 33)+"){1000}")}, []string{
			"detectors: the patterns together take 33002 RE2 instructions, more than 32768",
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

// TestInstructions: what a pattern counts for is never less than the
// instructions of its program, and not much more, whatever it repeats. The
// program itself is never built for that, since it may be huge.
func TestInstructions(t *testing.T) {
	for _, pattern := range []string{
		"", "a", "abc", "a|b", "ab|cd|e", "(a)(b)", "a*", "a+?", "a??", "(?:a?)*", "(?:a*)+", "(?:|a)+", "^a$", `\bab\B`, "(?i)kiss",
		"a{3}", "a{0}", "a{0,1}", "a{0,5}", "a{2,5}", "a{2,}", "a{0,}", "a{1,}", "(?:a?){3,}", "(?:ab|c){2,4}", "(a{2,3}|b){0,4}",
		"[^a]", ".", "(?s).", `\d{3}-\d{4}`, "[[:^ascii:]]", `[^\x00-\x{10FFFF}]`, `a[^\x00-\x{10FFFF}]b`, "((a{10}){10}){2}",
	} {
		re, err := syntax.Parse(pattern, syntax.Perl)
		if err != nil {
			t.Fatal(err)
		}
		prog, err := syntax.Compile(re.Simplify())
		if err != nil {
			t.Fatal(err)
		}
		if got, n := size(re), len(prog.Inst); got < n || got > n+n/4+2 {
			t.Errorf("size(%q) = %d for a program of %d instructions", pattern, got, n)
		}
	}
	for pattern, want := range map[string]int{
		`\pL`:        85, // One for the class, and one for eight ranges.
		`[\pL]{100}`: 185,
		`\pL\pL`:     170,
	} {
		re, err := syntax.Parse(pattern, syntax.Perl)
		if err != nil {
			t.Fatal(err)
		}
		// The tables of Unicode grow with its versions.
		if got := size(re); got < want || got > want+want/4 {
			t.Errorf("size(%q) = %d, want about %d", pattern, got, want)
		}
	}
}

// TestCheckQuotesNoPhrase: a phrase may be the secret that the Policy keeps
// from leaving, so nothing that is reported holds one.
func TestCheckQuotesNoPhrase(t *testing.T) {
	const secret = "nightjar"
	list := slices.Repeat([]string{secret}, MaxPhrasesBytes/len(secret)+1)
	list = append(list, strings.Repeat(secret, MaxPhraseBytes), "")
	cfg := &v1alpha1.AIGuardrailConfig{Detectors: []v1alpha1.GuardrailDetector{{Name: "names", DenyList: list}}}
	n := 0
	Check(&hub.Resource{Config: cfg}, nil, func(d diag.Diagnostic) {
		n++
		if text := d.Path.String() + d.Message + d.Hint; strings.Contains(text, secret) {
			t.Errorf("Check reported %q", text)
		}
	})
	if err := Problem(cfg); n != 3 || err == nil || strings.Contains(err.Error(), secret) {
		t.Errorf("Problem = %v after %d findings", err, n)
	}
}
