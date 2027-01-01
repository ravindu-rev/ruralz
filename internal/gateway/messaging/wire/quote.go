// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package wire

import "strconv"

// mostSaid is how much of what a broker says goes to the log (target).
const mostSaid = 256

// Quote returns what a broker said as an error can hold it: in quotes, and cut
// where it is long.
func Quote(text string) string {
	if len(text) > mostSaid {
		return strconv.Quote(text[:mostSaid]) + "..."
	}
	return strconv.Quote(text)
}
