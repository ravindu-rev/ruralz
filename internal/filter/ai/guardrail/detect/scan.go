// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package detect

import (
	"context"
	"math"
)

// step is how many bytes are read before the context is looked at again.
const step = 1 << 10

// Scan looks through the whole texts of one request or answer, one after
// another. It serves one goroutine.
type Scan struct{ t *tracker }

// Scan starts a scan.
func (s *Set) Scan() *Scan { return &Scan{newTracker(s)} }

// Text looks through the next text and returns it as it may go on: with
// Marker for every match under action redact, and unchanged under the
// others. Matches that overlap or touch get one marker. A text without a
// match comes back itself, and changed is false; text itself never changes.
// The only error is that of ctx, once it has ended.
func (c *Scan) Text(ctx context.Context, text []byte) (out []byte, changed bool, err error) {
	t := c.t
	defer t.release()
	defer t.reset()
	var o outlet
	for at := 0; at < len(text) && !c.Done(); {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		t.stop = math.MaxInt
		at += t.read(text[at:min(len(text), at+step)])
		if t.redact {
			out = o.replace(out, text, &t.cover, t.cover.past(t.pending(), t.pos))
		}
	}
	t.finish()
	if t.redact {
		out = o.replace(out, text, &t.cover, len(text))
	}
	if out == nil {
		return text, false, nil
	}
	return out, true, nil
}

// replace is leave for a text that is there as a whole. Up to the first
// match it makes no copy, and out stays nil.
func (o *outlet) replace(out, text []byte, c *cover, end int) []byte {
	if out == nil {
		start, _ := c.next(o.left, end)
		o.left = start
		if start == end {
			c.drop(end)
			return nil
		}
		out = append(make([]byte, 0, len(text)+len(Marker)), text[:start]...)
	}
	out, _ = o.leave(out, text[o.left:], c, end)
	return out
}

// Done reports whether nothing that is still to come can add a finding, so
// the texts that are left need no look. Under action redact each needs one.
func (c *Scan) Done() bool { return c.t.unsettled == 0 && !c.t.redact }

// Findings returns the first match of each detector that found something,
// in the order of config.
func (c *Scan) Findings() []Finding { return c.t.set.findings(c.t.hits) }
