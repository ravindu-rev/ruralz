// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ulid

import (
	"bytes"
	"errors"
	"testing"
	"time"
)

// TestAfter checks that a ULID made after another sorts after it whatever
// the clock and the random part say.
func TestAfter(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_000)
	made := func(at time.Time, fill byte) ULID {
		t.Helper()
		u, err := New(at, bytes.NewReader(bytes.Repeat([]byte{fill}, 10)))
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	full := ULID(bytes.Repeat([]byte{0xff}, 16))
	next := made(now, 0x00)
	next[15] = 1
	carried := made(now, 0xff)
	carried[5]++
	copy(carried[6:], make([]byte, 10))
	for name, tc := range map[string]struct {
		prev    ULID
		now     time.Time
		entropy byte
		want    ULID
		err     error
	}{
		"no ULID before":          {ULID{}, now, 0x05, made(now, 0x05), nil},
		"a later time":            {made(now.Add(-time.Millisecond), 0xff), now, 0x00, made(now, 0x00), nil},
		"a larger random part":    {made(now, 0x01), now, 0x02, made(now, 0x02), nil},
		"an equal one":            {made(now, 0x00), now, 0x00, next, nil},
		"a carry into the time":   {made(now, 0xff), now, 0x00, carried, nil},
		"a clock behind":          {made(now, 0x00), now.Add(-time.Hour), 0xff, next, nil},
		"the last ULID there is":  {full, now, 0x00, ULID{}, ErrOverflow},
		"a time out of the range": {ULID{}, time.UnixMilli(-1), 0x00, ULID{}, ErrTimeRange},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := After(tc.prev, tc.now, bytes.NewReader(bytes.Repeat([]byte{tc.entropy}, 10)))
			if !errors.Is(err, tc.err) || got != tc.want {
				t.Fatalf("After(%v) = %v, %v; want %v, %v", tc.prev, got, err, tc.want, tc.err)
			}
			if err == nil && got.Compare(tc.prev) <= 0 {
				t.Errorf("%v does not sort after %v", got, tc.prev)
			}
		})
	}
}
