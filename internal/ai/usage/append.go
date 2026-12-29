// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package usage

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Limits of one object (targets of docs/architecture/10-observability.md
// "Usage in the access log").
const (
	// MaxRecordBytes is the size of one object. Only an object whose sums
	// alone take more passes it, as with attempts in many currencies: they
	// are written whole, since they complete the usage of the request.
	MaxRecordBytes = 1024
	// maxNameBytes is how much of the object the name of a step or an
	// AIModel takes at most, as JSON text.
	maxNameBytes = 128
)

// flagsBytes is the most that flags takes, with the end of the object.
const flagsBytes = len(`,"truncated":["step","aimodel","attempts","guardrails","detectors"]}`)

// Append appends records to dst as one JSON array, the value of the access
// log field ai, each object at most MaxRecordBytes long, and returns the
// extended slice. An attempt needs its Provider, Model and Settlement, and
// its Currency when it has a price: Decode refuses a record without them. A
// count below zero is written as zero and one above jsonval.MaxSafeInteger
// as that, and invalid UTF-8 in a name as U+FFFD.
func Append(dst []byte, records []Record) []byte {
	dst = append(dst, '[')
	for i := range records {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = appendRecord(dst, &records[i])
	}
	return append(dst, ']')
}

// appendRecord appends r as one object.
func appendRecord(dst []byte, r *Record) []byte {
	start := len(dst)
	var cut []string
	name := func(member, v string) {
		short, whole := shorten(v)
		dst = appendText(dst, member, short)
		if !whole {
			cut = append(cut, member)
		}
	}
	dst = append(dst, '{')
	name(memberStep, r.Step)
	name(memberAIModel, r.AIModel)
	dst = appendText(dst, memberCache, string(r.Cache))
	head := len(dst)

	// Nearly every record fits whole.
	dst = appendList(dst, memberAttempts, r.Attempts, appendAttempt)
	dst = appendList(dst, memberGuardrails, r.Guardrails, appendGuardrail)
	dst = append(appendNames(dst, memberTruncated, cut), '}')
	if len(dst)-start <= MaxRecordBytes {
		return dst
	}

	// Attempts come first, since they hold the cost, and guardrail decisions
	// get the room they leave.
	dst = dst[:head]
	room := MaxRecordBytes - (head - start) - flagsBytes
	dst, summed := fitAttempts(dst, r.Attempts, room)
	if summed {
		cut = append(cut, memberAttempts)
	}
	guardrails, missing := fitGuardrails(r.Guardrails, room-(len(dst)-head))
	dst = appendList(dst, memberGuardrails, guardrails, appendGuardrail)
	return append(appendNames(dst, memberTruncated, append(cut, missing...)), '}')
}

// fitAttempts appends the member attempts in at most room bytes and reports
// whether it had to add some attempts up. The attempts it keeps stay in
// order, and one sum per currency follows them.
func fitAttempts(dst []byte, attempts []Attempt, room int) (out []byte, summed bool) {
	if len(attempts) == 0 {
		return dst, false
	}
	entries := make([][]byte, len(attempts))
	size := len(`,"attempts":[]`)
	for i := range attempts {
		entries[i] = appendAttempt(nil, &attempts[i])
		size += len(entries[i]) + 1
	}
	var sums []Attempt
	var tail []byte
	for _, i := range foldOrder(attempts, func(i int) bool { return len(entries[i]) > room }) {
		if size+len(tail) <= room {
			break
		}
		size -= len(entries[i]) + 1
		entries[i] = nil
		sums = addTo(sums, &attempts[i])
		tail = tail[:0]
		for j := range sums {
			tail = append(appendAttempt(tail, &sums[j]), ',')
		}
	}
	dst = append(appendName(dst, memberAttempts), '[')
	for _, e := range entries {
		if e != nil {
			dst = append(append(dst, e...), ',')
		}
	}
	dst = append(dst, tail...)
	dst[len(dst)-1] = ']'
	return dst, sums != nil
}

// fitGuardrails returns the decisions that fit into room bytes as the member
// guardrails, and the names of what is missing. The first decisions come
// first, and the names of their detectors get the room that is left then.
func fitGuardrails(decisions []Guardrail, room int) (fit []Guardrail, missing []string) {
	room -= len(`,"guardrails":[]`)
	for _, g := range decisions {
		g.Detectors = nil
		size := len(appendGuardrail(nil, &g)) + 1
		if size > room {
			missing = append(missing, memberGuardrails)
			break
		}
		room -= size
		fit = append(fit, g)
	}
	whole := true
	for i := range fit {
		left := room - len(`,"detectors":[]`)
		for _, name := range decisions[i].Detectors {
			size := len(appendString(nil, name)) + 1
			if size > left {
				whole = false
				continue
			}
			left -= size
			fit[i].Detectors, room = append(fit[i].Detectors, name), left
		}
	}
	if !whole {
		missing = append(missing, memberDetectors)
	}
	return fit, missing
}

// foldOrder returns the indexes of attempts in the order in which they give
// way to a sum: those too long for any object first, then those that used
// nothing, those that lost their usage, and last those that reported it,
// whose cost a sum no longer names the provider of. Of two alike the earlier
// one goes first, since the last attempt is the one that answered.
func foldOrder(attempts []Attempt, tooLong func(i int) bool) []int {
	order := make([]int, len(attempts))
	for i := range order {
		order[i] = i
	}
	rank := func(i int) int {
		if tooLong(i) {
			return -1
		}
		return int(attempts[i].Settlement.Outcome())
	}
	slices.SortStableFunc(order, func(i, j int) int { return cmp.Compare(rank(i), rank(j)) })
	return order
}

// addTo adds a to the sum of its currency in sums, which are in the order of
// their currencies.
func addTo(sums []Attempt, a *Attempt) []Attempt {
	i, found := slices.BinarySearchFunc(sums, a.Currency, func(s Attempt, currency string) int {
		return cmp.Compare(s.Currency, currency)
	})
	if !found {
		sums = slices.Insert(sums, i, Attempt{Currency: a.Currency})
	}
	s := &sums[i]
	s.Summed += max(a.Summed, 1)
	s.SummedLost += a.LostUsage()
	s.Usage = s.Usage.Add(a.Usage)
	s.Cost = s.Cost.Add(a.Cost)
	s.Approximate = s.Approximate || a.Approximate
	return sums
}

// appendAttempt appends a as one object. A count of zero is left out, and so
// is the cost of an attempt without a price.
func appendAttempt(dst []byte, a *Attempt) []byte {
	dst = append(dst, '{')
	dst = appendCount(dst, memberSummed, a.Summed)
	dst = appendCount(dst, memberUsageMissing, a.SummedLost)
	dst = appendText(dst, memberCandidate, a.Candidate)
	dst = appendText(dst, memberProvider, a.Provider)
	dst = appendText(dst, memberModel, a.Model)
	dst = appendText(dst, memberSettlement, string(a.Settlement))
	dst = appendCount(dst, memberInput, a.Usage.Input)
	dst = appendCount(dst, memberCacheRead, a.Usage.CacheRead)
	dst = appendCount(dst, memberCacheWrite, a.Usage.CacheWrite)
	dst = appendCount(dst, memberExtendedCacheWrite, a.Usage.ExtendedCacheWrite)
	dst = appendCount(dst, memberOutput, a.Usage.Output)
	dst = appendCount(dst, memberReasoning, a.Usage.Reasoning)
	dst = appendCount(dst, memberWebSearch, a.Usage.WebSearches)
	dst = appendCount(dst, memberWebFetch, a.Usage.WebFetches)
	if a.Currency != "" {
		dst = appendText(dst, memberCurrency, a.Currency)
		dst = appendText(dst, memberPricingVersion, a.PricingVersion)
		dst = appendText(dst, memberCost, a.Cost.String())
		if a.Approximate {
			dst = append(appendName(dst, memberApproximate), "true"...)
		}
	}
	return append(dst, '}')
}

// appendGuardrail appends g as one object.
func appendGuardrail(dst []byte, g *Guardrail) []byte {
	dst = append(dst, '{')
	dst = appendText(dst, memberPolicy, g.Policy)
	dst = appendText(dst, memberPhase, g.Phase.String())
	dst = appendText(dst, memberAction, string(g.Action))
	dst = appendNames(dst, memberDetectors, g.Detectors)
	return append(dst, '}')
}

// appendList appends the member name with the objects that one makes of
// list, or nothing for an empty list.
func appendList[T any](dst []byte, name string, list []T, one func([]byte, *T) []byte) []byte {
	if len(list) == 0 {
		return dst
	}
	dst = append(appendName(dst, name), '[')
	for i := range list {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = one(dst, &list[i])
	}
	return append(dst, ']')
}

// appendNames appends the member name with a list of names, or nothing for
// an empty list.
func appendNames(dst []byte, name string, list []string) []byte {
	return appendList(dst, name, list, func(dst []byte, s *string) []byte { return appendString(dst, *s) })
}

// appendName appends the name of the next member of the object that dst ends
// with.
func appendName(dst []byte, name string) []byte {
	if dst[len(dst)-1] != '{' {
		dst = append(dst, ',')
	}
	return append(appendString(dst, name), ':')
}

// appendText appends the member name with the string v, or nothing for an
// empty one.
func appendText(dst []byte, name, v string) []byte {
	if v == "" {
		return dst
	}
	return appendString(appendName(dst, name), v)
}

// appendCount appends the member name with the count n, or nothing for one
// that is not above zero.
func appendCount(dst []byte, name string, n int64) []byte {
	if n <= 0 {
		return dst
	}
	return strconv.AppendInt(appendName(dst, name), min(n, jsonval.MaxSafeInteger), 10)
}

// appendString appends s as a JSON string.
func appendString(dst []byte, s string) []byte {
	// AppendString fails on invalid UTF-8 alone.
	dst, _ = jsonval.AppendString(dst, strings.ToValidUTF8(s, "\uFFFD"))
	return dst
}

// shorten returns the start of s whose JSON text is at most maxNameBytes
// long without its quotes, whole characters only, and whether that is all of
// s.
func shorten(s string) (short string, whole bool) {
	if len(s) <= maxNameBytes/len(`\u0000`) {
		return s, true
	}
	size := 0
	var one [2 * utf8.UTFMax]byte
	for i, c := range s {
		size += len(appendString(one[:0], string(c))) - len(`""`)
		if size > maxNameBytes {
			return s[:i], false
		}
	}
	return s, true
}
