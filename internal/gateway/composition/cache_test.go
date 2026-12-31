// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package composition

import (
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// stepHeader is one merged step's response header and timing: sent and
// received are offsets from epoch.
type stepHeader struct {
	h              http.Header
	sent, received time.Duration
}

// fresh returns a step answered at once with Cache-Control cc.
func fresh(cc string) stepHeader {
	return stepHeader{h: http.Header{"Cache-Control": {cc}}}
}

// cachingOf returns the fields on caching of the response to x that is made of steps at now
// (an offset from epoch). What PartHeader keeps of the steps gives the same fields as all of
// their headers.
func cachingOf(t *testing.T, x filter.Exchange, steps []stepHeader, now time.Duration) http.Header {
	t.Helper()
	of := func(kept func(http.Header) http.Header) http.Header {
		h, parts := http.Header{}, make([]Part, len(steps))
		for i, s := range steps {
			parts[i] = Part{Header: kept(s.h), Sent: epoch().Add(s.sent), Received: epoch().Add(s.received)}
		}
		SetCaching(h, x, parts, epoch().Add(now))
		return h
	}
	all := of(func(h http.Header) http.Header { return h })
	if kept := of(PartHeader); !maps.EqualFunc(kept, all, slices.Equal) {
		t.Errorf("%v from the fields of PartHeader, and %v from all", kept, all)
	}
	return all
}

// TestMergedCacheControl checks the most restrictive caching of the steps
// a response merges (docs/architecture/03-data-plane.md "Merge rules"
// table, RFC 9111 sections 4.2.1 and 4.2.3).
func TestMergedCacheControl(t *testing.T) {
	const yearOne = "Mon, 01 Jan 0001 00:00:00 GMT"
	date := epoch().Format(http.TimeFormat)
	tests := []struct {
		name  string
		steps []stepHeader
		now   time.Duration
		want  string
	}{
		{"least max-age", []stepHeader{fresh("max-age=60"), fresh("max-age=30")}, 0, "max-age=30"},
		{"no-store wins", []stepHeader{fresh("max-age=60"), fresh("no-store, max-age=30")}, 0, "no-store"},
		{"no explicit freshness", []stepHeader{fresh("max-age=60"), fresh("public")}, 0, "no-store"},
		{"no Cache-Control at all", []stepHeader{fresh("max-age=60"), {h: http.Header{}}}, 0, "no-store"},
		{"private from one step", []stepHeader{fresh("public, max-age=60"), fresh("private, max-age=60")}, 0, "private, max-age=60"},
		{"private from Set-Cookie", []stepHeader{fresh("public, max-age=60"), {h: http.Header{"Cache-Control": {"public, max-age=60"}, "Set-Cookie": {"s=1"}}}}, 0, "private, max-age=60"},
		{"public only when every step has it", []stepHeader{fresh("public, max-age=60"), fresh("max-age=60")}, 0, "max-age=60"},
		{"public everywhere", []stepHeader{fresh("public, max-age=60"), fresh("Public, max-age=90")}, 0, "public, max-age=60"},
		{"revalidation directives from any step", []stepHeader{fresh("no-cache, max-age=60"), fresh("must-revalidate, proxy-revalidate, max-age=60")}, 0, "no-cache, must-revalidate, proxy-revalidate, max-age=60"},
		{"qualified no-cache and private", []stepHeader{fresh(`no-cache="Set-Cookie, X", private="Y", max-age=60`)}, 0, "private, no-cache, max-age=60"},
		{"Expires minus Date", []stepHeader{fresh("max-age=600"), {h: http.Header{"Date": {date}, "Expires": {epoch().Add(120 * time.Second).Format(http.TimeFormat)}}}}, 0, "max-age=120"},
		{"invalid Expires is already expired", []stepHeader{fresh("max-age=600"), {h: http.Header{"Expires": {"0"}}}}, 0, "max-age=0"},
		{"the earlier of two Expires dates", []stepHeader{{h: http.Header{"Date": {date}, "Expires": {epoch().Add(120 * time.Second).Format(http.TimeFormat), epoch().Add(30 * time.Second).Format(http.TimeFormat)}}}}, 0, "max-age=30"},
		{"max-age over Expires", []stepHeader{{h: http.Header{"Cache-Control": {"max-age=50"}, "Date": {date}, "Expires": {epoch().Add(time.Hour).Format(http.TimeFormat)}}}}, 0, "max-age=50"},
		{"Expires in the year 1", []stepHeader{{h: http.Header{"Date": {date}, "Expires": {yearOne}}}}, time.Second, "max-age=0"},
		{"Expires in the year 9999", []stepHeader{{h: http.Header{"Date": {date}, "Expires": {"Fri, 31 Dec 9999 23:59:59 GMT"}}}}, 0, "max-age=2147483648"},
		{"Date in the year 1", []stepHeader{{h: http.Header{"Cache-Control": {"max-age=1"}, "Date": {yearOne}}}}, time.Minute, "max-age=0"},
		{"Age value less", []stepHeader{{h: http.Header{"Cache-Control": {"max-age=60"}, "Age": {"25"}}}}, 0, "max-age=35"},
		{"the most of two Age values", []stepHeader{{h: http.Header{"Cache-Control": {"max-age=60"}, "Age": {"5, 25"}}}}, 0, "max-age=35"},
		{"an Age that is not valid", []stepHeader{{h: http.Header{"Cache-Control": {"max-age=60"}, "Age": {"old"}}}}, 0, "max-age=60"},
		{"response delay counts", []stepHeader{{h: http.Header{"Cache-Control": {"max-age=60"}}, sent: 0, received: 10 * time.Second}}, 10 * time.Second, "max-age=50"},
		{"apparent age from Date", []stepHeader{{h: http.Header{"Cache-Control": {"max-age=60"}, "Date": {date}}, sent: 40 * time.Second, received: 40 * time.Second}}, 40 * time.Second, "max-age=20"},
		{"resident time counts", []stepHeader{fresh("max-age=60")}, 15 * time.Second, "max-age=45"},
		{"freshness spent", []stepHeader{{h: http.Header{"Cache-Control": {"max-age=10"}, "Age": {"30"}}}}, 0, "max-age=0"},
		{"s-maxage from one step", []stepHeader{fresh("max-age=60, s-maxage=300"), fresh("max-age=90")}, 0, "max-age=60, s-maxage=90"},
		{"s-maxage least", []stepHeader{fresh("max-age=60, s-maxage=300"), fresh("max-age=90, s-maxage=200")}, 0, "max-age=60, s-maxage=200"},
		{"only s-maxage leaves no private freshness", []stepHeader{fresh("s-maxage=100"), fresh("max-age=60")}, 0, "max-age=0, s-maxage=60"},
		{"stale directives when every step sets them", []stepHeader{fresh("max-age=60, stale-while-revalidate=30, stale-if-error=600"), fresh("max-age=60, stale-while-revalidate=10, stale-if-error=60")}, 0, "max-age=60, stale-while-revalidate=10, stale-if-error=60"},
		{"stale directives dropped when a step lacks them", []stepHeader{fresh("max-age=60, stale-while-revalidate=30"), fresh("max-age=60, stale-if-error=60")}, 0, "max-age=60"},
		{"least of a repeated directive", []stepHeader{{h: http.Header{"Cache-Control": {"max-age=90, stale-if-error=9", "max-age=20, stale-if-error=5, stale-if-error=soon"}}}}, 0, "max-age=20, stale-if-error=5"},
		{"a parameter behind a limit", []stepHeader{fresh("max-age=60, no-store;by=cms")}, 0, "no-store"},
		{"a semicolon in the place of a comma", []stepHeader{fresh("private; no-cache, max-age=60")}, 0, "no-store"},
		{"a quoted string without an end", []stepHeader{fresh(`max-age=60, community="x, no-store`)}, 0, "no-store"},
		{"a limit in a quoted string", []stepHeader{fresh(`max-age=60, community="x, no-store;y"`)}, 0, "max-age=60"},
		{"an empty directive", []stepHeader{fresh("max-age=60, ,")}, 0, "max-age=60"},
		{"invalid max-age is stale", []stepHeader{fresh("max-age=soon")}, 0, "max-age=0"},
		{"quoted value", []stepHeader{fresh(`max-age="40"`)}, 0, "max-age=40"},
		{"delta-seconds above 2^31", []stepHeader{fresh("max-age=99999999999")}, 0, "max-age=2147483648"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := cachingOf(t, exchange(http.MethodGet, "/v1", ""), tt.steps, tt.now).Get("Cache-Control"); got != tt.want {
				t.Errorf("Cache-Control = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestMergedCacheControlOfAnAuthorizedRequest checks that the answer to a
// request with Authorization is private unless each step lets a shared cache
// keep its own (RFC 9111 section 3.5): what one step allows for its answer
// never gives another's to somebody else.
func TestMergedCacheControlOfAnAuthorizedRequest(t *testing.T) {
	bearer := exchange(http.MethodGet, "/v1", "")
	bearer.Hdr = http.Header{"Authorization": {"Bearer t"}}
	removed := exchange(http.MethodGet, "/v1", "")
	removed.ReceivedV.Authorized = true
	known := exchange(http.MethodGet, "/v1", "")
	known.Ident = &filter.Identity{Method: filter.MethodAPIKey, Policy: "key", Principal: "key:acme"}
	plain := exchange(http.MethodGet, "/v1", "")
	tests := []struct {
		name  string
		x     filter.Exchange
		steps []stepHeader
		want  string
	}{
		{"s-maxage of one step", bearer, []stepHeader{fresh("s-maxage=300, max-age=300"), fresh("max-age=60")}, "private, max-age=60, s-maxage=60"},
		{"must-revalidate of one step", bearer, []stepHeader{fresh("max-age=60"), fresh("must-revalidate, max-age=60")}, "private, must-revalidate, max-age=60"},
		{"public of one step", bearer, []stepHeader{fresh("public, max-age=60"), fresh("max-age=60")}, "private, max-age=60"},
		{"proxy-revalidate allows nothing", bearer, []stepHeader{fresh("public, max-age=60"), fresh("proxy-revalidate, max-age=60")}, "private, proxy-revalidate, max-age=60"},
		{"freshness from Expires allows nothing", bearer, []stepHeader{fresh("s-maxage=60"), {h: http.Header{"Date": {epoch().Format(http.TimeFormat)}, "Expires": {epoch().Add(time.Minute).Format(http.TimeFormat)}}}}, "private, max-age=0, s-maxage=60"},
		{"no step", bearer, []stepHeader{fresh("max-age=60"), fresh("max-age=90")}, "private, max-age=60"},
		{"each step in its own way", bearer, []stepHeader{fresh("public, max-age=60"), fresh("s-maxage=90, max-age=90"), fresh("must-revalidate, max-age=70")}, "must-revalidate, max-age=60, s-maxage=60"},
		{"public of every step", bearer, []stepHeader{fresh("public, max-age=60"), fresh("public, max-age=90")}, "public, max-age=60"},
		{"Authorization that a Policy removed", removed, []stepHeader{fresh("s-maxage=300, max-age=300"), fresh("max-age=60")}, "private, max-age=60, s-maxage=60"},
		{"an identity without the field", known, []stepHeader{fresh("s-maxage=300, max-age=300"), fresh("max-age=60")}, "max-age=60, s-maxage=60"},
		{"no credentials", plain, []stepHeader{fresh("s-maxage=300, max-age=300"), fresh("max-age=60")}, "max-age=60, s-maxage=60"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := cachingOf(t, tt.x, tt.steps, 0).Get("Cache-Control"); got != tt.want {
				t.Errorf("Cache-Control = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestMergedTargetedFields checks the fields by which only some caches go: a response that
// is made of steps has each one that a step has, with what is left of the strictest. What
// cannot be read in one never counts as a longer lifetime
// (docs/architecture/03-data-plane.md "Merge rules").
func TestMergedTargetedFields(t *testing.T) {
	const public, privately = "Cache-Control: public, max-age=600", "Cache-Control: private, max-age=60"
	of := func(lines ...string) stepHeader { return stepHeader{h: fields(lines...)} }
	past, soon, later := unix(-time.Second), unix(30*time.Second), unix(time.Hour)
	tests := []struct {
		name  string
		steps []stepHeader
		want  []string
	}{
		{"of the only step", []stepHeader{of(public, "CDN-Cache-Control: no-store")}, []string{public, "Cdn-Cache-Control: no-store"}},
		{"of one of two steps", []stepHeader{of(public), of("Cache-Control: max-age=60", "CDN-Cache-Control: private, max-age=30")}, []string{"Cache-Control: max-age=60", "Cdn-Cache-Control: private, max-age=30"}},
		{"unknown directives", []stepHeader{of(public, "CDN-Cache-Control: max-age=30, acme=x")}, []string{public, "Cdn-Cache-Control: max-age=30"}},
		{"a limit with a parameter", []stepHeader{of(public, "CDN-Cache-Control: max-age=30, no-store;by=cms")}, []string{public, "Cdn-Cache-Control: no-store"}},
		{"nothing but unknown directives", []stepHeader{of(public, "CDN-Cache-Control: acme")}, []string{public, "Cdn-Cache-Control: no-store"}},

		// A cache passes over a field that is no dictionary, and then goes by another one.
		{"a name in capitals", []stepHeader{of(privately, "CDN-Cache-Control: Max-Age=30")}, []string{privately, "Cdn-Cache-Control: private, max-age=30"}},
		{"a name with a space behind it", []stepHeader{of(privately, "CDN-Cache-Control: max-age =30")}, []string{privately, "Cdn-Cache-Control: private, max-age=30"}},
		{"a name that starts with a digit", []stepHeader{of(privately, "CDN-Cache-Control: max-age=30, 1st")}, []string{privately, "Cdn-Cache-Control: private, max-age=30"}},
		{"a comma without a directive", []stepHeader{of(privately, "CDN-Cache-Control: max-age=30,")}, []string{privately, "Cdn-Cache-Control: private, max-age=30"}},
		{"a line without a directive", []stepHeader{of(privately, "CDN-Cache-Control: max-age=30", "CDN-Cache-Control: ")}, []string{privately, "Cdn-Cache-Control: private, max-age=30"}},
		{"a number that is too long", []stepHeader{of(privately, "CDN-Cache-Control: max-age=1000000000000000")}, []string{privately, "Cdn-Cache-Control: private, max-age=60"}},
		{"a number in quotes", []stepHeader{of(privately, `CDN-Cache-Control: max-age="30"`)}, []string{privately, "Cdn-Cache-Control: private, max-age=0"}},
		{"a unit that only the older fields know", []stepHeader{of(public, "CDN-Cache-Control: max-age=1d")}, []string{public, "Cdn-Cache-Control: max-age=0"}},
		{"a sum that only the older fields know", []stepHeader{of(public, "CDN-Cache-Control: max-age=60+30")}, []string{public, "Cdn-Cache-Control: max-age=0"}},
		{"a limit for some fields", []stepHeader{of(public, `CDN-Cache-Control: no-cache="X-User", max-age=30`)}, []string{public, "Cdn-Cache-Control: no-cache, max-age=30"}},
		{"a public that is taken back", []stepHeader{of(public, "CDN-Cache-Control: public=?0, max-age=30")}, []string{public, "Cdn-Cache-Control: no-store"}},
		{"a must-revalidate that is taken back", []stepHeader{of(public, "CDN-Cache-Control: must-revalidate=?0, max-age=30")}, []string{public, "Cdn-Cache-Control: no-store"}},

		{"Surrogate-Control of the only step", []stepHeader{of(privately, "Surrogate-Control: max-age=3600")}, []string{privately, "Surrogate-Control: max-age=3600"}},
		{"Surrogate-Control beside a private step", []stepHeader{of(public, "Surrogate-Control: max-age=3600"), of(privately)}, []string{privately, "Surrogate-Control: no-store"}},
		{"Surrogate-Control that is private", []stepHeader{of(public, "Surrogate-Control: private, max-age=60")}, []string{public, "Surrogate-Control: no-store"}},
		{"Surrogate-Control that is to ask each time", []stepHeader{of(public, "Surrogate-Control: no-cache, max-age=60")}, []string{public, "Surrogate-Control: no-store"}},
		{"Surrogate-Control for remote caches", []stepHeader{of(public, "Surrogate-Control: max-age=60, no-store-remote")}, []string{public, "Surrogate-Control: no-store"}},
		{"Surrogate-Control for one cache", []stepHeader{of(public, "Surrogate-Control: max-age=60, max-age=3600;edge")}, []string{public, "Surrogate-Control: max-age=0"}},
		{"Surrogate-Control with more time behind a plus", []stepHeader{of(public, "Surrogate-Control: max-age=60+30")}, []string{public, "Surrogate-Control: max-age=60"}},
		{"Surrogate-Control with such a sum alone for the caches in front", []stepHeader{of(privately, "Surrogate-Control: max-age=60+30")}, []string{privately, "Surrogate-Control: max-age=60"}},
		{"Surrogate-Control with a sum of two steps", []stepHeader{of(public, "Surrogate-Control: max-age=60+30"), of(public, "Surrogate-Control: max-age=40+600")}, []string{public, "Surrogate-Control: max-age=40"}},
		{"Surrogate-Control in hours", []stepHeader{of(privately, "Surrogate-Control: max-age=2h")}, []string{privately, "Surrogate-Control: max-age=7200"}},
		{"Surrogate-Control in units and a sum", []stepHeader{of(privately, "Surrogate-Control: max-age=1h+1d")}, []string{privately, "Surrogate-Control: max-age=3600"}},
		{"Surrogate-Control with a sum in capitals", []stepHeader{of(privately, "Surrogate-Control: Max-Age=60+30")}, []string{privately, "Surrogate-Control: no-store"}},
		{"Surrogate-Control with a plus and no time behind it", []stepHeader{of(public, "Surrogate-Control: max-age=60+")}, []string{public, "Surrogate-Control: max-age=0"}},
		{"Surrogate-Control with a plus and a word", []stepHeader{of(public, "Surrogate-Control: max-age=60+x")}, []string{public, "Surrogate-Control: max-age=0"}},
		{"Surrogate-Control with a unit elsewhere", []stepHeader{of(public, "Surrogate-Control: max-age=60, s-maxage=1h, stale-if-error=1h")}, []string{public, "Surrogate-Control: max-age=0"}},
		{"Surrogate-Control without a lifetime", []stepHeader{of(public, "Surrogate-Control: must-revalidate")}, []string{public, "Surrogate-Control: no-store"}},
		{"Surrogate-Control with the shared lifetime", []stepHeader{of("Cache-Control: max-age=600, s-maxage=20"), of(public, "Surrogate-Control: max-age=60, stale-if-error=9")}, []string{"Cache-Control: max-age=600, s-maxage=20", "Surrogate-Control: max-age=20"}},
		{"Surrogate-Control with all that both say", []stepHeader{of(public, "Surrogate-Control: max-age=60, immutable, proxy-revalidate, stale-while-revalidate=9"), of(public + ", stale-while-revalidate=5")}, []string{public, "Surrogate-Control: proxy-revalidate, max-age=60, stale-while-revalidate=5"}},
		{"Surrogate-Control about the markup alone", []stepHeader{of("Cache-Control: max-age=600, s-maxage=20", `Surrogate-Control: content="ESI/1.0"`)}, []string{"Cache-Control: max-age=600, s-maxage=20", "Surrogate-Control: max-age=20"}},
		{"Surrogate-Control about the markup too", []stepHeader{of("Cache-Control: no-store", `Surrogate-Control: max-age=60, content="ESI/1.0"`)}, []string{"Cache-Control: no-store", "Surrogate-Control: max-age=60"}},
		{"Surrogate-Control in capitals", []stepHeader{of(privately, "Surrogate-Control: Max-Age=60")}, []string{privately, "Surrogate-Control: no-store"}},

		{"Edge-Control of the only step", []stepHeader{of(privately, "Edge-Control: max-age=60")}, []string{privately, "Edge-Control: max-age=60"}},
		{"Edge-Control in days", []stepHeader{of(public, "Edge-Control: max-age=1d")}, []string{public, "Edge-Control: max-age=86400"}},
		{"Edge-Control in hours", []stepHeader{of(privately, "Edge-Control: max-age=3h")}, []string{privately, "Edge-Control: max-age=10800"}},
		{"Edge-Control in minutes", []stepHeader{of(privately, "Edge-Control: max-age=5m")}, []string{privately, "Edge-Control: max-age=300"}},
		{"Edge-Control in seconds", []stepHeader{of(privately, "Edge-Control: max-age=45s")}, []string{privately, "Edge-Control: max-age=45"}},
		{"Edge-Control with a sum", []stepHeader{of(privately, "Edge-Control: max-age=60+30")}, []string{privately, "Edge-Control: max-age=60"}},
		{"Edge-Control in days less the age of the step", []stepHeader{of(public, "Age: 400", "Edge-Control: max-age=1d")}, []string{"Cache-Control: public, max-age=200", "Edge-Control: max-age=86000"}},
		{"Edge-Control in days beside a step without it", []stepHeader{of(public, "Edge-Control: max-age=1d"), of("Cache-Control: max-age=60")}, []string{"Cache-Control: max-age=60", "Edge-Control: max-age=60"}},
		{"Edge-Control in the units of two steps", []stepHeader{of(public, "Edge-Control: max-age=1h"), of(public, "Edge-Control: max-age=30m")}, []string{public, "Edge-Control: max-age=1800"}},
		{"Edge-Control twice in units", []stepHeader{of(public, "Edge-Control: max-age=1h, max-age=30m")}, []string{public, "Edge-Control: max-age=1800"}},
		{"Edge-Control in two units at once", []stepHeader{of(public, "Edge-Control: max-age=1d12h")}, []string{public, "Edge-Control: max-age=0"}},
		{"Edge-Control in a unit in capitals", []stepHeader{of(public, "Edge-Control: max-age=1D")}, []string{public, "Edge-Control: max-age=0"}},
		{"Edge-Control in a unit that there is not", []stepHeader{of(public, "Edge-Control: max-age=1w")}, []string{public, "Edge-Control: max-age=0"}},
		{"Edge-Control in more days than a cache may count", []stepHeader{of(public, "Edge-Control: max-age=99999d")}, []string{public, "Edge-Control: max-age=600"}},
		{"Edge-Control that takes back a limit", []stepHeader{of(public, "Edge-Control: !no-store, max-age=60")}, []string{public, "Edge-Control: no-store"}},
		{"Edge-Control past the cache", []stepHeader{of(public, "Edge-Control: max-age=60, bypass-cache")}, []string{public, "Edge-Control: no-store"}},
		{"Edge-Control with a second lifetime", []stepHeader{of(public, "Edge-Control: max-age=60, cache-maxage=10")}, []string{public, "Edge-Control: no-store"}},

		{"X-Accel-Expires of the only step", []stepHeader{of(privately, "X-Accel-Expires: 3600")}, []string{privately, "X-Accel-Expires: 3600"}},
		{"X-Accel-Expires beside a shorter shared lifetime", []stepHeader{of(public, "X-Accel-Expires: 3600"), of("Cache-Control: max-age=600, s-maxage=20")}, []string{"Cache-Control: max-age=600, s-maxage=20", "X-Accel-Expires: 20"}},
		{"X-Accel-Expires at a time", []stepHeader{of(public, "X-Accel-Expires: @"+soon)}, []string{public, "X-Accel-Expires: 30"}},
		{"X-Accel-Expires at a later time than the Date", []stepHeader{of(public, "Date: "+epoch().Add(10*time.Second).Format(http.TimeFormat), "X-Accel-Expires: @"+soon)}, []string{public, "X-Accel-Expires: 20"}},
		{"X-Accel-Expires at two times", []stepHeader{of(public, "X-Accel-Expires: @"+soon), of(public, "X-Accel-Expires: @"+later)}, []string{public, "X-Accel-Expires: 30"}},
		{"X-Accel-Expires at a time that has passed", []stepHeader{of(public, "X-Accel-Expires: @"+past)}, []string{public, "X-Accel-Expires: 0"}},
		{"X-Accel-Expires at a time far ahead", []stepHeader{of(public, "X-Accel-Expires: @99999999999")}, []string{public, "X-Accel-Expires: 2147483648"}},
		{"X-Accel-Expires at no time", []stepHeader{of(public, "X-Accel-Expires: @1000000000000000")}, []string{public, "X-Accel-Expires: 0"}},
		{"X-Accel-Expires 0", []stepHeader{of(public, "X-Accel-Expires: 0")}, []string{public, "X-Accel-Expires: 0"}},
		{"X-Accel-Expires off", []stepHeader{of(public, "X-Accel-Expires: off")}, []string{public, "X-Accel-Expires: 0"}},
		{"X-Accel-Expires below 0", []stepHeader{of(public, "X-Accel-Expires: -5")}, []string{public, "X-Accel-Expires: 0"}},
		{"X-Accel-Expires in minutes", []stepHeader{of(public, "X-Accel-Expires: 5m")}, []string{public, "X-Accel-Expires: 0"}},
		{"X-Accel-Expires twice", []stepHeader{of(public, "X-Accel-Expires: 60", "X-Accel-Expires: 60")}, []string{public, "X-Accel-Expires: 0"}},
		{"X-Accel-Expires above 2^31", []stepHeader{of("Cache-Control: max-age=1", "X-Accel-Expires: 99999999999")}, []string{"Cache-Control: max-age=1", "X-Accel-Expires: 2147483648"}},
		{"X-Accel-Expires that is too long", []stepHeader{of(public, "X-Accel-Expires: 1000000000000000")}, []string{public, "X-Accel-Expires: 0"}},

		{"as many as there may be", []stepHeader{of(append(numbered(0, 10), public)...), of(append(numbered(10, 16), public, "CDN-Cache-Control: ")...)}, slices.Sorted(slices.Values(append(numbered(0, 16), public)))},
		{"one more", []stepHeader{of(append(numbered(0, 10), public, "Vary: Accept")...), of(append(numbered(10, 16), public, "X-Accel-Expires: 5")...)}, []string{"Cache-Control: no-store", "Vary: Accept"}},
		{"too many of one step", []stepHeader{of(public), of(append(numbered(0, 40), public)...)}, []string{"Cache-Control: no-store"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := cachingOf(t, exchange(http.MethodGet, "/v1", ""), tt.steps, 0)
			if got := keeping(&snapshot.UpstreamResponse{Header: h}); !slices.Equal(got, tt.want) {
				t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tt.want, "\n"))
			}
		})
	}
}

// goesBy returns for how many seconds a shared cache keeps a response with the header section
// h. The cache goes by the first field of these names that h has, else by Cache-Control. A
// strict one passes over a field with capitals, with a comma at its end or that says off.
func goesBy(t *testing.T, h http.Header, names []string, strict bool) int {
	t.Helper()
	value := h.Get("Cache-Control")
	for _, name := range names {
		v := h.Get(name)
		if v != "" && (!strict || v == strings.ToLower(v) && v != "off" && !strings.HasSuffix(v, ",")) {
			value = v
			break
		}
	}
	if n, err := strconv.Atoi(value); err == nil {
		return n
	}
	seconds, shared := 0, false
	for _, d := range strings.Split(value, ",") {
		name, number, _ := strings.Cut(strings.ToLower(strings.TrimSpace(d)), "=")
		switch name {
		case "no-store", "private":
			return 0
		case "max-age", "s-maxage":
			// The second number of a sum is for a stale answer.
			number, _, _ = strings.Cut(number, "+")
			life, err := time.ParseDuration(number)
			if err != nil {
				life, err = time.ParseDuration(number + "s")
			}
			if err != nil {
				t.Fatalf("cannot read %q", value)
			}
			if name == "s-maxage" || !shared {
				seconds, shared = int(life/time.Second), name == "s-maxage"
			}
		}
	}
	return seconds
}

// TestNoCacheKeepsLonger checks each two of these responses as the steps of a composition: no
// shared cache keeps the answer longer than it keeps either of them, whichever fields it goes
// by first. One that knows Cache-Control alone keeps it just as long.
func TestNoCacheKeepsLonger(t *testing.T) {
	var (
		responses = [][]string{
			{"Cache-Control: public, max-age=600"},
			{"Cache-Control: private, max-age=600"},
			{"Cache-Control: max-age=500, s-maxage=20"},
			{"Cache-Control: public, max-age=600", "CDN-Cache-Control: no-store"},
			{"Cache-Control: no-store", "CDN-Cache-Control: max-age=300"},
			{"Cache-Control: public, max-age=600", "Acme-CDN-Cache-Control: max-age=70"},
			{"Cache-Control: public, max-age=600", "Acme-CDN-Cache-Control: max-age=400", "CDN-Cache-Control: max-age=80"},
			{"Cache-Control: public, max-age=600", "Surrogate-Control: max-age=30"},
			{"Cache-Control: public, max-age=60", "Surrogate-Control: max-age=3600", "CDN-Cache-Control: max-age=90"},
			{"Cache-Control: public, max-age=600", "Edge-Control: no-store"},
			{"Cache-Control: public, max-age=600", "Edge-Control: max-age=50", "Acme-CDN-Cache-Control: max-age=40"},
			{"Cache-Control: public, max-age=600", "X-Accel-Expires: 10"},
			{"Cache-Control: private, max-age=60", "X-Accel-Expires: 100", "Surrogate-Control: max-age=110"},
			{"Cache-Control: private, max-age=600", "CDN-Cache-Control: Max-Age=300", "Edge-Control: Max-Age=310"},
			{"Cache-Control: no-store", "Acme-CDN-Cache-Control: max-age=300,"},
			{"Cache-Control: private, max-age=600", "CDN-Cache-Control: max-age=320", "Surrogate-Control: Max-Age=330", "X-Accel-Expires: off"},
			{"Cache-Control: private, max-age=600", "Edge-Control: max-age=2m", "Surrogate-Control: max-age=60+30"},
			{"Cache-Control: public, max-age=600", "Edge-Control: max-age=1h+1h", "Surrogate-Control: max-age=65s"},
			{"Cache-Control: public, max-age=600", "Edge-Control: Max-Age=1h", "Surrogate-Control: Max-Age=2m+60"},
		}
		caches = [][]string{
			nil,
			{"Cdn-Cache-Control"},
			{"Acme-Cdn-Cache-Control", "Cdn-Cache-Control"},
			{"Surrogate-Control"},
			{"Surrogate-Control", "Cdn-Cache-Control"},
			{"Edge-Control", "Acme-Cdn-Cache-Control", "Cdn-Cache-Control"},
			{"X-Accel-Expires"},
		}
		x = exchange(http.MethodGet, "/v1", "")
	)
	for _, first := range responses {
		for _, last := range responses {
			steps := []stepHeader{{h: fields(first...)}, {h: fields(last...)}}
			for kind, answer := range map[string]http.Header{
				"merged":           cachingOf(t, x, steps, 0),
				"of the last step": forwardReplies(t, v1alpha1.CompositionModeSequential, x, says(first...), says(last...)).Header,
			} {
				for _, names := range caches {
					for _, strict := range []bool{false, true} {
						most := min(goesBy(t, steps[0].h, names, strict), goesBy(t, steps[1].h, names, strict))
						if got := goesBy(t, answer, names, strict); got > most || names == nil && got != most {
							t.Errorf("a cache that goes by %q (strict %t) keeps the answer %s for %d s, want %d s\nfirst %q\nlast %q\nanswer %q", names, strict, kind, got, most, first, last, keeping(&snapshot.UpstreamResponse{Header: answer}))
						}
					}
				}
			}
		}
	}
}

// TestMergedVary checks the merged Vary: the union of the steps' names,
// compared ignoring case and kept in their first spelling and order, or *
// when any step has it.
func TestMergedVary(t *testing.T) {
	tests := []struct {
		name  string
		lines [][]string
		want  string
	}{
		{"none", [][]string{nil, nil}, ""},
		{"union", [][]string{{"Accept, Accept-Language"}, {"accept", "Origin"}}, "Accept, Accept-Language, Origin"},
		{"star", [][]string{{"Accept"}, {"*"}}, "*"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var steps []stepHeader
			for _, l := range tt.lines {
				h := http.Header{"Cache-Control": {"max-age=1"}}
				if l != nil {
					h["Vary"] = l
				}
				steps = append(steps, stepHeader{h: h})
			}
			if got := cachingOf(t, exchange(http.MethodGet, "/v1", ""), steps, 0).Get("Vary"); got != tt.want {
				t.Errorf("Vary = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestMergedResponseFields checks that a merged response carries the
// merged Cache-Control and Vary and no other step field.
func TestMergedResponseFields(t *testing.T) {
	f := newFixture(t, "a", "b")
	f.leg("a").fn = answer(func() *snapshot.UpstreamResponse {
		r := jsonResp(200, `{"a":1}`)
		r.Header["Cache-Control"] = []string{"public, max-age=60"}
		r.Header["Vary"] = []string{"Accept"}
		r.Header["X-Step"] = []string{"a"}
		r.Header["Etag"] = []string{`"v1"`}
		return r
	})
	f.leg("b").fn = answer(func() *snapshot.UpstreamResponse {
		r := jsonResp(200, `{"b":1}`)
		r.Header["Cache-Control"] = []string{"public, max-age=30"}
		r.Header["Set-Cookie"] = []string{"s=1"}
		return r
	})
	comp := f.compile(composition(v1alpha1.CompositionModeAggregate, stepTo("a", "a", "/a"), stepTo("b", "b", "/b")))
	resp, err := f.forward(comp)
	if err != nil {
		t.Fatal(err)
	}
	read(t, resp)
	if got := resp.Header.Get("Cache-Control"); got != "private, max-age=30" {
		t.Errorf("Cache-Control = %q", got)
	}
	if got := resp.Header.Get("Vary"); got != "Accept" {
		t.Errorf("Vary = %q", got)
	}
	for _, k := range []string{"X-Step", "Etag", "Set-Cookie"} {
		if v, ok := resp.Header[k]; ok {
			t.Errorf("merged response carries %s: %v", k, v)
		}
	}
}

// reply is what one step of a composition gets in the tests of its caching.
type reply struct {
	// status is that of the response, 200 for none, and header has more header fields.
	status int
	header http.Header
	// ends is the error in which the body ends, if any.
	ends error
	// generated is the response where a leg Filter makes it, and down says that there is
	// none.
	generated *filter.Response
	down      bool
	// takes is how long the leg takes.
	takes time.Duration
	// optional, merges and skipped are the step's: optional: true, a group, and a when that
	// is false.
	optional, merges, skipped bool
}

// fields returns the header section with these lines, each a name, a colon, a space and a
// value.
func fields(lines ...string) http.Header {
	h := http.Header{}
	for _, l := range lines {
		name, value, _ := strings.Cut(l, ": ")
		h.Add(name, value)
	}
	return h
}

// says returns the reply of an Upstream, 200 with these header lines.
func says(lines ...string) reply { return reply{header: fields(lines...)} }

// numbered returns the lines of the targeted fields with the numbers from first up to end.
func numbered(first, end int) []string {
	var lines []string
	for i := first; i < end; i++ {
		lines = append(lines, "X"+strconv.Itoa(i)+"-Cache-Control: max-age=50")
	}
	return lines
}

// unix returns the Unix time at d past epoch.
func unix(d time.Duration) string { return strconv.FormatInt(epoch().Add(d).Unix(), 10) }

// forwardReplies runs a composition of mode, whose steps s0, s1 and so on get these
// replies, for the request x and returns the response.
func forwardReplies(t *testing.T, mode v1alpha1.CompositionMode, x filter.Exchange, replies ...reply) *snapshot.UpstreamResponse {
	t.Helper()
	f := newFixture(t)
	var steps []v1alpha1.CompositionStep
	for i, r := range replies {
		name := "s" + strconv.Itoa(i)
		s := stepTo(name, name, "/"+name)
		s.Optional = &r.optional
		if r.merges {
			s.Group = name
		}
		if r.skipped {
			s.When = "false"
		}
		steps = append(steps, s)
		f.legs[name] = &fakeLeg{name: name, fn: func(context.Context, upstream.Target) (*snapshot.UpstreamResponse, error) {
			f.clk.Advance(r.takes)
			if r.down {
				return nil, &upstream.LegError{Upstream: name, Err: codedErr("RZ-UP-004")}
			}
			if r.generated != nil {
				return &snapshot.UpstreamResponse{Status: r.generated.Status, Generated: r.generated}, nil
			}
			u := jsonResp(max(r.status, http.StatusOK), `{}`)
			maps.Copy(u.Header, r.header)
			if r.ends != nil {
				delete(u.Header, "Content-Length")
				u.Body = endsIn("{", r.ends)
			}
			return u, nil
		}}
	}
	resp, err := f.compile(composition(mode, steps...)).Forward(t.Context(), f.outbound(x, ""))
	if err != nil {
		t.Fatal(err)
	}
	read(t, resp)
	return resp
}

// keeping returns the header lines of resp but those that describe its body, in the order
// of their names.
func keeping(resp *snapshot.UpstreamResponse) []string {
	h := resp.Header
	if resp.Generated != nil {
		h = resp.Generated.Header
	}
	var lines []string
	for _, name := range slices.Sorted(maps.Keys(h)) {
		switch name {
		case "Content-Type", "Content-Length":
		default:
			for _, v := range h[name] {
				lines = append(lines, name+": "+v)
			}
		}
	}
	return lines
}

// TestSequentialCaching checks what the answer of a sequential composition whose last step
// answers alone says about caching: the most restrictive of every step that got a response
// (docs/architecture/03-data-plane.md "Merge rules"), since the last step may rest on any
// step before it. All else of the last step's response goes out as it came.
func TestSequentialCaching(t *testing.T) {
	var (
		now     = epoch().Format(http.TimeFormat)
		old     = epoch().Add(-100 * time.Second).Format(http.TimeFormat)
		later   = epoch().Add(60 * time.Second).Format(http.TimeFormat)
		private = says("Cache-Control: private, max-age=60")
	)
	const public = "Cache-Control: public, max-age=600"
	tests := []struct {
		name  string
		steps []reply
		want  []string
	}{
		{"a private step before", []reply{says("Cache-Control: private, max-age=60"), says("Cache-Control: public, max-age=600")}, []string{"Cache-Control: private, max-age=60"}},
		{"a step before that nobody may store", []reply{says("Cache-Control: no-store"), says("Cache-Control: public, max-age=600")}, []string{"Cache-Control: no-store"}},
		{"a step before without freshness", []reply{says(), says("Cache-Control: public, max-age=600", "Etag: v")}, []string{"Cache-Control: no-store", "Etag: v"}},
		{"the last step without freshness", []reply{says("Cache-Control: max-age=60"), says()}, []string{"Cache-Control: no-store"}},
		{"a cookie of a step before", []reply{says("Cache-Control: public, max-age=60", "Set-Cookie: s=1"), says("Cache-Control: public, max-age=60")}, []string{"Cache-Control: private, max-age=60"}},
		{"one step of three", []reply{says("Cache-Control: public, max-age=60"), says("Cache-Control: private, max-age=70"), says("Cache-Control: public, max-age=80")}, []string{"Cache-Control: private, max-age=60"}},
		{"two public steps", []reply{says("Cache-Control: public, max-age=60"), says("Cache-Control: public, max-age=600")}, []string{"Cache-Control: public, max-age=60"}},
		{"the last step is the most restrictive", []reply{says("Cache-Control: public, max-age=600"), says("Cache-Control: no-cache, max-age=5")}, []string{"Cache-Control: no-cache, max-age=5"}},
		{"what the merge rules do not have", []reply{says("Cache-Control: max-age=600"), says("Cache-Control: max-age=60, immutable, must-understand, community=x")}, []string{"Cache-Control: max-age=60"}},
		{"content that nobody may transform", []reply{says("Cache-Control: no-store"), says("Cache-Control: no-cache, no-transform")}, []string{"Cache-Control: no-store, no-transform"}},
		{"content of another step that nobody may transform", []reply{says("Cache-Control: no-transform, max-age=60"), says("Cache-Control: max-age=60")}, []string{"Cache-Control: max-age=60"}},

		{"Vary", []reply{says("Cache-Control: max-age=60", "Vary: Accept-Language, X-User"), says("Cache-Control: max-age=60", "Vary: accept-language", "Vary: Origin")}, []string{"Cache-Control: max-age=60", "Vary: Accept-Language, X-User, Origin"}},
		{"Vary of a step before", []reply{says("Cache-Control: max-age=60", "Vary: X-User"), says("Cache-Control: max-age=60")}, []string{"Cache-Control: max-age=60", "Vary: X-User"}},
		{"Vary by everything", []reply{says("Cache-Control: max-age=60", "Vary: *"), says("Cache-Control: max-age=60", "Vary: Origin")}, []string{"Cache-Control: max-age=60", "Vary: *"}},
		{"Vary without a name", []reply{says("Cache-Control: max-age=60"), says("Cache-Control: max-age=60", "Vary: ")}, []string{"Cache-Control: max-age=60"}},

		{"Expires of the last step", []reply{says("Cache-Control: max-age=600"), says("Date: "+old, "Expires: "+later)}, []string{"Cache-Control: max-age=160", "Date: " + old}},
		{"Expires beside a private step", []reply{says("Cache-Control: private, max-age=30"), says("Date: "+now, "Expires: "+later)}, []string{"Cache-Control: private, max-age=30", "Date: " + now}},
		{"Age of the last step", []reply{says("Cache-Control: max-age=60, s-maxage=70"), says("Cache-Control: max-age=600", "Age: 100")}, []string{"Age: 100", "Cache-Control: max-age=160, s-maxage=170"}},
		{"Age of the last step, which is the most restrictive", []reply{says("Cache-Control: max-age=600"), says("Cache-Control: max-age=60", "Age: 50")}, []string{"Age: 50", "Cache-Control: max-age=60"}},
		{"two Age values of the last step", []reply{says("Cache-Control: max-age=60"), says("Cache-Control: max-age=600", "Age: 100", "Age: 5")}, []string{"Age: 100", "Age: 5", "Cache-Control: max-age=65"}},
		{"Age of a step before", []reply{says("Cache-Control: max-age=60", "Age: 50"), says("Cache-Control: max-age=600")}, []string{"Cache-Control: max-age=10"}},
		{"an old Date of the last step", []reply{says("Cache-Control: max-age=60"), says("Cache-Control: max-age=600", "Date: "+old)}, []string{"Cache-Control: max-age=60", "Date: " + old}},
		{"the time that the steps take", []reply{{header: fields("Cache-Control: max-age=60"), takes: 10 * time.Second}, {header: fields("Cache-Control: max-age=600"), takes: 5 * time.Second}}, []string{"Cache-Control: max-age=45"}},
		{"the time that the most restrictive last step takes", []reply{says("Cache-Control: max-age=600"), {header: fields("Cache-Control: max-age=60"), takes: 5 * time.Second}}, []string{"Cache-Control: max-age=60"}},
		{"a step before that is stale by then", []reply{says("Cache-Control: max-age=5"), {header: fields("Cache-Control: max-age=600"), takes: 10 * time.Second}}, []string{"Cache-Control: max-age=0"}},

		{"a targeted field", []reply{says("Cache-Control: private, max-age=30"), says("Cache-Control: no-store", "CDN-Cache-Control: max-age=600, no-transform")}, []string{"Cache-Control: no-store", "Cdn-Cache-Control: private, max-age=30, no-transform"}},
		{"a targeted field of both", []reply{says("Cache-Control: no-store", "CDN-Cache-Control: max-age=20"), says("Cache-Control: max-age=600", "CDN-Cache-Control: max-age=600", "Expires: "+later)}, []string{"Cache-Control: no-store", "Cdn-Cache-Control: max-age=20"}},
		{"a targeted field without a value", []reply{says("Cache-Control: max-age=60"), says("Cache-Control: max-age=30", "CDN-Cache-Control: ")}, []string{"Cache-Control: max-age=30"}},
		{"two targeted fields", []reply{says("Cache-Control: max-age=60"), says("Cache-Control: no-store", "CDN-Cache-Control: max-age=30", "Acme-Cache-Control: max-age=90")}, []string{"Acme-Cache-Control: max-age=60", "Cache-Control: no-store", "Cdn-Cache-Control: max-age=30"}},
		{"a targeted field of a step before, no-store", []reply{says(public, "CDN-Cache-Control: no-store"), says(public)}, []string{public, "Cdn-Cache-Control: no-store"}},
		{"a targeted field of a step before, private", []reply{says(public, "CDN-Cache-Control: private, max-age=60"), says(public)}, []string{public, "Cdn-Cache-Control: private, max-age=60"}},
		{"a targeted field of a step before, private without freshness", []reply{says(public, "CDN-Cache-Control: private"), says(public)}, []string{public, "Cdn-Cache-Control: no-store"}},
		{"an older field of a step before", []reply{says(public, "X-Accel-Expires: 0", "Surrogate-Control: no-store"), says(public)}, []string{public, "Surrogate-Control: no-store", "X-Accel-Expires: 0"}},
		{"another field that a cache may go by in place of its own", []reply{says(public, "CDN-Cache-Control: no-store"), says(public, "Acme-CDN-Cache-Control: max-age=300")}, []string{"Acme-Cdn-Cache-Control: no-store", public, "Cdn-Cache-Control: no-store"}},

		{"Surrogate-Control behind a private step", []reply{private, says(public, "Surrogate-Control: max-age=3600")}, []string{"Cache-Control: private, max-age=60", "Surrogate-Control: no-store"}},
		{"Edge-Control behind a private step", []reply{private, says(public, "Edge-Control: max-age=1d")}, []string{"Cache-Control: private, max-age=60", "Edge-Control: no-store"}},
		{"X-Accel-Expires behind a private step", []reply{private, says(public, "X-Accel-Expires: 3600")}, []string{"Cache-Control: private, max-age=60", "X-Accel-Expires: 0"}},
		{"a time in X-Accel-Expires behind a private step", []reply{private, says(public, "X-Accel-Expires: @"+unix(time.Hour))}, []string{"Cache-Control: private, max-age=60", "X-Accel-Expires: 0"}},
		{"X-Accel-Expires off behind a private step", []reply{private, says(public, "X-Accel-Expires: off")}, []string{"Cache-Control: private, max-age=60", "X-Accel-Expires: 0"}},
		{"the older fields behind a cookie", []reply{says(public, "Set-Cookie: s=1"), says(public, "Surrogate-Control: max-age=60", "X-Accel-Expires: 60")}, []string{"Cache-Control: private, max-age=600", "Surrogate-Control: no-store", "X-Accel-Expires: 0"}},
		{"the older fields behind a step to ask about each time", []reply{says("Cache-Control: no-cache, max-age=60"), says(public, "Surrogate-Control: max-age=60", "X-Accel-Expires: 60")}, []string{"Cache-Control: no-cache, max-age=60", "Surrogate-Control: no-store", "X-Accel-Expires: 0"}},
		{"the older fields of public steps", []reply{says("Cache-Control: max-age=60, s-maxage=50"), says(public, "Edge-Control: max-age=3600", "Surrogate-Control: max-age=40", "X-Accel-Expires: 3600")}, []string{"Cache-Control: max-age=60, s-maxage=50", "Edge-Control: max-age=50", "Surrogate-Control: max-age=40", "X-Accel-Expires: 50"}},
		{"the older fields in units and with a sum", []reply{says("Cache-Control: no-store", "Edge-Control: max-age=2h", "Surrogate-Control: max-age=90+30"), says(public, "Edge-Control: max-age=1d", "Surrogate-Control: max-age=2m")}, []string{"Cache-Control: no-store", "Edge-Control: max-age=7200", "Surrogate-Control: max-age=90"}},
		{"the older fields of both", []reply{says("Cache-Control: no-store", "Surrogate-Control: max-age=30", "X-Accel-Expires: 20"), says(public, "Surrogate-Control: max-age=3600", "X-Accel-Expires: @"+unix(time.Hour))}, []string{"Cache-Control: no-store", "Surrogate-Control: max-age=30", "X-Accel-Expires: 20"}},
		{"the older fields and the Age of the last step", []reply{says("Cache-Control: max-age=60"), says("Age: 100", "Cache-Control: max-age=600", "CDN-Cache-Control: max-age=600", "Surrogate-Control: max-age=600", "X-Accel-Expires: 130")}, []string{"Age: 100", "Cache-Control: max-age=160", "Cdn-Cache-Control: max-age=160", "Surrogate-Control: max-age=60", "X-Accel-Expires: 30"}},
		{"the time that a step takes and the older fields", []reply{{header: fields(public), takes: 10 * time.Second}, {header: fields(public, "Surrogate-Control: max-age=40", "X-Accel-Expires: 700"), takes: 5 * time.Second}}, []string{"Cache-Control: public, max-age=585", "Surrogate-Control: max-age=35", "X-Accel-Expires: 585"}},
		{"markup for a cache", []reply{private, says(public, `Surrogate-Control: content="ESI/1.0, x", max-age=3600`, "Edge-Control: dca=esi")}, []string{"Cache-Control: private, max-age=60", "Edge-Control: no-store, dca=esi", `Surrogate-Control: no-store, content="ESI/1.0, x"`}},
		{"markup of a step before", []reply{says(public, `Surrogate-Control: content="ESI/1.0"`), says(public)}, []string{public, "Surrogate-Control: public, max-age=600"}},
		{"content that no cache may transform", []reply{says(public, "CDN-Cache-Control: no-store", "Surrogate-Control: max-age=60"), says(public + ", no-transform")}, []string{public + ", no-transform", "Cdn-Cache-Control: no-store, no-transform", "Surrogate-Control: max-age=60, no-transform"}},
		{"as many targeted fields as there may be", []reply{says(append(numbered(0, 9), "Cache-Control: max-age=60")...), says(append(numbered(6, 16), "Cache-Control: max-age=70")...)}, slices.Sorted(slices.Values(append(numbered(0, 16), "Cache-Control: max-age=60")))},
		{"one more", []reply{says(append(numbered(0, 9), "Cache-Control: max-age=60")...), says(append(numbered(6, 17), "Cache-Control: max-age=70, no-transform", "Etag: v", "Vary: Origin")...)}, []string{"Cache-Control: no-store, no-transform", "Etag: v", "Vary: Origin"}},

		{"an answer 404", []reply{says("Cache-Control: private, max-age=60"), {status: 404, header: fields("Cache-Control: public, max-age=600")}}, []string{"Cache-Control: private, max-age=60"}},
		{"an answer 304", []reply{says("Cache-Control: max-age=60"), {status: 304, header: fields("Cache-Control: max-age=600", "Etag: v")}}, []string{"Cache-Control: max-age=60", "Etag: v"}},
		{"an optional step that failed with a response", []reply{{status: 404, header: fields("Cache-Control: private, max-age=60"), optional: true}, says("Cache-Control: max-age=600")}, []string{"Cache-Control: private, max-age=60", "Ruralz-Partial: true"}},

		{"one step", []reply{says("Cache-Control: public, max-age=60, immutable", "CDN-Cache-Control: max-age=600", "Edge-Control: max-age=1d", "Expires: "+later, "Surrogate-Control: max-age=60+30", "Vary: Origin", "X-Accel-Expires: off")}, []string{"Cache-Control: public, max-age=60, immutable", "Cdn-Cache-Control: max-age=600", "Edge-Control: max-age=1d", "Expires: " + later, "Surrogate-Control: max-age=60+30", "Vary: Origin", "X-Accel-Expires: off"}},
		{"one step with more targeted fields than two may have", []reply{says(numbered(0, 40)...)}, slices.Sorted(slices.Values(numbered(0, 40)))},
		{"a step that did not run", []reply{says("Expires: " + later), {header: fields("Cache-Control: no-store"), skipped: true}}, []string{"Expires: " + later}},
		{"an optional step without a response", []reply{{optional: true, down: true}, says("Expires: " + later)}, []string{"Expires: " + later, "Ruralz-Partial: true"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			last := tt.steps[len(tt.steps)-1]
			if last.skipped {
				last = tt.steps[0]
			}
			resp := forwardReplies(t, v1alpha1.CompositionModeSequential, exchange(http.MethodGet, "/v1", ""), tt.steps...)
			if got := keeping(resp); !slices.Equal(got, tt.want) || resp.Status != max(last.status, http.StatusOK) {
				t.Errorf("%d with\n%s\nwant %d with\n%s", resp.Status, strings.Join(got, "\n"), max(last.status, http.StatusOK), strings.Join(tt.want, "\n"))
			}
		})
	}
}

// TestSequentialCachingOfAnAuthorizedRequest checks that no step gives the answer of another
// to a request with Authorization to somebody else (RFC 9111 section 3.5), also not to the
// caches of a targeted field.
func TestSequentialCachingOfAnAuthorizedRequest(t *testing.T) {
	x := exchange(http.MethodGet, "/v1", "")
	x.Hdr = http.Header{"Authorization": {"Bearer t"}}
	for _, tt := range []struct {
		name  string
		steps []reply
		want  []string
	}{
		{"public of the last step", []reply{says("Cache-Control: max-age=60"), says("Cache-Control: public, max-age=600")}, []string{"Cache-Control: private, max-age=60"}},
		{"public of a step before", []reply{says("Cache-Control: public, max-age=60"), says("Cache-Control: max-age=600")}, []string{"Cache-Control: private, max-age=60"}},
		{"public of both", []reply{says("Cache-Control: public, max-age=60"), says("Cache-Control: public, max-age=600")}, []string{"Cache-Control: public, max-age=60"}},
		{"a targeted field", []reply{says("Cache-Control: max-age=60"), says("Cache-Control: no-store", "CDN-Cache-Control: public, max-age=600")}, []string{"Cache-Control: no-store", "Cdn-Cache-Control: private, max-age=60"}},
		{"the older fields", []reply{says("Cache-Control: public, max-age=60"), says("Cache-Control: public, max-age=600", "Edge-Control: max-age=600", "Surrogate-Control: public, max-age=600", "X-Accel-Expires: 600")}, []string{"Cache-Control: public, max-age=60", "Edge-Control: no-store", "Surrogate-Control: public, max-age=60", "X-Accel-Expires: 0"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := keeping(forwardReplies(t, v1alpha1.CompositionModeSequential, x, tt.steps...)); !slices.Equal(got, tt.want) {
				t.Errorf("%q, want %q", got, tt.want)
			}
		})
	}
}

// TestSequentialCachingOfGeneratedResponses checks that the response of a leg Filter has the
// caching of every step too, as the answer of the last step and as the failure that ends the
// request. It has it on a copy, since the response belongs to its Filter, and stays the
// Filter's own where nothing changes.
func TestSequentialCachingOfGeneratedResponses(t *testing.T) {
	private, sequential := says("Cache-Control: private, max-age=60"), v1alpha1.CompositionModeSequential
	made := func(status int, code string, lines ...string) *filter.Response {
		return &filter.Response{Status: status, Header: fields(lines...), Body: []byte(`{}`), Code: code}
	}
	const public = "Cache-Control: public, max-age=600"
	for _, tt := range []struct {
		name string
		mode v1alpha1.CompositionMode
		gen  *filter.Response
		// steps get gen as the generated response of one of them.
		steps func(gen reply) []reply
		// want is nil for gen as it is.
		want []string
	}{
		{"of the last step", sequential, made(200, "", public, "X-By: plugin"), func(gen reply) []reply { return []reply{private, gen} }, []string{"Cache-Control: private, max-age=60", "X-By: plugin"}},
		{"with fields for some caches", sequential, made(200, "", public, "Edge-Control: max-age=1d", "Surrogate-Control: max-age=3600", "X-Accel-Expires: 3600"), func(gen reply) []reply {
			return []reply{private, gen}
		}, []string{"Cache-Control: private, max-age=60", "Edge-Control: no-store", "Surrogate-Control: no-store", "X-Accel-Expires: 0"}},
		{"with a time in X-Accel-Expires", sequential, made(200, "", public, "X-Accel-Expires: @"+unix(time.Hour)), func(gen reply) []reply { return []reply{private, gen} }, []string{"Cache-Control: private, max-age=60", "X-Accel-Expires: 0"}},
		{"with X-Accel-Expires off", sequential, made(200, "", public, "X-Accel-Expires: off"), func(gen reply) []reply { return []reply{private, gen} }, []string{"Cache-Control: private, max-age=60", "X-Accel-Expires: 0"}},
		{"behind a step with a field for some caches", sequential, made(200, "", public), func(gen reply) []reply {
			return []reply{says(public, "CDN-Cache-Control: no-store", "Surrogate-Control: max-age=30"), gen}
		}, []string{public, "Cdn-Cache-Control: no-store", "Surrogate-Control: max-age=30"}},
		{"of the last step, partial", sequential, made(200, "", public), func(gen reply) []reply {
			return []reply{private, {optional: true, down: true}, gen}
		}, []string{"Cache-Control: private, max-age=60", "Ruralz-Partial: true"}},
		{"with a Date that the Node replaces", sequential, made(200, "", "Date: "+epoch().Add(-time.Hour).Format(http.TimeFormat), "Expires: "+epoch().Add(time.Minute).Format(http.TimeFormat)), func(gen reply) []reply {
			return []reply{says("Cache-Control: max-age=600"), gen}
		}, []string{"Cache-Control: max-age=60"}},
		{"a step that merges fails with it", sequential, made(403, "", public), func(gen reply) []reply {
			gen.merges = true
			return []reply{private, gen}
		}, []string{"Cache-Control: private, max-age=60"}},
		{"a step that is not the last fails with it", sequential, made(403, "", public), func(gen reply) []reply { return []reply{private, gen, says()} }, []string{"Cache-Control: private, max-age=60"}},
		{"a refusal", sequential, made(401, "RZ-AUTH-020", "Www-Authenticate: Bearer"), func(gen reply) []reply { return []reply{private, gen} }, []string{"Cache-Control: no-store", "Www-Authenticate: Bearer"}},
		{"a refusal without a header section", sequential, &filter.Response{Status: 401, Code: "RZ-AUTH-020"}, func(gen reply) []reply { return []reply{private, gen} }, []string{"Cache-Control: no-store"}},

		{"of the only step", sequential, made(200, "", public, "Surrogate-Control: max-age=3600", "X-Accel-Expires: off"), func(gen reply) []reply { return []reply{gen} }, nil},
		{"after a step without a response", sequential, made(403, "", public), func(gen reply) []reply {
			gen.merges = true
			return []reply{{optional: true, down: true}, gen}
		}, nil},
		{"a step of an aggregate fails with it", v1alpha1.CompositionModeAggregate, made(403, "", public), func(gen reply) []reply { return []reply{private, gen} }, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			before := tt.gen.Header.Clone()
			resp := forwardReplies(t, tt.mode, exchange(http.MethodGet, "/v1", ""), tt.steps(reply{generated: tt.gen})...)
			switch {
			case resp.Generated == nil || resp.Status != tt.gen.Status || resp.Generated.Code != tt.gen.Code || string(resp.Generated.Body) != string(tt.gen.Body):
				t.Fatalf("response %+v, want the one of the Filter", resp)
			case tt.want == nil && resp.Generated != tt.gen:
				t.Errorf("a copy with %q, want the response of the Filter itself", keeping(resp))
			case tt.want != nil && !slices.Equal(keeping(resp), tt.want):
				t.Errorf("%q, want %q", keeping(resp), tt.want)
			}
			if !maps.EqualFunc(tt.gen.Header, before, slices.Equal) {
				t.Errorf("the response of the Filter has now %v, want %v", tt.gen.Header, before)
			}
		})
	}
	t.Run("counts for the steps behind it", func(t *testing.T) {
		resp := forwardReplies(t, sequential, exchange(http.MethodGet, "/v1", ""), reply{generated: made(200, "", "Cache-Control: private, max-age=60")}, says(public))
		if got, want := keeping(resp), []string{"Cache-Control: private, max-age=60"}; !slices.Equal(got, want) {
			t.Errorf("%q, want %q", got, want)
		}
	})
	// What the step answered before its body failed says nothing of the failure.
	t.Run("a body that ends in a code", func(t *testing.T) {
		broken := reply{header: fields(public), ends: errcode.Wrap("RZ-PLG-001", context.Canceled), merges: true}
		resp := forwardReplies(t, sequential, exchange(http.MethodGet, "/v1", ""), says(public), broken)
		if got, want := keeping(resp), []string{"Cache-Control: no-store"}; resp.Generated == nil || resp.Generated.Code != "RZ-PLG-001" || !slices.Equal(got, want) {
			t.Errorf("%+v with %q, want RZ-PLG-001 with %q", resp.Generated, got, want)
		}
	})
}

// trailing is the body of a response with a trailer section. At its end it puts that in the
// map that the response came with, as net/http does where the Upstream has declared a field.
type trailing struct {
	io.Reader
	declared, sent http.Header
}

// Read implements io.Reader.
func (b *trailing) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if errors.Is(err, io.EOF) {
		maps.Copy(b.declared, b.sent)
	}
	return n, err
}

// Close implements io.Closer.
func (*trailing) Close() error { return nil }

// exposed is the body of a leg, which has a trailer section whether the Upstream has
// declared a field or not.
type exposed struct{ *trailing }

// Trailer returns the trailer section by now.
func (b exposed) Trailer() http.Header { return b.declared }

// TestTrailersOfTheLastStep checks the trailer section of a last step that answers by
// itself. The client gets every field of it, declared or not
// (docs/architecture/03-data-plane.md "Upstream layer"), but where more steps count, none on
// caching: the merged header section says all of that.
func TestTrailersOfTheLastStep(t *testing.T) {
	const public = "public, max-age=600"
	sent := http.Header{
		"X-Sum": {"1"}, "X-Late": {"2"}, "Cache-Control": {public}, "Cdn-Cache-Control": {public}, "Edge-Control": {public},
		"Expires": {"Fri, 31 Dec 9999 23:59:59 GMT"}, "Surrogate-Control": {public}, "Vary": {"Origin"}, "X-Accel-Expires": {"600"},
	}
	rest := http.Header{"X-Sum": {"1"}, "X-Late": {"2"}}
	for _, tt := range []struct {
		name string
		// alone has no step but the last one get a response, and gated has the engine read
		// that of the last one, for the sake of a step that then does not run.
		alone, gated bool
		// declared are the fields that the Upstream has declared, nil for none, and exposed
		// is set for a body that has the section by itself.
		declared []string
		exposed  bool
		want     http.Header
	}{
		{"declared fields", false, false, []string{"X-Sum", "Cache-Control"}, false, rest},
		{"declared fields of a leg", false, false, []string{"X-Sum", "Cache-Control"}, true, rest},
		{"no declared field", false, false, nil, true, rest},
		{"declared fields on caching alone", false, false, []string{"Cache-Control", "X-Accel-Expires"}, true, rest},
		{"of a body that was read", false, true, []string{"X-Sum", "Cache-Control"}, false, rest},
		{"of a body that was read, no declared field", false, true, nil, true, rest},
		{"of the only step", true, false, []string{"X-Sum", "Cache-Control"}, true, sent},
		{"of the only step, no declared field", true, false, nil, true, sent},
		{"of the only step, whose body was read", true, true, nil, true, sent},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, "first", "last", "never")
			f.leg("last").fn = answer(func() *snapshot.UpstreamResponse {
				u := jsonResp(http.StatusOK, `{"n":1}`)
				b := &trailing{Reader: strings.NewReader(`{"n":1}`), declared: http.Header{}, sent: sent}
				if tt.declared != nil {
					u.Trailer = b.declared
				}
				for _, name := range tt.declared {
					b.declared[name] = nil
				}
				if u.Body = b; tt.exposed {
					u.Body = exposed{b}
				}
				return u
			})
			steps := []v1alpha1.CompositionStep{stepTo("first", "first", "/f"), stepTo("last", "last", "/l"), stepTo("never", "never", "/n")}
			if steps[2].When = "false"; tt.gated {
				steps[2].When = "steps.last.body.n == 2"
			}
			if tt.alone {
				steps[0].When = "false"
			}
			resp, err := f.forward(f.compile(composition(v1alpha1.CompositionModeSequential, steps...)))
			if err != nil {
				t.Fatal(err)
			}
			if !tt.gated {
				// What the client hears of before the body.
				var declared []string
				for _, name := range tt.declared {
					if tt.want[name] != nil {
						declared = append(declared, name)
					}
				}
				if got := slices.Collect(maps.Keys(resp.Trailer)); !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(declared))) {
					t.Errorf("declares %q, want %q", got, declared)
				}
			}
			read(t, resp)
			got := resp.Trailer
			if b, ok := resp.Body.(interface{ Trailer() http.Header }); ok {
				got = b.Trailer()
			}
			if !maps.EqualFunc(got, tt.want, slices.Equal) {
				t.Errorf("trailer section %v, want %v", got, tt.want)
			}
		})
	}
}

// TestPartHeaderKeepsLittle checks what a response keeps while it waits for others: nothing
// that belongs to the memory of its header section, and no more targeted fields than say that
// there are too many.
func TestPartHeaderKeepsLittle(t *testing.T) {
	heap := func() uint64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	const long = 64 << 20
	before := heap()
	section := strings.Repeat("h", long) + "Acme-Cache-Controlmax-age=60"
	name, value := section[long:long+18], section[long+18:]
	kept := PartHeader(http.Header{name: {value}, "Cache-Control": {value}, "Date": {value}, "Vary": {value}, "X-Accel-Expires": {value}, "X-Other": {value}, "Set-Cookie": {section}})
	section, name, value = "", "", ""
	if after := heap(); after > before+long/2 {
		t.Errorf("%d bytes of the header section are left", after-before)
	}
	const age = "max-age=60"
	if want := (http.Header{"Acme-Cache-Control": {age}, "Cache-Control": {age}, "Date": {age}, "Vary": {age}, "X-Accel-Expires": {age}, "Set-Cookie": {""}}); !maps.EqualFunc(kept, want, slices.Equal) {
		t.Errorf("kept %v, want %v", kept, want)
	}
	runtime.KeepAlive(section + name + value)

	all := fields(append(numbered(0, 1000), "Cache-Control: max-age=60")...)
	if kept := PartHeader(all); len(kept) != maxTargeted+2 {
		t.Errorf("kept %d fields of 1001, want Cache-Control and %d", len(kept), maxTargeted+1)
	}
}

// TestCachingOfASequentialMerge checks that a merged answer of a sequential composition
// counts every step that got a response, also one that merges nothing, since what merges may
// rest on it. The steps of an aggregate do not know of each other, so only those that
// merge count there.
func TestCachingOfASequentialMerge(t *testing.T) {
	merging := func(r reply) reply {
		r.merges = true
		return r
	}
	const (
		sequential, aggregate = v1alpha1.CompositionModeSequential, v1alpha1.CompositionModeAggregate
		public                = "Cache-Control: public, max-age=600"
	)
	for _, tt := range []struct {
		name  string
		mode  v1alpha1.CompositionMode
		steps []reply
		want  []string
	}{
		{"a private step that merges nothing", sequential, []reply{says("Cache-Control: private, max-age=60", "Vary: X-User"), merging(says("Cache-Control: public, max-age=600"))}, []string{"Cache-Control: private, max-age=60", "Vary: X-User"}},
		{"one between steps that merge", sequential, []reply{merging(says("Cache-Control: max-age=60")), says(), merging(says("Cache-Control: max-age=60"))}, []string{"Cache-Control: no-store"}},
		{"an optional step that failed with a response", sequential, []reply{{status: 404, optional: true, merges: true}, merging(says("Cache-Control: max-age=60"))}, []string{"Cache-Control: no-store", "Ruralz-Partial: true"}},
		{"an optional step without a response", sequential, []reply{{optional: true, down: true}, merging(says("Cache-Control: max-age=60"))}, []string{"Cache-Control: max-age=60", "Ruralz-Partial: true"}},
		{"nothing merges", sequential, []reply{says("Cache-Control: max-age=60"), {optional: true, down: true, merges: true}}, []string{"Cache-Control: no-store", "Ruralz-Partial: true"}},
		{"an optional step of an aggregate that failed with a response", aggregate, []reply{{status: 404, optional: true}, says("Cache-Control: max-age=60")}, []string{"Cache-Control: max-age=60", "Ruralz-Partial: true"}},

		{"fields for some caches of a step that merges nothing", sequential, []reply{says(public, "CDN-Cache-Control: no-store", "X-Accel-Expires: 30"), merging(says(public))}, []string{public, "Cdn-Cache-Control: no-store", "X-Accel-Expires: 30"}},
		{"fields for some caches of one step of an aggregate", aggregate, []reply{says(public), says(public, "CDN-Cache-Control: private, max-age=60", "X-Accel-Expires: off"), says(public)}, []string{public, "Cdn-Cache-Control: private, max-age=60", "X-Accel-Expires: 0"}},
		{"such fields beside a private step of an aggregate", aggregate, []reply{says(public, "Edge-Control: max-age=1d", "Surrogate-Control: max-age=3600"), says("Cache-Control: private, max-age=60")}, []string{"Cache-Control: private, max-age=60", "Edge-Control: no-store", "Surrogate-Control: no-store"}},
		{"more of them than there may be", aggregate, []reply{says(append(numbered(0, 9), public)...), says(append(numbered(9, 17), public)...)}, []string{"Cache-Control: no-store"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := keeping(forwardReplies(t, tt.mode, exchange(http.MethodGet, "/v1", ""), tt.steps...)); !slices.Equal(got, tt.want) {
				t.Errorf("%q, want %q", got, tt.want)
			}
		})
	}
}
