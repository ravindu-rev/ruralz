// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package statestore

import "time"

// ClockSkew is how far apart the clocks of a Node and of the State Store may
// be where the entry MAC is in use, 60 s (target), as for the times of a
// token. A Node whose clock is further off neither serves a cache entry nor
// stores one, and an entry whose sealed time is further from the time beside
// it is a miss (docs/architecture/08-security-and-identity.md "Secrets" rule
// 9).
const ClockSkew = time.Minute

// ClocksAgree reports whether the clock of a Node, which reads node, and the
// State Store's, which reads server in Unix milliseconds, are at most
// ClockSkew apart. What the State Store says of the time is the one thing that
// the tags of entries cannot bear out.
func ClocksAgree(node time.Time, server int64) bool {
	return near(server, node.UnixMilli())
}

// Timely reports whether the time sealed in an entry bears out stored, the
// time beside it by which its age counts. They are the same instant, sealed by
// the clock of the Node that stored the entry and stored by the State Store's,
// so they are at most ClockSkew apart, and neither lies further than that
// ahead of server, the State Store's time now. All are Unix milliseconds.
func Timely(sealed, stored, server int64) bool {
	latest := server + ClockSkew.Milliseconds()
	return near(stored, sealed) && stored <= latest && sealed <= latest
}

// near reports whether t is at most ClockSkew from around, both in Unix
// milliseconds. It never computes with t, which may be any number at all and
// would overflow.
func near(t, around int64) bool {
	skew := ClockSkew.Milliseconds()
	return around-skew <= t && t <= around+skew
}
