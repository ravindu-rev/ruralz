// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package httpfield

import (
	"testing"
	"time"
)

// TestParseLifetime checks the values of a max-age in Surrogate-Control and Edge-Control: a
// number of seconds, one with a unit, and a sum of two, each at most 2^31 seconds. Nothing
// else counts as one.
func TestParseLifetime(t *testing.T) {
	const day = 24 * time.Hour
	for _, tt := range []struct {
		value        string
		fresh, stale time.Duration
		ok           bool
	}{
		{"60", time.Minute, 0, true},
		{"0", 0, 0, true},
		{"007", 7 * time.Second, 0, true},
		{"45s", 45 * time.Second, 0, true},
		{"5m", 5 * time.Minute, 0, true},
		{"2h", 2 * time.Hour, 0, true},
		{"1d", day, 0, true},
		{"60+30", time.Minute, 30 * time.Second, true},
		{"0+30", 0, 30 * time.Second, true},
		{"1d+10m", day, 10 * time.Minute, true},
		{"60+1h", time.Minute, time.Hour, true},

		{"2147483648", MaxLifetime, 0, true},
		{"2147483649", MaxLifetime, 0, true},
		{"99999999999999999999999999", MaxLifetime, 0, true},
		{"24855d", 24855 * day, 0, true},
		{"24856d", MaxLifetime, 0, true},
		{"99999999999999999999999999d", MaxLifetime, 0, true},
		{"60+99999999999999999999h", time.Minute, MaxLifetime, true},

		{"", 0, 0, false},
		{"d", 0, 0, false},
		{"+", 0, 0, false},
		{"60+", 0, 0, false},
		{"+30", 0, 0, false},
		{"60+x", 0, 0, false},
		{"60+30+10", 0, 0, false},
		{"60 + 30", 0, 0, false},
		{" 60", 0, 0, false},
		{"-5", 0, 0, false},
		{"1.5", 0, 0, false},
		{"1e3", 0, 0, false},
		{"1D", 0, 0, false},
		{"1w", 0, 0, false},
		{"5ms", 0, 0, false},
		{"1d12h", 0, 0, false},
		{`"60"`, 0, 0, false},
		{"60;edge", 0, 0, false},
		{"off", 0, 0, false},
	} {
		l, ok := ParseLifetime(tt.value)
		if ok != tt.ok || l.Fresh != tt.fresh || l.Stale != tt.stale {
			t.Errorf("ParseLifetime(%q) = %v and %v, %t; want %v and %v, %t", tt.value, l.Fresh, l.Stale, ok, tt.fresh, tt.stale, tt.ok)
		}
	}
}

// TestLifetimeLess checks what an age leaves of a lifetime, as the text that goes out: whole
// seconds, rounded down, in the form in which the value came, and never below 0. The second
// number of a sum starts to run where the first has ended.
func TestLifetimeLess(t *testing.T) {
	for _, tt := range []struct {
		value string
		age   time.Duration
		want  string
	}{
		{"60", 10 * time.Second, "50"},
		{"60", 10*time.Second + time.Millisecond, "49"},
		{"60", time.Minute, "0"},
		{"60", time.Hour, "0"},
		{"60", 0, "60"},
		{"60", -time.Hour, "60"},
		{"1d", 10 * time.Second, "86390s"},
		{"90s", 10 * time.Second, "80s"},
		{"5m", time.Hour, "0s"},
		{"60+30", 10 * time.Second, "50+30"},
		{"60+30", 70 * time.Second, "0+20"},
		{"60+30", 90 * time.Second, "0+0"},
		{"60+30", time.Hour, "0+0"},
		{"1h+30", time.Second, "3599s+30s"},
		{"60+1m", 70 * time.Second, "0s+50s"},
		{"99999999999999999999", time.Second, "2147483647"},
	} {
		l, ok := ParseLifetime(tt.value)
		if !ok {
			t.Fatalf("ParseLifetime(%q) fails", tt.value)
		}
		if got := l.Less(tt.age).String(); got != tt.want {
			t.Errorf("%q less %v = %q, want %q", tt.value, tt.age, got, tt.want)
		}
	}
	if got := (Lifetime{}).String(); got != "0" {
		t.Errorf("a value that is none = %q, want 0", got)
	}
}
