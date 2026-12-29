// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package estimate

import "github.com/ravindu-rev/ruralz/internal/jsonval"

// bytesPerToken is how many bytes of text that is not encoded count as one
// token (hypothesis; docs/architecture/06-ai-llm-gateway.md "Authoritative
// usage and estimates").
const bytesPerToken = 3

// MaxBytes is how much memory the count of an Input or a Guard takes at most, whatever
// the texts are: it has one piece of them at hand and the merges of that, and an Input two
// KiB that may be samples.
const MaxBytes = 16 << 10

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

// Kept returns how much memory the count has in use between two texts, in bytes: a few
// hundred for most, and less than MaxBytes for any.
func (c *counter) Kept() int64 {
	return jsonval.AllocSize(int64(cap(c.held)), false) + jsonval.AllocSize(int64(cap(c.scratch))*partBytes, false)
}

// Room returns how much more than that a text of n bytes may take, for a caller that
// reserves it before the text is counted: nothing where the last ones have needed as
// much.
func (c *counter) Room(n int) int64 {
	if open := len(c.held) + n; open <= cap(c.held) && open < cap(c.scratch) {
		return 0
	}
	return MaxBytes - c.Kept()
}

// Drop ends the text and lets go of the memory that it took. The count stays as it is,
// and more texts may follow.
func (c *counter) Drop() {
	c.flush()
	c.held, c.scratch, c.last, c.partial = nil, nil, nil, nil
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
