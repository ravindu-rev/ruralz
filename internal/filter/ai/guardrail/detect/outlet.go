// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package detect

// outlet lets text go on once it is settled, with a marker for every match.
type outlet struct {
	// left is how much of the text has gone on.
	left int
	// barred is set while the last that has gone on is a marker. It stands
	// for what follows of the same match, and for one that touches it.
	barred bool
}

// leave appends to dst the text up to end, of which held is what has not
// gone on yet, and returns how many bytes of held that is.
func (o *outlet) leave(dst, held []byte, c *cover, end int) ([]byte, int) {
	from := o.left
	for o.left < end {
		start, stop := c.next(o.left, end)
		if o.left < start {
			dst = append(dst, held[o.left-from:start-from]...)
			o.barred = false
		}
		if start < stop && !o.barred {
			dst = append(dst, Marker...)
			o.barred = true
		}
		o.left = stop
	}
	c.drop(o.left)
	return dst, o.left - from
}
