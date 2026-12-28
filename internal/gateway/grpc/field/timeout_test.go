// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package field

import (
	"math"
	"testing"
	"time"
)

func TestTimeout(t *testing.T) {
	for v, want := range map[string]time.Duration{
		"1H": time.Hour, "2M": 2 * time.Minute, "3S": 3 * time.Second, "4m": 4 * time.Millisecond,
		"5u": 5 * time.Microsecond, "6n": 6, "0S": 0, "00000001S": time.Second, "99999999S": 99999999 * time.Second,
		"99999999H": math.MaxInt64, "2562048H": math.MaxInt64, "2562047H": 2562047 * time.Hour,
	} {
		if got, err := Timeout(v); err != nil || got != want {
			t.Errorf("Timeout(%q) = %v, %v; want %v", v, got, err, want)
		}
	}
	for _, v := range []string{"", "S", "1", "1s", "1h", "-1S", "+1S", " 1S", "1S ", "1.5S", "123456789S", "1SS", "\u0661S", "1_0S"} {
		if got, err := Timeout(v); err == nil {
			t.Errorf("Timeout(%q) = %v, want an error", v, got)
		}
	}
}

func TestConnectTimeout(t *testing.T) {
	for v, want := range map[string]time.Duration{
		"0": 0, "1": time.Millisecond, "9999999999": 9999999999 * time.Millisecond, "0000000010": 10 * time.Millisecond,
	} {
		if got, err := ConnectTimeout(v); err != nil || got != want {
			t.Errorf("ConnectTimeout(%q) = %v, %v; want %v", v, got, err, want)
		}
	}
	for _, v := range []string{"", "1S", "-1", "+1", " 1", "1 ", "1e3", "12345678901", "0x1"} {
		if got, err := ConnectTimeout(v); err == nil {
			t.Errorf("ConnectTimeout(%q) = %v, want an error", v, got)
		}
	}
}

// FuzzTimeout checks that a time that is read is never negative and that no
// input is too much for the readers.
func FuzzTimeout(f *testing.F) {
	for _, v := range []string{"1H", "99999999H", "0n", "x", "", "9999999999", "-1S"} {
		f.Add(v)
	}
	f.Fuzz(func(t *testing.T, v string) {
		for _, read := range []func(string) (time.Duration, error){Timeout, ConnectTimeout} {
			if d, err := read(v); err == nil && (d < 0 || len(v) > 10) {
				t.Errorf("%q reads as %v", v, d)
			}
		}
	})
}
