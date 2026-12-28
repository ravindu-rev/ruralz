// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package estimate

import (
	"time"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// What one request may cost its estimator, and what it counts where it does
// not look (docs/architecture/06-ai-llm-gateway.md "Authoritative usage and
// estimates").
const (
	// maxPrefix is how many bytes of a request's text are encoded: 256 KiB
	// (target).
	maxPrefix = 256 << 10
	// cpuBudget is how long the encoding of one request may take: 10 ms
	// (target).
	cpuBudget = 10 * time.Millisecond
	// mediaTokens is what an inline media part counts (hypothesis).
	mediaTokens = 1_500
)

// InputOptions says how the input of a request is estimated. The zero
// options count the o200k_base tokens of the request and never refuse it.
type InputOptions struct {
	// Ratio scales the count of the text: the largest among the candidates
	// of the AIModel.
	Ratio Ratio
	// MaxTokens is limits.maxInputTokens of the AIModel, 0 when it is unset.
	MaxTokens int64
	// Budgeted says that a Token Budget reserves the estimate, so every part
	// needs a bound.
	Budgeted bool
}

// Input estimates the input tokens E of one request from its parts, given
// one after another in any order. An error refuses the request: the rest of
// it is not counted, and every later call returns the error again.
type Input struct {
	*counter
	options InputOptions
	clock   clock.Clock
	// prefix is how many more bytes of text are encoded, and cpu for how
	// much longer. Once either runs out, all text counts by its length.
	prefix int
	cpu    time.Duration
	// fixed counts the tokens that no ratio scales.
	fixed     int64
	reference bool
	err       error
}

// Input starts the estimate of a request.
func (e *Estimator) Input(o InputOptions) *Input {
	return &Input{
		counter: newCounter(e.vocabulary, e.classes),
		options: o,
		clock:   e.clock,
		prefix:  maxPrefix,
		cpu:     cpuBudget,
	}
}

// Text counts a text part, of which it keeps nothing.
func (in *Input) Text(text []byte) error { return in.text(text, plain, true) }

// JSONText counts a text part where it sits in a JSON body: raw is what is
// between the quotes of its string, and its escapes count as what they
// stand for. It keeps nothing of raw.
func (in *Input) JSONText(raw []byte) error { return in.text(raw, unquoted, true) }

// Piece counts the next piece of a text part that comes in several, and end
// marks the last one. Where a part is cut, even inside a character, never
// changes its count. It keeps nothing of text.
func (in *Input) Piece(text []byte, end bool) error { return in.text(text, plain, end) }

func (in *Input) text(raw []byte, next source, end bool) error {
	if in.err != nil {
		return in.err
	}
	var buf [utf8.UTFMax]byte
	start, counted := in.clock.Now(), 0
	for len(raw) > 0 {
		var text []byte
		text, raw = next(raw, &buf)
		counted += len(text)
		if in.cpu > 0 {
			n := min(len(text), in.prefix)
			in.write(text[:n])
			in.prefix -= n
			text = text[n:]
		}
		if len(text) > 0 {
			// The piece that the limit cut ends there.
			in.flush()
			in.units += int64(len(text))
		}
		if counted < step {
			continue
		}
		counted = 0
		if in.cpu > 0 {
			now := in.clock.Now()
			in.cpu -= now.Sub(start)
			start = now
		}
		if in.check() != nil {
			return in.err
		}
	}
	if end {
		in.flush()
	}
	in.cpu -= in.clock.Since(start)
	return in.check()
}

// Unread counts n bytes of the request that are in none of its parts, as text that is
// not encoded counts: one token for every three of them.
func (in *Input) Unread(n int64) error {
	in.units += n
	return in.check()
}

// Media counts a part that carries an image, sound or a document inline.
func (in *Input) Media() error {
	in.fixed += mediaTokens
	return in.check()
}

// TokenIDs counts a part that came as n token IDs. They are those of the
// provider's own tokenizer, so their number is no estimate and no ratio scales it.
func (in *Input) TokenIDs(n int64) error {
	in.fixed = min(in.fixed+min(n, jsonval.MaxSafeInteger), jsonval.MaxSafeInteger)
	return in.check()
}

// Reference counts a part that the request only refers to, such as one by
// URL or by the ID of a stored file, whose size the Node cannot see.
func (in *Input) Reference() error {
	in.reference = true
	return in.check()
}

// check returns the error that refuses the request.
func (in *Input) check() error {
	if in.err == nil {
		_, in.err = in.estimate(in.options)
	}
	return in.err
}

// Tokens returns E of a request that no part has refused.
func (in *Input) Tokens() int64 {
	n, _ := in.estimate(in.options)
	return n
}

// TokensAt returns E at other options: the same number, or the same error,
// as an Input with the options o gives after the same parts. A composition
// counts the body of its client at the zero options and reserves for each of
// its steps, which reach models with ratios and limits of their own. An error
// says nothing about the other steps.
func (in *Input) TokensAt(o InputOptions) (int64, error) {
	if in.err != nil {
		return 0, in.err
	}
	return in.estimate(o)
}

// estimate returns E at the options o, or the error that refuses the
// request there. E is the tokens of the text and of inline media or, with a
// part by reference, limits.maxInputTokens, which no request exceeds. Where
// that limit is unset, and no Token Budget needs a bound, such a part counts
// nothing.
func (in *Input) estimate(o InputOptions) (int64, error) {
	seen := min(o.Ratio.tokens(in.units)+in.fixed, jsonval.MaxSafeInteger)
	switch {
	case o.MaxTokens > 0 && seen > o.MaxTokens:
		return 0, ErrInput
	case !in.reference:
		return seen, nil
	case o.MaxTokens > 0:
		return o.MaxTokens, nil
	case o.Budgeted:
		return 0, ErrReference
	default:
		return seen, nil
	}
}
