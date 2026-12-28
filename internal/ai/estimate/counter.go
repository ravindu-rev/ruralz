// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package estimate

// bytesPerToken is how many bytes of text that is not encoded count as one
// token (hypothesis; docs/architecture/06-ai-llm-gateway.md "Authoritative
// usage and estimates").
const bytesPerToken = 3

// counter counts the tokens of text, in units of a third of a token, so
// that each byte of text that is not encoded counts exactly.
type counter struct {
	splitter
	vocabulary *vocabulary
	units      int64
	scratch    []part
}

func newCounter(v *vocabulary, cs *classes) *counter {
	c := &counter{vocabulary: v, splitter: splitter{classes: cs}}
	c.piece = c.count
	return c
}

// count counts one piece.
func (c *counter) count(size int, content []byte) {
	if content == nil {
		c.units += int64(size)
		return
	}
	var tokens int
	tokens, c.scratch = c.vocabulary.count(content, c.scratch)
	c.units += int64(tokens) * bytesPerToken
}
