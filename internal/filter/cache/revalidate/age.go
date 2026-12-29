// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revalidate

import (
	"net/http"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/httpfield"
)

// The fields that some caches in front of the Node go by in place of Cache-Control, and that
// are older than targeted fields such as CDN-Cache-Control (RFC 9213). These caches need not
// know Age.
const (
	surrogateControl = "Surrogate-Control"
	edgeControl      = "Edge-Control"
	accelExpires     = "X-Accel-Expires"
)

// SetAge gives h, the header section of a stored response that is served at age, its Age. It
// also takes the seconds of that field off the lifetimes in the older fields: a cache that
// goes by one of them would else keep the response as long as a new one. It changes the
// values of h in place.
//
// In Surrogate-Control and Edge-Control these are max-age, s-maxage and cache-maxage, sums
// and units included (httpfield.Lifetime). stale-while-revalidate and stale-if-error lose the
// time since the shortest of them ended. X-Accel-Expires has a number of seconds, or @ and
// the Unix time at which the lifetime ends, which stays as it is.
//
// No lifetime gets below 0. One that cannot be read becomes 0, and a line that ends in a
// quoted string without an end becomes no-store: as they are they might be too long, and
// without them the cache could go by another field that allows more. Everything else stays.
func SetAge(h http.Header, age time.Duration) {
	h["Age"] = []string{FormatAge(age)}
	if age < time.Second {
		return
	}
	age = age.Truncate(time.Second)
	takeAge(h[surrogateControl], age)
	takeAge(h[edgeControl], age)
	for i, v := range h[accelExpires] {
		h[accelExpires][i] = agedExpires(v, age)
	}
}

// agedExpires returns v, a value of X-Accel-Expires, less age.
func agedExpires(v string, age time.Duration) string {
	number, date := strings.CutPrefix(httpfield.TrimOWS(v), "@")
	life, ok := parseDelta(number)
	if ok && date || number == "" && !date {
		return v
	}
	return FormatAge(life - age)
}

// takeAge takes age off the lifetimes in lines, those of a Surrogate-Control or Edge-Control
// field.
func takeAge(lines []string, age time.Duration) {
	// past is the time since the shortest lifetime ended.
	var past time.Duration
	for _, line := range lines {
		list, _ := splitList(line)
		for _, item := range list {
			if d := parseTimed(item); d.kind == isLifetime {
				past = max(past, age-d.time.Fresh)
			}
		}
	}
	for i, line := range lines {
		list, ok := splitList(line)
		if !ok {
			lines[i] = "no-store"
			continue
		}
		for k, item := range list {
			switch d := parseTimed(item); {
			case d.kind == isLifetime:
				list[k] = d.less(age)
			case d.kind == isWindow && past > 0:
				list[k] = d.less(past)
			}
		}
		lines[i] = strings.Join(list, ",")
	}
}

// timedKind is what the time of a directive says, 0 for one without a time that runs out.
type timedKind uint8

const (
	// isLifetime says for how long a response is fresh, and isWindow how much longer a
	// cache may give it.
	isLifetime timedKind = iota + 1
	isWindow
)

// timed is a directive with a time, in three parts: name, up to its equals sign, the time and
// params, from the first semicolon on.
type timed struct {
	kind   timedKind
	name   string
	time   httpfield.Lifetime
	params string
}

// parseTimed reads a list element. A time that cannot be read is 0.
func parseTimed(item string) timed {
	name, value, _ := strings.Cut(item, "=")
	d := timed{name: name}
	switch strings.ToLower(httpfield.TrimOWS(name)) {
	case "max-age", "s-maxage", "cache-maxage":
		d.kind = isLifetime
	case "stale-while-revalidate", "stale-if-error":
		d.kind = isWindow
	default:
		return d
	}
	if i := strings.IndexByte(value, ';'); i >= 0 {
		value, d.params = value[:i], value[i:]
	}
	d.time, _ = httpfield.ParseLifetime(httpfield.TrimOWS(value))
	return d
}

// less returns d with its time less age.
func (d timed) less(age time.Duration) string {
	return d.name + "=" + d.time.Less(age).String() + d.params
}

// splitList splits a line at its commas outside quoted strings. ok is false where a quoted
// string has no end.
func splitList(line string) (list []string, ok bool) {
	start := 0
	for i := 0; i < len(line); {
		switch line[i] {
		case '"':
			if _, i, ok = quotedString(line, i); !ok {
				return nil, false
			}
		case ',':
			list = append(list, line[start:i])
			i++
			start = i
		default:
			i++
		}
	}
	return append(list, line[start:]), true
}
