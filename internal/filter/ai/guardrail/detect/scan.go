// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package detect

import (
	"context"
	"iter"
	"math"
)

// step is how many bytes are read before the context is looked at again.
const step = 1 << 10

// Range is a part of a text that Marker takes the place of: matches that
// overlap or touch are one.
type Range struct{ From, To int }

// Scan looks through the whole texts of one request or answer, one after
// another. It serves one goroutine.
type Scan struct {
	t *tracker
	// read is set once a text has been read, the matches of which are still
	// there.
	read bool
}

// Scan starts a scan.
func (s *Set) Scan() *Scan { return &Scan{t: newTracker(s)} }

// Text looks through the next text. The only error is that of ctx, once it has
// ended, after which the scan is of no more use.
func (c *Scan) Text(ctx context.Context, text []byte) error {
	t := c.t
	if c.read {
		t.reset()
	}
	c.read = true
	t.cover.holds(len(text))
	defer t.release()
	for at := 0; at < len(text) && !c.Done(); {
		if err := ctx.Err(); err != nil {
			return err
		}
		t.stop = math.MaxInt
		at += t.read(text[at:min(len(text), at+step)])
	}
	t.finish()
	return nil
}

// Ranges yields what a marker takes the place of in the last text, in the order
// of the text. There is nothing to redact under an action other than redact.
func (c *Scan) Ranges() iter.Seq[Range] { return c.t.cover.ranges(0, c.t.pos) }

// Within yields what of the Ranges is between the bytes from and to of the text, counted
// from there. more says that the first one goes on from the text in front of from.
func (c *Scan) Within(from, to int) (ranges iter.Seq[Range], more bool) {
	return c.t.cover.ranges(from, to), from > 0 && c.t.cover.past(from-1, to) > from
}

// Add adds what another Scan has found in a part of the last text to the Ranges of that:
// the part starts at the byte at, and its ranges count from there.
func (c *Scan) Add(at int, ranges iter.Seq[Range]) {
	for r := range ranges {
		c.t.cover.add(at+r.From, at+r.To)
	}
}

// Done reports whether nothing that is still to come can add a finding, so
// the texts that are left need no look. Under action redact each needs one.
func (c *Scan) Done() bool { return c.t.unsettled == 0 && !c.t.redact }

// Found returns how many detectors have found something so far.
func (c *Scan) Found() int { return len(c.t.hits) }

// Findings returns the first match of each detector that found something,
// in the order of config.
func (c *Scan) Findings() []Finding { return c.t.set.findings(c.t.hits) }

// Start returns where in the last text the first of the Findings starts that are in it,
// and math.MaxInt without one.
func (c *Scan) Start() int {
	at := math.MaxInt
	for _, h := range c.t.hits {
		if h.text == c.t.text {
			at = min(at, h.start)
		}
	}
	return at
}
