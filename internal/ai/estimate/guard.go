// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package estimate

import "unicode/utf8"

// Guard counts the output of one attempt while it is streamed, and ends the
// stream once that is more than the request may get: a provider that
// ignores its cap would otherwise spend past what a Token Budget reserved
// (docs/architecture/06-ai-llm-gateway.md "Streaming guard"). The end of the
// text, as long as more of it could change how it is encoded, counts only
// once it is settled, or is longer than any piece that is encoded.
type Guard struct {
	*counter
	ratio Ratio
	limit int64
}

// Guard starts the count of an attempt at a candidate with the ratio r that
// may output c tokens, the C of the request.
func (e *Estimator) Guard(r Ratio, c int64) *Guard {
	return &Guard{counter: newCounter(e.vocabulary, e.classes), ratio: r, limit: c}
}

// Text counts the next text of the stream and returns ErrOutput once the
// stream has to end. Where the provider cuts its text into events never
// changes the count.
func (g *Guard) Text(text []byte) error { return g.text(text, plain) }

// JSONText counts the next text where it sits in a JSON event: raw is what
// is between the quotes of its string.
func (g *Guard) JSONText(raw []byte) error { return g.text(raw, unquoted) }

func (g *Guard) text(raw []byte, next source) error {
	var buf [utf8.UTFMax]byte
	for len(raw) > 0 {
		var text []byte
		text, raw = next(raw, &buf)
		g.write(text)
	}
	return g.check()
}

// Break ends a block of the output, such as a text or the arguments of a
// tool call. The next text belongs to another one, and does not continue it.
func (g *Guard) Break() error {
	g.flush()
	return g.check()
}

// Tokens returns the count so far.
func (g *Guard) Tokens() int64 { return g.ratio.tokens(g.units + int64(g.long())) }

// check returns ErrOutput once the count passes C by more than 10%
// (target), a tolerance for how far a local count drifts from the
// provider's.
func (g *Guard) check() error {
	if g.Tokens()-g.limit > g.limit/10 {
		return ErrOutput
	}
	return nil
}
