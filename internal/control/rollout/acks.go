// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"math/bits"
	"slices"
)

// Acks are the ACK bitmaps of a Rollout, one bit per plan member at its
// position in the plan. They are committed beside the Rollout, every 250 ms
// at most (target), so a new leader knows who acknowledged before every
// Node reported to it.
type Acks struct {
	Rollout string `json:"rollout"`
	// Acked marks the members that acknowledged the Revision.
	Acked Bitmap `json:"acked,omitempty"`
	// Absent marks the members that were not connected when their batch was
	// dispatched: like a late Node, each counts toward nothing until it
	// acknowledged.
	Absent Bitmap `json:"absent,omitempty"`
}

// Clone returns a copy that shares nothing with a.
func (a Acks) Clone() Acks {
	return Acks{Rollout: a.Rollout, Acked: slices.Clone(a.Acked), Absent: slices.Clone(a.Absent)}
}

// Bitmap is a set of small integers, base64 in JSON.
type Bitmap []byte

// Has reports whether i is in the set.
func (b Bitmap) Has(i int) bool { return i>>3 < len(b) && b[i>>3]&(1<<(i&7)) != 0 }

// Set adds i to the set.
func (b *Bitmap) Set(i int) {
	if n := i>>3 + 1; n > len(*b) {
		*b = append(*b, make([]byte, n-len(*b))...)
	}
	(*b)[i>>3] |= 1 << (i & 7)
}

// Clear removes i from the set.
func (b Bitmap) Clear(i int) {
	if i>>3 < len(b) {
		b[i>>3] &^= 1 << (i & 7)
	}
}

// Len returns how many integers the set holds.
func (b Bitmap) Len() int {
	n := 0
	for _, x := range b {
		n += bits.OnesCount8(x)
	}
	return n
}
