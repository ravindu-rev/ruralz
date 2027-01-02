// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"errors"
	"hash"
	"iter"
)

// A Host Function runs in the Node, where nothing interrupts it as the runtime
// interrupts a guest. So a call looks at its deadline itself: as each Host
// Function starts, and once per stepBytes of guest memory that they work
// through (docs/architecture/05-wasm-plugin-system.md "Host Function rules",
// Deadline).

// errOverdue is the trap of a Host Function past the deadline of its call, or in
// the start of an instance that nobody waits for any more.
var errOverdue = errors.New("pluginhost: the call is past its deadline")

// unwanted reports whether c is the start of an instance that nobody waits for any
// more, as its pool has closed or its activation is over.
func (c *call) unwanted() bool { return c.configuring && c.reqCtx.Err() != nil }

// work counts n bytes that a Host Function goes through next. It looks at the
// deadline when they take what the call's Host Functions went through since
// the last look above stepBytes, and ends the call past it.
func (c *call) work(n int) {
	if c.worked+n > stepBytes {
		if c.timer != nil && c.timer.over() || c.unwanted() {
			panic(errOverdue)
		}
		c.worked = 0
	}
	c.worked += n
}

// pieces yields b, guest memory or what is copied there, in pieces of at most
// stepBytes, each of them counted by work before the loop's body goes through
// it.
func (c *call) pieces(b []byte) iter.Seq[[]byte] {
	return func(yield func([]byte) bool) {
		for len(b) > 0 {
			n := min(len(b), stepBytes)
			c.work(n)
			if !yield(b[:n]) {
				return
			}
			b = b[n:]
		}
	}
}

// copyBytes copies src to dst, which has room for it.
func (c *call) copyBytes(dst, src []byte) {
	for piece := range c.pieces(src) {
		dst = dst[copy(dst, piece):]
	}
}

// sum returns what h, a hash or an HMAC, makes of b.
func (c *call) sum(h hash.Hash, b []byte) []byte {
	for piece := range c.pieces(b) {
		h.Write(piece)
	}
	return h.Sum(nil)
}
