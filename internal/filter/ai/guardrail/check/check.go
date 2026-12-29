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
// stage H itself (RZ-CFG-009, RZ-CFG-005). Package detect compiles every
// pattern and denyList that this check accepts. It lives apart from the
// Filter, which calls providers, so checks.Table() links it alone into every
// binary (docs/engineering/02-repository-layout-and-conventions.md "Package
// layers").
package check

import (
	"errors"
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

// The limits on the detectors of one Policy. They bound the memory of the
// detectors once compiled, and the work for a character of the text.
const (
	// MaxDetectors is how many there are (target).
	MaxDetectors = 1000
	// MaxModerations is how many of them are moderations (target): each is a call
	// of its own to a provider, one after the other, for every text.
	MaxModerations = 8
	// MaxPatternBytes is the size of a detector's pattern (target). The
	// schema counts its code points alone.
	MaxPatternBytes = 1 << 10
	// MaxInstructions is the size of all patterns together (target), as
	// size counts it: 1 KiB is enough to write one of a million.
	MaxInstructions = 1 << 15
	// MaxPhraseBytes is the size of a phrase (target). In a text it may be
	// three times as long, since k also finds the Kelvin sign, and still
	// fits what a stream holds back.
	MaxPhraseBytes = 1 << 10
	// MaxPhrasesBytes is the size of the phrases of all denyLists together
	// (target).
	MaxPhrasesBytes = 1 << 20
)

// finding is one rule a config breaks, at a path under spec.config.
type finding struct {
	path          diag.Path
	message, hint string
}

// findings returns the rules cfg breaks, in config order: per detector, a
// pattern over MaxPatternBytes or that is not valid RE2, a phrase of a
// denyList that is empty or over MaxPhraseBytes and a moderation without
// time to run; then more than the limits allow of all detectors together;
// then an action that redacts what a moderation, whose result names no
// position, finds. None holds a phrase, which may be a secret.
func findings(cfg *v1alpha1.AIGuardrailConfig) []finding {
	var out []finding
	moderated := ""
	moderations, instructions, phrases := 0, 0, 0
	for i := range cfg.Detectors {
		d := &cfg.Detectors[i]
		at := func(elems ...diag.PathElem) diag.Path {
			return append(diag.Path{diag.Field("detectors"), diag.Keyed("name", d.Name)}, elems...)
		}
		if d.Pattern != "" {
			n, why := patternProblem(d.Pattern)
			if why != "" {
				out = append(out, finding{at(diag.Field("pattern")), "pattern " + why, "write an RE2 expression of at most 1 KiB"})
			}
			instructions += n
		}
		for k, phrase := range d.DenyList {
			switch n := len(phrase); {
			case n == 0:
				out = append(out, finding{at(diag.Field("denyList"), diag.Item(phrase)), "denyList holds an empty phrase, which every text contains", "remove it"})
			case n > MaxPhraseBytes:
				out = append(out, finding{at(diag.Field("denyList")), "phrase " + strconv.Itoa(k+1) + " of denyList is " + more(n, "bytes", MaxPhraseBytes), "shorten it"})
			}
			phrases += len(phrase)
		}
		if m := d.Moderation; m != nil {
			if m.Timeout != nil && *m.Timeout <= 0 {
				out = append(out, finding{
					at(diag.Field("moderation"), diag.Field("timeout")), "timeout is not above zero, so every moderation call would fail", "write a timeout such as 2s",
				})
			}
			if moderations++; moderated == "" {
				moderated = d.Name
			}
		}
	}
	together := func(message, hint string) {
		out = append(out, finding{diag.Path{diag.Field("detectors")}, message, hint})
	}
	if n := len(cfg.Detectors); n > MaxDetectors {
		together("there are "+more(n, "detectors", MaxDetectors), "write several patterns as one with |, and several denyLists as one")
	}
	if moderations > MaxModerations {
		together("there are "+more(moderations, "moderation detectors", MaxModerations),
			"each asks a provider for itself, one after the other; use one model that knows all the categories")
	}
	if instructions > MaxInstructions {
		together("the patterns together take "+more(instructions, "RE2 instructions", MaxInstructions),
			"lower the counts of repetitions such as {0,500}, each of which repeats what is before it, or use fewer large character classes such as \\pL")
	}
	if phrases > MaxPhrasesBytes {
		together("the phrases of all denyLists together are "+more(phrases, "bytes", MaxPhrasesBytes), "remove those that contain another one, which finds the same text")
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

// more says that n is over limit.
func more(n int, unit string, limit int) string {
	return strconv.Itoa(n) + " " + unit + ", more than " + strconv.Itoa(limit)
}

// patternProblem returns the size of a detector's pattern, or why it is
// none.
func patternProblem(pattern string) (instructions int, why string) {
	if n := len(pattern); n > MaxPatternBytes {
		return 0, "is " + more(n, "bytes", MaxPatternBytes)
	}
	re, err := syntax.Parse(pattern, syntax.Perl)
	var se *syntax.Error
	switch {
	case err == nil:
		return size(re), ""
	case errors.As(err, &se):
		return 0, "is not valid RE2: " + se.Code.String() + ": " + diag.Quote(se.Expr)
	default:
		return 0, "is not valid RE2"
	}
}

// size returns how many instructions the RE2 program of re has at most,
// where a repetition such as {0,500} repeats those of what it repeats. The
// ranges of characters that its classes are written with take less, so eight
// of them count as one: \pL, which has several hundred, as about 85.
func size(re *syntax.Regexp) int {
	instructions, ranges := measure(re)
	return instructions + ranges/8 + 2 // Every program has one to match and one to fail.
}

func measure(re *syntax.Regexp) (instructions, ranges int) {
	for _, sub := range re.Sub {
		i, r := measure(sub)
		instructions, ranges = instructions+i, ranges+r
	}
	switch re.Op {
	case syntax.OpLiteral:
		return len(re.Rune), 0
	case syntax.OpCharClass:
		return 1, len(re.Rune) / 2
	case syntax.OpConcat:
		return instructions, ranges
	case syntax.OpAlternate:
		return instructions + len(re.Sub) - 1, ranges
	case syntax.OpRepeat:
		if re.Max < 0 {
			return max(1, re.Min)*instructions + 2, ranges
		}
		return max(1, re.Max*instructions+re.Max-re.Min), ranges
	default:
		// A capture, *, + or ? takes up to two of its own. Anything else has
		// nothing in it and takes one.
		return instructions + min(2, 1+len(re.Sub)), ranges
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
