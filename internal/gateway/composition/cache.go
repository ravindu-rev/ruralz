// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package composition

import (
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Fields that say how a response may be kept.
const (
	headerCacheControl = "Cache-Control"
	headerExpires      = "Expires"
	headerVary         = "Vary"
	// targetedSuffix ends the name of a targeted field, such as
	// CDN-Cache-Control: the caches it is for go by it in place of
	// Cache-Control and Expires (RFC 9213 section 2).
	targetedSuffix = "-Cache-Control"
	// These three are older than targeted fields and do the same, each for
	// shared caches of one kind.
	headerSurrogateControl = "Surrogate-Control"
	headerEdgeControl      = "Edge-Control"
	headerAccelExpires     = "X-Accel-Expires"
)

// maxTargeted is how many fields for some caches alone a response that is
// made of parts has at most, beside Cache-Control.
const maxTargeted = 16

// maxDeltaSeconds is the largest delta-seconds value kept: a larger one
// reads as 2^31 (RFC 9111 section 1.2.2).
const maxDeltaSeconds = 1 << 31

// maxDelta is that time, at which a lifetime and an age that dates give end.
const maxDelta = maxDeltaSeconds * time.Second

// maxDigits is how long a number may be for every cache of a targeted field to read it (RFC
// 9651 section 3.3.1).
const maxDigits = 15

// targeted reports whether some caches go by the field name in place of
// Cache-Control and Expires.
func targeted(name string) bool {
	return older(name) || strings.HasSuffix(name, targetedSuffix)
}

// older reports whether name is one of the three fields that are older than
// targeted ones. Their caches need not know private, no-cache, s-maxage or the
// Age of a response.
func older(name string) bool {
	return name == headerSurrogateControl || name == headerEdgeControl || name == headerAccelExpires
}

// blank reports whether a field with these lines has no value, which counts as
// no field at all (RFC 9213 section 2.1).
func blank(lines []string) bool {
	return !slices.ContainsFunc(lines, func(line string) bool { return line != "" })
}

// onCaching reports whether the field name says how a response may be kept.
func onCaching(name string, _ []string) bool {
	return name == headerCacheControl || name == headerExpires || name == headerVary || targeted(name)
}

// withoutCaching returns the trailer section t without such fields.
func withoutCaching(t http.Header) http.Header {
	t = maps.Clone(t)
	maps.DeleteFunc(t, onCaching)
	return t
}

// Part is a response that a merged one is made of: that of a step, or of a
// subgraph that a GraphQL operation asks.
type Part struct {
	// Header has at least the fields that PartHeader keeps.
	Header http.Header
	// Sent and Received are when its request went out and when it came.
	Sent, Received time.Time
}

// PartHeader returns of h, the header of a response, the fields by which SetCaching
// goes. A part can wait for others long after its in-flight unit, which its header section
// counts to, has gone back: so who has a part wait keeps nothing else of that, and what it
// keeps are copies.
func PartHeader(h http.Header) http.Header {
	kept, some := make(http.Header, 5), 0
	for name, lines := range h {
		switch name {
		case "Age", headerCacheControl, "Date", headerExpires, headerVary:
		case "Set-Cookie":
			if len(lines) == 0 {
				continue
			}
			// Only that there is one counts.
			lines = []string{""}
		default:
			// One over the bound is enough to tell that there are too many.
			if !targeted(name) || blank(lines) || some > maxTargeted {
				continue
			}
			some++
		}
		own := make([]string, len(lines))
		for i, line := range lines {
			own[i] = strings.Clone(line)
		}
		kept[strings.Clone(name)] = own
	}
	return kept
}

// counted returns the steps by whose caching the answer of a sequential composition
// goes: every one that got a response, whatever its status, in list order. What a step
// answers may rest on any step before it.
func (r *run) counted() []int {
	steps := make([]int, 0, len(r.res))
	for i := range r.res {
		if r.res[i].answered {
			steps = append(steps, i)
		}
	}
	return steps
}

// parts returns the responses of the steps with these numbers.
func (r *run) parts(steps []int) []Part {
	parts := make([]Part, len(steps))
	for k, i := range steps {
		res := &r.res[i]
		parts[k] = Part{Header: res.header, Sent: res.sent, Received: res.received}
	}
	return parts
}

// restrict gives h the strictest caching of the steps that count (counted), by the rules of
// SetCaching, and reports whether it changed h. h is the header section of the last step
// that got a response, which answers the client of a sequential composition by itself. Its
// Age, its Date, its no-transform and its markup directives stay, since the client gets its
// content. Where that step is the only one, h stays as it is.
func (r *run) restrict(h http.Header) bool {
	steps := r.counted()
	if r.c.mode != v1alpha1.CompositionModeSequential || len(steps) < 2 {
		return false
	}
	m := merge{parts: r.parts(steps), own: len(steps) - 1, authorized: authorized(r.o.X)}
	m.parts[m.own].Header = h
	m.set(h, r.c.e.clk.Now())
	return true
}

// SetCaching gives h, the header section of the response to the client's request x that is
// made of parts, its fields on caching (docs/architecture/03-data-plane.md "Merge rules").
// now is the time it is made.
//
// No cache may keep the response longer, or give it to more clients, than it may any part.
// So h gets Cache-Control and each targeted field that a part has. Every one of them has the
// strictest of what the parts tell the caches that go by it (merge.says):
//
//   - no-store when a part has it or no explicit lifetime (max-age, s-maxage or Expires;
//     RFC 9111 section 4.2.1), or when there is no part.
//   - private when a part has it or a Set-Cookie field, or when the request carries
//     Authorization and a part has none of public, s-maxage and must-revalidate. These let
//     a shared cache keep the answer to such a request (RFC 9111 section 3.5), and speak
//     for their own part alone.
//   - public when every part has it and the response is not private.
//   - no-cache, must-revalidate and proxy-revalidate when a part has them.
//   - max-age as the least that a part has left of its lifetime (max-age, else Expires minus
//     Date) past its current age (RFC 9111 section 4.2.3), at least 0. s-maxage is the same
//     over the lifetimes for shared caches, when a part sets it.
//   - stale-while-revalidate and stale-if-error when every part sets them, at their least.
//
// Vary is the union of the parts' field names, compared ignoring case and kept in their
// first spelling and order, or * when a part has it. With more than maxTargeted targeted
// fields, h gets no-store and none of them.
func SetCaching(h http.Header, x filter.Exchange, parts []Part, now time.Time) {
	m := merge{parts: parts, own: -1, authorized: authorized(x)}
	m.set(h, now)
}

// merge is what the caching of a response that is made of parts goes by.
type merge struct {
	parts []Part
	// own is the number of the part whose header section the response has, with its Age and
	// Date, and -1 for a response with a header section of its own.
	own int
	// authorized is set for the answer to a request with Authorization.
	authorized bool
	// said has what each part says, in Cache-Control first, and ages its current age.
	said [][]statement
	ages []time.Duration
}

// set puts the merged fields in h, in the place of all that it says on caching.
func (m *merge) set(h http.Header, now time.Time) {
	// h can be the header section of a part, so it changes last.
	merged := m.fields(now)
	maps.DeleteFunc(h, onCaching)
	maps.Copy(h, merged)
}

// fields returns the merged fields of the response, made at the time now.
func (m *merge) fields(now time.Time) http.Header {
	h := make(http.Header, 3)
	if vary := mergeVary(m.parts); vary != "" {
		h[headerVary] = []string{vary}
	}
	names := m.names()
	if len(names) > maxTargeted {
		// Without a field of its own, every cache goes by Cache-Control.
		d := directives{noStore: true}
		if m.own >= 0 {
			own, _ := parseDirectives(headerCacheControl, m.parts[m.own].Header[headerCacheControl])
			d.noTransform = own.noTransform
		}
		h[headerCacheControl] = []string{d.String()}
		return h
	}
	m.said, m.ages = make([][]statement, len(m.parts)), make([]time.Duration, len(m.parts))
	for i := range m.parts {
		m.said[i], m.ages[i] = m.parts[i].statements(), m.parts[i].currentAge(now)
	}
	h[headerCacheControl] = []string{m.merged(headerCacheControl).String()}
	for _, name := range names {
		h[name] = []string{m.value(name)}
	}
	return h
}

// names returns the targeted fields that the parts have, at most one more than maxTargeted.
func (m *merge) names() []string {
	var names []string
	for i := range m.parts {
		for name, lines := range m.parts[i].Header {
			if !targeted(name) || blank(lines) || slices.Contains(names, name) {
				continue
			}
			if names = append(names, name); len(names) > maxTargeted {
				return names
			}
		}
	}
	return names
}

// value returns the merged value of the targeted field name.
func (m *merge) value(name string) string {
	d := m.merged(name)
	if older(name) {
		// Said so that a shared cache with no more than no-store and max-age has it.
		d.noStore = d.noStore || d.private || d.noCache
		d.maxAge.v, d.sMaxAge.set = d.sMaxAge.v, false
	}
	switch {
	case name != headerAccelExpires:
		return d.String()
	case d.noStore:
		return "0"
	default:
		return strconv.FormatInt(d.maxAge.v, 10)
	}
}

// merged returns the strictest of what the parts tell the caches that go by the field name.
func (m *merge) merged(name string) directives {
	if len(m.parts) == 0 {
		return directives{noStore: true}
	}
	// -1 is no value yet.
	none := delta{set: true, v: -1}
	d := directives{public: true, maxAge: none, sMaxAge: delta{v: -1}, swr: none, staleIfError: none}
	for i := range m.parts {
		gone, cookie := m.gone(i, name), len(m.parts[i].Header["Set-Cookie"]) > 0
		for _, s := range m.says(i, name) {
			if s.aside {
				continue
			}
			d.noStore = d.noStore || s.noStore || !s.fresh
			d.private = d.private || s.private || cookie ||
				m.authorized && !s.public && !s.sMaxAge.set && !s.mustRevalidate
			d.public = d.public && s.public
			d.noCache = d.noCache || s.noCache
			d.mustRevalidate = d.mustRevalidate || s.mustRevalidate
			d.proxyRevalidate = d.proxyRevalidate || s.proxyRevalidate
			d.maxAge.v = least(d.maxAge.v, left(s.life, gone))
			d.sMaxAge.v = least(d.sMaxAge.v, left(s.shared, gone))
			d.sMaxAge.set = d.sMaxAge.set || s.sMaxAge.set
			d.swr = leastAll(d.swr, s.swr)
			d.staleIfError = leastAll(d.staleIfError, s.staleIfError)
		}
	}
	d.public = d.public && !d.private
	if m.own >= 0 {
		for _, s := range m.says(m.own, name) {
			d.noTransform = d.noTransform || s.noTransform
		}
		for _, s := range m.said[m.own] {
			if s.name == name {
				d.markup = s.markup
			}
		}
	}
	return d
}

// says returns what part i tells the caches that go by the field name. Without that field,
// or with one that not every cache reads, they may go by any other that the part has (RFC
// 9213 section 2.2), so all of them count.
func (m *merge) says(i int, name string) []statement {
	all := m.said[i]
	k := slices.IndexFunc(all, func(s statement) bool { return s.name == name && s.alike && !s.aside })
	if k < 0 {
		return all
	}
	return all[k : k+1]
}

// gone returns the time by which the lifetime of part i is shorter in the field name.
//
// Whoever keeps a response with an Age takes that off its lifetime. So the lifetime of the
// part that the Age is of counts whole, and that of any other gets the Age on top. The
// caches of the older fields may not know Age, so there each part has what it has left.
func (m *merge) gone(i int, name string) time.Duration {
	switch {
	case m.own < 0 || older(name):
		return m.ages[i]
	case i == m.own:
		return 0
	default:
		age, _ := m.parts[m.own].age()
		return m.ages[i] - age
	}
}

// authorized reports whether the client's request x carries Authorization or
// did when it came, as the Response Cache reads it
// (docs/architecture/09-traffic-management-and-resilience.md "Response
// caching").
func authorized(x filter.Exchange) bool {
	return x.Received().Authorized || len(x.Header()["Authorization"]) > 0
}

// statement is what a part tells the caches that go by one of its fields.
type statement struct {
	name string
	directives
	// fresh is set where it gives an explicit lifetime: life, and shared for shared caches.
	fresh        bool
	life, shared time.Duration
	// alike is set for one that every cache of the field goes by, and aside for one that says
	// nothing of keeping the response, so that its caches go by the other fields.
	alike, aside bool
}

// statements returns what p says in Cache-Control, with Expires, and in each targeted field.
func (p *Part) statements() []statement {
	first := p.states(headerCacheControl, p.Header[headerCacheControl], p.Header[headerExpires])
	first.alike = true
	all := []statement{first}
	for name, lines := range p.Header {
		switch {
		case !targeted(name) || blank(lines):
		case name == headerAccelExpires:
			all = append(all, p.accelExpires(lines))
		default:
			s := p.states(name, lines, nil)
			s.aside = older(name) && s.directives == directives{noTransform: s.noTransform, markup: s.markup}
			all = append(all, s)
		}
	}
	return all
}

// states returns the statement of p in the lines of the field name. Those of an Expires field
// give the lifetime where it has none.
func (p *Part) states(name string, lines, expires []string) statement {
	d, alike := parseDirectives(name, lines)
	s := statement{name: name, directives: d, alike: alike, fresh: d.maxAge.set || d.sMaxAge.set || len(expires) > 0}
	s.life = p.untilExpires(expires)
	if d.maxAge.set {
		s.life = time.Duration(d.maxAge.v) * time.Second
	}
	s.shared = s.life
	if d.sMaxAge.set {
		s.shared = time.Duration(d.sMaxAge.v) * time.Second
	}
	return s
}

// accelExpires returns the statement of p in X-Accel-Expires with these lines: a lifetime in
// seconds, or @ and the Unix time at which it ends. 0, off and what else it may be say that
// nobody keeps the response.
func (p *Part) accelExpires(lines []string) statement {
	s := statement{name: headerAccelExpires, fresh: true, alike: true}
	number, date := strings.CutPrefix(strings.TrimSpace(lines[0]), "@")
	n, ok := parseDigits(number)
	switch {
	case !ok || n == 0 || len(number) > maxDigits || len(lines) > 1:
		s.noStore = true
	case date:
		s.life = p.until(time.Unix(n, 0))
	default:
		s.life = time.Duration(min(n, maxDeltaSeconds)) * time.Second
	}
	s.shared = s.life
	return s
}

// date returns when p was made: its Date, else when it came.
func (p *Part) date() time.Time {
	if t, err := http.ParseTime(p.Header.Get("Date")); err == nil {
		return t
	}
	return p.Received
}

// until returns the lifetime of p that ends at t, none for a time that has passed.
func (p *Part) until(t time.Time) time.Duration {
	return min(max(t.Sub(p.date()), 0), maxDelta)
}

// untilExpires returns the lifetime that the lines of an Expires field give p, Expires
// minus Date: none where a date is not valid or has passed (RFC 9111 section 5.3). Of two
// dates the earlier one counts.
func (p *Part) untilExpires(lines []string) time.Duration {
	if len(lines) == 0 {
		return 0
	}
	life := maxDelta
	for _, line := range lines {
		t, err := http.ParseTime(line)
		if err != nil {
			return 0
		}
		life = min(life, p.until(t))
	}
	return life
}

// currentAge is the part's current age (RFC 9111 section 4.2.3): the larger of
// its apparent age and its Age value plus the response delay, plus the time it
// has resided since it arrived.
func (p *Part) currentAge(now time.Time) time.Duration {
	apparent := min(max(p.Received.Sub(p.date()), 0), maxDelta)
	delay := max(p.Received.Sub(p.Sent), 0)
	_, age := p.age()
	return max(apparent, age+delay) + max(now.Sub(p.Received), 0)
}

// age returns the least and the most that a cache can take for the Age of p, which differ
// only for a field with two values. One that is not valid is 0.
func (p *Part) age() (low, high time.Duration) {
	low = maxDelta
	for value := range strings.SplitSeq(strings.Join(p.Header["Age"], ","), ",") {
		v, _ := parseDelta(strings.TrimSpace(value))
		age := time.Duration(v) * time.Second
		low, high = min(low, age), max(high, age)
	}
	return low, high
}

// left returns the whole seconds of freshness a lifetime leaves past the time
// gone, at least 0 and at most maxDeltaSeconds.
func left(lifetime, gone time.Duration) int64 {
	return int64(min(max(lifetime-gone, 0), maxDelta) / time.Second)
}

// least returns the smaller of acc and v, acc being -1 before any value.
func least(acc, v int64) int64 {
	if acc < 0 || v < acc {
		return v
	}
	return acc
}

// leastAll folds one part's directive into acc: acc stays set only while
// every part sets the directive, at the least value (v is -1 before any
// part).
func leastAll(acc, d delta) delta {
	if !acc.set || !d.set {
		return delta{}
	}
	return delta{set: true, v: least(acc.v, d.v)}
}

// delta is one delta-seconds directive value.
type delta struct {
	set bool
	v   int64
}

// directives are what a field on caching says.
type directives struct {
	noStore, noCache, private, public  bool
	mustRevalidate, proxyRevalidate    bool
	maxAge, sMaxAge, swr, staleIfError delta
	// noTransform and markup are about the content. markup has the directives that name the
	// markup which a cache is to process: content of Surrogate-Control and dca of
	// Edge-Control, as they were written.
	noTransform bool
	markup      string
}

// String returns d as the value of a field. Beside no-store no other word on keeping counts.
func (d directives) String() string {
	if d.noStore {
		d = directives{noStore: true, noTransform: d.noTransform, markup: d.markup}
	}
	var out []string
	for _, w := range []struct {
		set  bool
		name string
	}{
		{d.noStore, "no-store"},
		{d.private, "private"},
		{d.public, "public"},
		{d.noCache, "no-cache"},
		{d.mustRevalidate, "must-revalidate"},
		{d.proxyRevalidate, "proxy-revalidate"},
	} {
		if w.set {
			out = append(out, w.name)
		}
	}
	for _, w := range []struct {
		delta
		name string
	}{
		{d.maxAge, "max-age"},
		{d.sMaxAge, "s-maxage"},
		{d.swr, "stale-while-revalidate"},
		{d.staleIfError, "stale-if-error"},
	} {
		if w.set {
			out = append(out, w.name+"="+strconv.FormatInt(w.v, 10))
		}
	}
	if d.noTransform {
		out = append(out, "no-transform")
	}
	if d.markup != "" {
		out = append(out, d.markup)
	}
	return strings.Join(out, ", ")
}

// parseDirectives reads the lines of field, a list of directives, and reports whether every
// cache reads each of them alike. What it cannot read never makes a lifetime longer: so does
// a quoted string without an end say no-store.
func parseDirectives(field string, lines []string) (d directives, alike bool) {
	alike = true
	for _, line := range lines {
		for more := true; more; {
			var item string
			var ended bool
			item, line, more, ended = nextDirective(line)
			d.noStore = d.noStore || !ended
			alike = d.read(field, strings.TrimSpace(item)) && alike
		}
	}
	return d, alike
}

// read adds item, a directive of field, to d, and reports whether every cache reads it alike
// (plain). Names ignore case.
//
//   - A max-age or s-maxage that is no number of seconds is 0, and such a
//     stale-while-revalidate or stale-if-error is none. Only Cache-Control may quote one,
//     and only a max-age of an older field may be a sum or have a unit (seconds).
//   - Of a directive given twice the lesser value counts, since caches differ on which one
//     they take.
//   - An unknown directive says nothing (RFC 9111 section 5.2.3), but in an older field, whose
//     directives are of many kinds, it is no-store.
//   - So is a name with a parameter, such as no-store;a=b, and so are public and
//     must-revalidate with a value, since that may take them back.
func (d *directives) read(field, item string) bool {
	if item == "" {
		return false
	}
	name, value, valued := strings.Cut(item, "=")
	alike := plain(field, name, value, valued)
	name, value = strings.ToLower(strings.TrimSpace(name)), strings.TrimSpace(value)
	if field == headerCacheControl {
		value = unquote(value)
	}
	switch name {
	case "no-store":
		d.noStore = true
	case "no-cache":
		d.noCache = true
	case "private":
		d.private = true
	case "public":
		d.public, d.noStore = true, d.noStore || valued
	case "must-revalidate":
		d.mustRevalidate, d.noStore = true, d.noStore || valued
	case "proxy-revalidate":
		d.proxyRevalidate = true
	case "no-transform":
		d.noTransform = true
	case "max-age":
		d.maxAge = lesser(d.maxAge, seconds(field, value), true)
	case "s-maxage":
		d.sMaxAge = lesser(d.sMaxAge, value, true)
	case "stale-while-revalidate":
		d.swr = lesser(d.swr, value, false)
	case "stale-if-error":
		d.staleIfError = lesser(d.staleIfError, value, false)
	case "immutable":
		// It is no limit.
	default:
		if older(field) && (name == "content" || name == "dca") {
			if d.markup != "" {
				item = d.markup + ", " + item
			}
			d.markup = item
			return true
		}
		d.noStore = d.noStore || older(field) || strings.Contains(name, ";")
	}
	return alike
}

// plain reports whether a directive of field is a name of small letters, alone or with a
// whole number. A targeted field is a dictionary of such members (RFC 9213 section 2.1), and
// a cache passes over a field that is none. Quoted strings and words could be in one too, but
// no directive that makes a lifetime longer has them. In an older field a max-age is plain as
// a sum and with a unit too, unless a number is too long for its caches to count on.
func plain(field, name, value string, valued bool) bool {
	if name == "" || name[0] == '-' || strings.Trim(name, "abcdefghijklmnopqrstuvwxyz-") != "" {
		return false
	}
	if older(field) && name == "max-age" {
		if l, ok := httpfield.ParseLifetime(value); ok && max(l.Fresh, l.Stale) < maxDelta {
			return true
		}
	}
	_, number := parseDigits(value)
	return !valued || number && len(value) <= maxDigits
}

// seconds returns value, that of a max-age in field, as a number of seconds. The caches of the
// older fields read a sum, such as 60+30, and a unit, such as 1d (httpfield.Lifetime). Of a
// sum the first number counts: in the time of the second one the response is stale.
func seconds(field, value string) string {
	if !older(field) {
		return value
	}
	l, ok := httpfield.ParseLifetime(value)
	if !ok {
		return value
	}
	return strconv.FormatInt(int64(l.Fresh/time.Second), 10)
}

// lesser returns the lesser of cur, when it is set, and value read as delta-seconds: an
// invalid value is 0 with zeroInvalid, else none.
func lesser(cur delta, value string, zeroInvalid bool) delta {
	v, ok := parseDelta(value)
	if !ok && !zeroInvalid || cur.set && cur.v <= v {
		return cur
	}
	return delta{set: true, v: v}
}

// parseDelta reads delta-seconds: one or more digits, a value above 2^31
// read as 2^31.
func parseDelta(s string) (int64, bool) {
	v, ok := parseDigits(s)
	return min(v, maxDeltaSeconds), ok
}

// parseDigits reads one or more digits, a value that is too large as the
// largest there is.
func parseDigits(s string) (int64, bool) {
	if s == "" {
		return 0, false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return math.MaxInt64, true
	}
	return v, true
}

// nextDirective splits the first directive off a line at a comma outside a
// quoted string. more is false for the last one, and ended for one whose quoted
// string has no end.
func nextDirective(line string) (item, rest string, more, ended bool) {
	quoted := false
	for i := 0; i < len(line); i++ {
		switch c := line[i]; {
		case c == '\\' && quoted:
			i++
		case c == '"':
			quoted = !quoted
		case c == ',' && !quoted:
			return line[:i], line[i+1:], true, true
		}
	}
	return line, "", false, !quoted
}

// unquote returns a quoted-string's content with its escapes removed, or
// s itself when it is not quoted.
func unquote(s string) string {
	if len(s) < 2 || s[0] != '"' || s[len(s)-1] != '"' {
		return s
	}
	s = s[1 : len(s)-1]
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// mergeVary returns the merged Vary value: the union of the parts' field
// names compared ignoring case, in their first spelling and order, or *
// when a part has it; "" when none has one.
func mergeVary(parts []Part) string {
	var names []string
	for i := range parts {
		for _, line := range parts[i].Header.Values(headerVary) {
			for name := range strings.SplitSeq(line, ",") {
				name = strings.TrimSpace(name)
				switch {
				case name == "":
				case name == "*":
					return "*"
				case !containsFold(names, name):
					names = append(names, name)
				}
			}
		}
	}
	return strings.Join(names, ", ")
}

// containsFold reports whether names holds name, ignoring case.
func containsFold(names []string, name string) bool {
	for _, n := range names {
		if strings.EqualFold(n, name) {
			return true
		}
	}
	return false
}
