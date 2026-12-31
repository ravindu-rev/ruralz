// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revalidate

import (
	"net/http"
	"slices"
	"testing"
	"time"
)

// TestSetAge checks that a stored response gets its Age, and that the lifetimes in the
// fields older than targeted ones lose it, never below 0. A lifetime that nobody can read
// becomes 0. Everything else that these fields say stays as it is, and so do the fields whose
// caches know Age.
func TestSetAge(t *testing.T) {
	const surrogate, edge, accel = "Surrogate-Control", "Edge-Control", "X-Accel-Expires"
	for _, tt := range []struct {
		name  string
		age   time.Duration
		field string
		// lines has those of the stored field, and want those that go out.
		lines, want []string
	}{
		{"a lifetime", sec(10), surrogate, []string{"max-age=3600"}, []string{"max-age=3590"}},
		{"a lifetime that has ended", sec(70), surrogate, []string{"max-age=60"}, []string{"max-age=0"}},
		{"a lifetime above 2^31", sec(10), surrogate, []string{"max-age=99999999999"}, []string{"max-age=2147483638"}},
		{"an age of more than whole seconds", sec(10) + 900*time.Millisecond, surrogate, []string{"max-age=3600"}, []string{"max-age=3590"}},
		{"no age", 900 * time.Millisecond, surrogate, []string{"max-age=1d, s-maxage=soon"}, []string{"max-age=1d, s-maxage=soon"}},
		{"no age and a clock that went back", -time.Hour, surrogate, []string{"max-age=60"}, []string{"max-age=60"}},
		{"a sum", sec(10), surrogate, []string{"max-age=60+30"}, []string{"max-age=50+30"}},
		{"a sum in its second part", sec(70), surrogate, []string{"max-age=60+30"}, []string{"max-age=0+20"}},
		{"a sum that has ended", sec(100), surrogate, []string{"max-age=60+30"}, []string{"max-age=0+0"}},
		{"a unit", sec(10), surrogate, []string{"max-age=1h"}, []string{"max-age=3590s"}},
		{"stale windows of a fresh response", sec(10), surrogate, []string{"max-age=60, stale-while-revalidate=30, stale-if-error=x"}, []string{"max-age=50, stale-while-revalidate=30, stale-if-error=x"}},
		{"stale windows of a stale response", sec(70), surrogate, []string{"max-age=60, stale-while-revalidate=30, stale-if-error=5m"}, []string{"max-age=0, stale-while-revalidate=20, stale-if-error=290s"}},
		{"stale windows that have ended", sec(100), surrogate, []string{"max-age=60, stale-while-revalidate=30, stale-if-error=x"}, []string{"max-age=0, stale-while-revalidate=0, stale-if-error=0"}},
		{"a stale window on another line", sec(70), surrogate, []string{"stale-while-revalidate=30", "max-age=60"}, []string{"stale-while-revalidate=20", "max-age=0"}},
		{"a stale window alone", sec(70), surrogate, []string{"stale-while-revalidate=30"}, []string{"stale-while-revalidate=30"}},
		{"a lifetime for one cache", sec(70), surrogate, []string{"max-age=60, max-age=3600;edge, stale-while-revalidate=30"}, []string{"max-age=0, max-age=3530;edge, stale-while-revalidate=20"}},
		{"a name in capitals and spaces", sec(10), surrogate, []string{"Max-Age = 60 ,\tS-MAXAGE=20"}, []string{"Max-Age =50,\tS-MAXAGE=10"}},
		{"what is no lifetime", sec(10), surrogate, []string{`no-store, content="ESI/1.0, max-age=60", max-age=60,, x-max-age=60`}, []string{`no-store, content="ESI/1.0, max-age=60", max-age=50,, x-max-age=60`}},
		{"a word for a number", sec(10), surrogate, []string{"max-age=soon, content=x"}, []string{"max-age=0, content=x"}},
		{"a number in quotes", sec(10), surrogate, []string{`max-age="60"`}, []string{"max-age=0"}},
		{"a sign", sec(10), surrogate, []string{"max-age=-5"}, []string{"max-age=0"}},
		{"no number", sec(10), surrogate, []string{"max-age, stale-if-error=30"}, []string{"max-age=0, stale-if-error=20"}},
		{"a string without an end", sec(10), surrogate, []string{`content="ESI/1.0, max-age=60`, "max-age=60"}, []string{"no-store", "max-age=50"}},
		{"an empty line", sec(10), surrogate, []string{""}, []string{""}},

		{"the fields of an edge", sec(10), edge, []string{"!no-store, cache-maxage=7d, downstream-ttl=60m, dca=esi"}, []string{"!no-store, cache-maxage=604790s, downstream-ttl=60m, dca=esi"}},
		{"a max-age for an edge", sec(10), edge, []string{"max-age=60", "max-age=5"}, []string{"max-age=50", "max-age=0"}},

		{"a number of seconds", sec(10), accel, []string{"3600"}, []string{"3590"}},
		{"fewer seconds than the age", sec(10), accel, []string{"5"}, []string{"0"}},
		{"no seconds", sec(10), accel, []string{"0"}, []string{"0"}},
		{"two lines", sec(10), accel, []string{"60", " 30"}, []string{"50", "20"}},
		{"a time", sec(10), accel, []string{"@1793350800"}, []string{"@1793350800"}},
		{"a word for a time", sec(10), accel, []string{"@soon", "@"}, []string{"0", "0"}},
		{"a word", sec(10), accel, []string{"off"}, []string{"0"}},
		{"a unit that the field does not know", sec(10), accel, []string{"5m"}, []string{"0"}},
		{"seconds below 0", sec(10), accel, []string{"-5"}, []string{"0"}},
		{"no value", sec(10), accel, []string{""}, []string{""}},
		{"no age and a word", 0, accel, []string{"off"}, []string{"off"}},

		{"Cache-Control", sec(10), "Cache-Control", []string{"max-age=60, s-maxage=30"}, []string{"max-age=60, s-maxage=30"}},
		{"a targeted field", sec(10), "Cdn-Cache-Control", []string{"max-age=60"}, []string{"max-age=60"}},
	} {
		h := http.Header{tt.field: slices.Clone(tt.lines), "Age": {"7"}, "Etag": {`"v1"`}}
		SetAge(h, tt.age)
		want := http.Header{tt.field: tt.want, "Age": {FormatAge(tt.age)}, "Etag": {`"v1"`}}
		if !equalHeader(h, want) {
			t.Errorf("%s: SetAge(%q, %v) = %q, want %q", tt.name, tt.lines, tt.age, h, want)
		}
	}
}
