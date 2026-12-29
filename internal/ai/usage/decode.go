// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package usage

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Bounds of what a reader takes. They are far above what Append writes for
// any request, so they stop only what no Node wrote.
const (
	// MaxListBytes is the longest text of the field ai that Decode reads.
	MaxListBytes = 1 << 20
	// maxRecords, maxAttempts, maxGuardrails and maxNames are the most entries
	// of the list and of the lists of one object.
	maxRecords    = 1024
	maxAttempts   = 1024
	maxGuardrails = 1024
	maxNames      = 1024
	// maxTextBytes is the longest name or decimal of a record.
	maxTextBytes = MaxRecordBytes
	// maxDepth is how deep a record nests: the list, its objects, their
	// lists, the objects of those and lists of names in them. Members of a
	// newer release may nest deeper.
	maxDepth = 16
)

// Reasons for which a record is refused.
var (
	errList     = errors.New("it is not a list")
	errObject   = errors.New("it is not an object")
	errText     = errors.New("it is not a non-empty string")
	errLong     = fmt.Errorf("it is longer than %d bytes", maxTextBytes)
	errEntries  = errors.New("it has too many entries")
	errCount    = errors.New("it is not a whole number from 0 to 9007199254740991")
	errBool     = errors.New("it is not true or false")
	errValue    = errors.New("it is no value of this member")
	errCurrency = errors.New("it is not three capital letters")
	errDecimal  = errors.New("it is not a decimal number")
	errMissing  = errors.New("it is missing")
	errAlone    = errors.New("it is there without the currency")
	errSum      = errors.New("it names what only a single attempt has")
	errLost     = errors.New("it is more than the attempts added up")
	errListSize = fmt.Errorf("the usage records are longer than %d bytes", MaxListBytes)
)

// Decode reads data, the value of the access log field ai as JSON text of at
// most MaxListBytes. It ignores members it does not know. An error names the
// first member that is not what Append writes, without its value.
func Decode(data []byte) ([]Record, error) {
	if len(data) > MaxListBytes {
		return nil, errListSize
	}
	v, _, err := jsonval.Decode(data, jsonval.Options{MaxDepth: maxDepth})
	if err != nil {
		return nil, err
	}
	return DecodeValue(v)
}

// DecodeValue is Decode for a list that is decoded already, as a tree of
// jsonval: the reader of a record in another encoding makes one of it and
// bounds its size.
func DecodeValue(v any) ([]Record, error) {
	var d decoder
	records := list(&d, "ai", v, maxRecords, d.record)
	if d.err != nil {
		return nil, d.err
	}
	return records, nil
}

// decoder reads records and keeps the first error.
type decoder struct{ err error }

// fail records that the member at is refused for reason.
func (d *decoder) fail(at string, reason error) {
	if d.err == nil {
		d.err = fmt.Errorf("%s: %w", at, reason)
	}
}

// list reads v, at most most entries, each by one.
func list[T any](d *decoder, at string, v any, most int, one func(at string, v any) T) []T {
	entries, ok := v.([]any)
	switch {
	case !ok:
		d.fail(at, errList)
	case len(entries) > most:
		d.fail(at, errEntries)
	}
	if d.err != nil || len(entries) == 0 {
		return nil
	}
	out := make([]T, 0, len(entries))
	for i, e := range entries {
		out = append(out, one(at+"["+strconv.Itoa(i)+"]", e))
		if d.err != nil {
			return nil
		}
	}
	return out
}

// members are the members of one object of a record.
type members struct {
	d  *decoder
	o  *jsonval.Object
	at string
}

// object reads v as an object. One that is none has no members, so whoever
// reads them goes on to the error.
func (d *decoder) object(at string, v any) members {
	o, ok := v.(*jsonval.Object)
	if !ok {
		d.fail(at, errObject)
	}
	return members{d: d, o: o, at: at}
}

// fail records that the member name is refused for reason.
func (m members) fail(name string, reason error) { m.d.fail(m.at+"."+name, reason) }

// has reports whether the object has the member name.
func (m members) has(name string) bool { return m.o.Has(name) }

// text returns the member name, "" when the object has none.
func (m members) text(name string) string {
	v, ok := m.o.Get(name)
	if !ok {
		return ""
	}
	s, ok := v.(string)
	switch {
	case !ok || s == "":
		m.fail(name, errText)
	case len(s) > maxTextBytes:
		m.fail(name, errLong)
	default:
		return s
	}
	return ""
}

// required returns the member name, which the object must have.
func (m members) required(name string) string {
	if !m.has(name) {
		m.fail(name, errMissing)
	}
	return m.text(name)
}

// count returns the member name, zero when the object has none.
func (m members) count(name string) int64 {
	v, ok := m.o.Get(name)
	if !ok {
		return 0
	}
	n, _ := v.(json.Number)
	c, err := strconv.ParseInt(string(n), 10, 64)
	if err != nil || c < 0 || c > jsonval.MaxSafeInteger {
		m.fail(name, errCount)
		return 0
	}
	return c
}

