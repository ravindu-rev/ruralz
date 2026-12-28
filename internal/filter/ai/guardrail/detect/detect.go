// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package detect finds what the pattern and denyList detectors of an
// ai.guardrail Policy look for
// (docs/architecture/06-ai-llm-gateway.md "Guardrail hooks"). It knows text
// and nothing else: no request, no dialect and no provider. A Set holds the
// detectors of a Policy, a Scan takes it through the texts of one request or
// one whole answer, and a Stream through a text that is still arriving. Each
// says what is found and where: which text may go on, and what of it a Marker
// takes the place of. The caller, who has the text, makes that of it.
//
// A pattern finds what regexp.Regexp.FindAllIndex finds: the leftmost match
// and then the next one from its end on. A denyList finds every place where
// the text holds one of its phrases, inside a longer word too, whatever the
// case of the letters (see phrases). An empty match is no finding, and
// neither is one of nothing but Marker, so what has been redacted is not
// found again.
//
// The work is linear in the text: each detector looks at each character
// once, however its pattern repeats and nests, and all phrases together are
// one detector. What a text can make a detector do is bounded by the limits
// that the offline check puts on a Policy (see check.MaxInstructions).
//
// No error and no Finding holds the text that was found, or a phrase.
package detect

import (
	"cmp"
	"fmt"
	"regexp/syntax"
	"slices"
	"sync"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/filter/ai/guardrail/check"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Marker is what action redact puts in the place of a match. JSON needs no
// escape for it.
const Marker = "█"

const marker = '█'

// Finding is the first match of a detector. It says where the match is, and
// never what it is.
type Finding struct {
	// Detector is the name of the detector.
	Detector string
	// Text is which text has the match, or which run of a Stream, from 0.
	Text int
	// Start and End are byte positions in that text, as it was given.
	Start, End int
}

// Error ends a stream because of a finding.
type Error struct{ code, message string }

func (e *Error) Error() string { return e.message }

// Code returns the registered error code that the client gets.
func (e *Error) Code() string { return e.code }

// ErrBlocked ends a stream under action block.
var ErrBlocked = &Error{"RZ-AI-010", "a detector of an ai.guardrail Policy found something in the output"}

// Set is the detectors of one Policy, compiled. It never changes, so any
// number of requests use one at once.
type Set struct {
	action v1alpha1.GuardrailAction
	// names are those of all detectors, in config order.
	names    []string
	patterns []*pattern
	phrases  *phrases
	// lists is how many detectors have a denyList.
	lists int
	// moderations are the detectors that ask a provider.
	moderations []v1alpha1.GuardrailDetector
	// window is what Window returns, and cost what Cost does without a text.
	window int
	cost   int64

	// words is how many words hold a bit for every pattern.
	words int
	// starts holds, by the kind of the character before and by character,
	// a bit for each pattern that a match may start in there. One entry
	// after the ASCII characters stands for all others.
	starts []uint64
	// quiet holds the kind of a byte that no match starts at after a
	// character of the first kind, or loud.
	quiet [kinds][256]kind

	movers sync.Pool
}

// loud is the kind, in quiet, of a byte that a match may start at.
const loud = unknown

// Compile compiles the detectors of cfg. It refuses what the offline check
// refuses, with the same error, and nothing else.
func Compile(cfg *v1alpha1.AIGuardrailConfig) (*Set, error) {
	if err := check.Problem(cfg); err != nil {
		return nil, err
	}
	return compile(cfg, tables())
}

// compile compiles the detectors of a cfg that check.Problem accepts, with
// tables as large as b allows.
func compile(cfg *v1alpha1.AIGuardrailConfig, b budget) (*Set, error) {
	s := &Set{action: v1alpha1.GuardrailActionBlock}
	if cfg.Action != nil {
		s.action = *cfg.Action
	}
	s.movers.New = func() any { return new(mover) }
	var list []listed
	for i := range cfg.Detectors {
		d := &cfg.Detectors[i]
		s.names = append(s.names, d.Name)
		switch {
		case d.Moderation != nil:
			s.moderations = append(s.moderations, *d)
		case d.Pattern != "":
			re, err := syntax.Parse(d.Pattern, syntax.Perl)
			if err != nil {
				return nil, fmt.Errorf("detector %s: %w", d.Name, err)
			}
			s.window = max(s.window, longest(re))
			prog, err := syntax.Compile(re.Simplify())
			if err != nil {
				return nil, fmt.Errorf("detector %s: %w", d.Name, err)
			}
			s.patterns = append(s.patterns, newPattern(i, prog))
		default:
			s.lists++
			for _, phrase := range d.DenyList {
				s.window = max(s.window, longestPhrase(phrase))
				list = append(list, listed{i, phrase})
			}
		}
	}
	if s.action == v1alpha1.GuardrailActionFlag {
		s.window = 0
	}
	s.phrases = newPhrases(list)
	b.fill(s.patterns)
	s.index()
	s.cost = s.measure()
	return s, nil
}

// Cost returns how many bytes a Scan or a Stream takes at most beside the text,
// which its caller has. n is the length of the longest text of the Scan, or the
// most that the Stream is given in one call. Nothing that a text holds makes it
// more, so whoever starts one knows what to reserve for it.
func (s *Set) Cost(n int) int64 {
	if s.action != v1alpha1.GuardrailActionRedact {
		return s.cost
	}
	return s.cost + coverCost(n)
}

// measure returns what a tracker takes at most but for its cover, in bytes. Of
// the lists that grow it counts what doubling them takes.
func (s *Set) measure() int64 {
	const (
		fixed = 1 << 10 // The tracker itself.
		each  = 64      // A lane.
		first = 64      // The first match of a detector.
		// What a state outside of the table takes for each instruction that
		// may have a thread, and what a mover does.
		thread, moving = 24, 72
	)
	n, longest := fixed+first*len(s.names)+8*(2*s.words+len(s.names)/64+1), 0
	for _, p := range s.patterns {
		n += each + 8*p.groups
		if p.states != nil {
			n += thread * len(p.insts)
			longest = max(longest, len(p.insts))
		}
	}
	n += moving * longest
	if a := s.phrases; a != nil {
		n += 8*a.ring() + len(a.phrase)/8 + 8
	}
	return int64(n)
}

// Moderations returns the moderation detectors, in config order. A Set has
// no part in them: the caller asks their providers.
func (s *Set) Moderations() []v1alpha1.GuardrailDetector { return slices.Clone(s.moderations) }

// index notes where each pattern may start.
func (s *Set) index() {
	s.words = (len(s.patterns) + 63) / 64
	s.starts = make([]uint64, int(kinds)*(utf8.RuneSelf+1)*s.words)
	for i, p := range s.patterns {
		for k := range kinds {
			row := p.moves[p.idle[k]:]
			for c := range rune(utf8.RuneSelf) {
				if row[p.classes.of(c)].action != nothing {
					s.starting(k, c)[i>>6] |= 1 << (i & 63)
				}
			}
			for _, r := range p.classes.wide {
				if row[r.class].action != nothing {
					s.starting(k, utf8.RuneSelf)[i>>6] |= 1 << (i & 63)
				}
			}
		}
	}
	for k := range kinds {
		for c := range rune(len(s.quiet[k])) {
			s.quiet[k][c] = loud
			if c >= utf8.RuneSelf || s.phrases != nil && s.phrases.next(0, s.phrases.of(c)) != 0 {
				continue
			}
			started := uint64(0)
			for _, w := range s.starting(k, c) {
				started |= w
			}
			if started == 0 {
				s.quiet[k][c] = kindOf(c)
			}
		}
	}
}

// starting returns the bits of the patterns that a match may start in at c
// after a character of the kind prev.
func (s *Set) starting(prev kind, c rune) []uint64 {
	at := (int(prev)*(utf8.RuneSelf+1) + int(min(c, utf8.RuneSelf))) * s.words
	return s.starts[at : at+s.words]
}

// findings returns hits in the order of config.
func (s *Set) findings(hits []hit) []Finding {
	hits = slices.Clone(hits)
	slices.SortFunc(hits, func(a, b hit) int { return cmp.Compare(a.detector, b.detector) })
	out := make([]Finding, len(hits))
	for i, h := range hits {
		out[i] = Finding{Detector: s.names[h.detector], Text: h.text, Start: h.start, End: h.end}
	}
	return out
}
