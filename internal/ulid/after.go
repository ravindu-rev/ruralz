// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ulid

import (
	"io"
	"time"
)

// After returns a new ULID for now that sorts after prev: New's, or prev's
// successor when that does not sort after it, as within prev's millisecond
// or on a clock behind the one that made prev. Records whose keys end in a
// ULID keep the order they were made in that way.
func After(prev ULID, now time.Time, entropy io.Reader) (ULID, error) {
	u, err := New(now, entropy)
	if err != nil || u.Compare(prev) > 0 {
		return u, err
	}
	u = prev
	for i := len(u) - 1; i >= 0; i-- {
		u[i]++
		if u[i] != 0 {
			return u, nil
		}
	}
	return ULID{}, ErrOverflow
}