// flag returns the member name, false when the object has none.
func (m members) flag(name string) bool {
	v, ok := m.o.Get(name)
	if !ok {
		return false
	}
	b, ok := v.(bool)
	if !ok {
		m.fail(name, errBool)
	}
	return b
}

// known returns the member name, which must be one of values. Without the
// member it returns "".
func known[T ~string](m members, name string, values ...T) T {
	s := m.text(name)
	for _, v := range values {
		if string(v) == s {
			return v
		}
	}
	if s != "" {
		m.fail(name, errValue)
	}
	return ""
}

// record reads one object of the list.
func (d *decoder) record(at string, v any) Record {
	m := d.object(at, v)
	r := Record{
		Step:    m.text(memberStep),
		AIModel: m.text(memberAIModel),
		Cache:   known(m, memberCache, CacheHit, CacheMiss, CacheBypass),
	}
	if v, ok := m.o.Get(memberAttempts); ok {
		r.Attempts = list(d, at+"."+memberAttempts, v, maxAttempts, d.attempt)
	}
	if v, ok := m.o.Get(memberGuardrails); ok {
		r.Guardrails = list(d, at+"."+memberGuardrails, v, maxGuardrails, d.guardrail)
	}
	if v, ok := m.o.Get(memberTruncated); ok {
		r.Truncated = list(d, at+"."+memberTruncated, v, maxNames, d.name)
	}
	return r
}

// name reads one entry of a list of names.
func (d *decoder) name(at string, v any) string {
	s, ok := v.(string)
	switch {
	case !ok || s == "":
		d.fail(at, errText)
	case len(s) > maxTextBytes:
		d.fail(at, errLong)
	}
	return s
}

// attempt reads one attempt, or the sum of several.
func (d *decoder) attempt(at string, v any) Attempt {
	m := d.object(at, v)
	a := Attempt{
		Usage: ai.Usage{
			Input: m.count(memberInput), CacheRead: m.count(memberCacheRead),
			CacheWrite: m.count(memberCacheWrite), ExtendedCacheWrite: m.count(memberExtendedCacheWrite),
			Output: m.count(memberOutput), Reasoning: m.count(memberReasoning),
			WebSearches: m.count(memberWebSearch), WebFetches: m.count(memberWebFetch),
		},
		Summed: m.count(memberSummed), SummedLost: m.count(memberUsageMissing),
	}
	if a.Summed > 0 {
		for _, name := range []string{memberCandidate, memberProvider, memberModel, memberSettlement, memberPricingVersion} {
			if m.has(name) {
				m.fail(name, errSum)
			}
		}
	} else {
		a.Candidate = m.text(memberCandidate)
		a.Provider, a.Model = m.required(memberProvider), m.required(memberModel)
		m.required(memberSettlement)
		a.Settlement = known(m, memberSettlement, SettlementReported, SettlementFailed, SettlementDisconnect,
			SettlementInterrupted, SettlementNoneReported, SettlementAbandoned, SettlementOversized)
	}
	if a.SummedLost > a.Summed {
		m.fail(memberUsageMissing, errLost)
	}
	m.price(&a)
	return a
}

// price reads what the attempt a costs. The members of a price come
// together, or none is there.
func (m members) price(a *Attempt) {
	if !m.has(memberCurrency) {
		for _, name := range []string{memberPricingVersion, memberCost, memberApproximate} {
			if m.has(name) {
				m.fail(name, errAlone)
			}
		}
		return
	}
	a.Currency = m.text(memberCurrency)
	if !currencyCode(a.Currency) {
		m.fail(memberCurrency, errCurrency)
	}
	a.PricingVersion = m.text(memberPricingVersion)
	if text := m.required(memberCost); text != "" {
		c, err := price.ParseCost(text)
		if err != nil {
			m.fail(memberCost, errDecimal)
		}
		a.Cost = c
	}
	a.Approximate = m.flag(memberApproximate)
}

// currencyCode reports whether s has the form of an ISO 4217 code, which a
// Bundle holds a pricing.currency to.
func currencyCode(s string) bool {
	if len(s) != 3 {
		return false
	}
	for _, c := range []byte(s) {
		if c < 'A' || c > 'Z' {
			return false
		}
	}
	return true
}

// guardrail reads one guardrail decision.
func (d *decoder) guardrail(at string, v any) Guardrail {
	m := d.object(at, v)
	g := Guardrail{Policy: m.required(memberPolicy)}
	if text := m.required(memberPhase); text != "" {
		p, ok := phase.Parse(v1alpha1.Phase(text))
		if !ok {
			m.fail(memberPhase, errValue)
		}
		g.Phase = p
	}
	m.required(memberAction)
	g.Action = known(m, memberAction, GuardrailBlock, GuardrailRedact, GuardrailFlag, GuardrailSkip)
	if v, ok := m.o.Get(memberDetectors); ok {
		g.Detectors = list(d, at+"."+memberDetectors, v, maxNames, d.name)
	}
	return g
}
