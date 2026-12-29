// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package usage

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
)

// cost reads a cost that a test writes as text.
func cost(t testing.TB, s string) price.Cost {
	t.Helper()
	c, err := price.ParseCost(s)
	if err != nil {
		t.Fatalf("ParseCost(%q): %v", s, err)
	}
	return c
}

// priced is an attempt that reported n input tokens at the cost amount.
func priced(t testing.TB, provider string, n int64, currency, amount string) Attempt {
	t.Helper()
	return Attempt{
		Candidate: "c-" + provider, Provider: provider, Model: "model-of-" + provider,
		Settlement: SettlementReported, Usage: ai.Usage{Input: n, Output: 1},
		Currency: currency, PricingVersion: "2026-09-01", Cost: cost(t, amount),
	}
}

// failed is an attempt that used nothing.
func failed(provider string) Attempt {
	return Attempt{Candidate: "c-" + provider, Provider: provider, Model: "model-of-" + provider, Settlement: SettlementFailed}
}

// one is the object that Append writes for r.
func one(t testing.TB, r Record) string {
	t.Helper()
	text := string(Append(nil, []Record{r}))
	if !json.Valid([]byte(text)) {
		t.Fatalf("Append wrote invalid JSON: %s", text)
	}
	return strings.TrimSuffix(strings.TrimPrefix(text, "["), "]")
}

// TestAppendMembers: every member has its name and its place in the object. The error
// class of a failed attempt is none of them.
func TestAppendMembers(t *testing.T) {
	records := []Record{
		{
			Step: "summary", AIModel: "support-chat", Cache: CacheMiss,
			Attempts: []Attempt{
				{Candidate: "primary", Provider: "anthropic-prod", Model: "claude-sonnet-4-5", Settlement: SettlementFailed, ErrorClass: "credential"},
				{
					Candidate: "backup", Provider: "openai-prod", Model: "gpt-4.1-mini", Settlement: SettlementReported,
					Usage:    ai.Usage{Input: 1, CacheRead: 2, CacheWrite: 3, ExtendedCacheWrite: 4, Output: 6, Reasoning: 5, WebSearches: 7, WebFetches: 8},
					Currency: "USD", PricingVersion: "2026-09-01", Cost: cost(t, "0.0375"), Approximate: true,
				},
			},
			Guardrails: []Guardrail{
				{Policy: "guardrail-support", Phase: phase.OnRequestBody, Action: GuardrailRedact, Detectors: []string{"card-number", "code-names"}},
				{Policy: "guardrail-media", Phase: phase.OnRequestBody, Action: GuardrailFlag},
			},
		},
		{Attempts: []Attempt{{
			Provider: "openai-prod", Model: "text-embedding-3-small", Settlement: SettlementReported, Usage: ai.Usage{Input: 12},
		}}},
		{AIModel: "support-chat", Cache: CacheHit},
		{},
	}
	want := `[{"step":"summary","aimodel":"support-chat","cache":"miss","attempts":[` +
		`{"candidate":"primary","provider":"anthropic-prod","model":"claude-sonnet-4-5","settlement":"failed"},` +
		`{"candidate":"backup","provider":"openai-prod","model":"gpt-4.1-mini","settlement":"reported",` +
		`"input":1,"cache_read":2,"cache_write":3,"extended_cache_write":4,"output":6,"reasoning":5,"web_search":7,"web_fetch":8,` +
		`"currency":"USD","pricing_version":"2026-09-01","cost":"0.0375","approximate":true}],` +
		`"guardrails":[{"policy":"guardrail-support","phase":"onRequestBody","action":"redact","detectors":["card-number","code-names"]},` +
		`{"policy":"guardrail-media","phase":"onRequestBody","action":"flag"}]},` +
		`{"attempts":[{"provider":"openai-prod","model":"text-embedding-3-small","settlement":"reported","input":12}]},` +
		`{"aimodel":"support-chat","cache":"hit"},{}]`
	if got := string(Append(nil, records)); got != want {
		t.Errorf("Append =\n%s\nwant\n%s", got, want)
	}
	if got := string(Append([]byte(`"ai":`), nil)); got != `"ai":[]` {
		t.Errorf("Append of no record behind a member name = %s", got)
	}
}

// TestAppendPrice: an attempt with a price holds its cost even when that is
// nothing, and one without a price holds none of a price's members.
func TestAppendPrice(t *testing.T) {
	a := Attempt{Provider: "p", Model: "m", Settlement: SettlementDisconnect, Currency: "EUR", PricingVersion: "v1"}
	if got, want := one(t, Record{Attempts: []Attempt{a}}), `{"attempts":[{"provider":"p","model":"m","settlement":"disconnect","currency":"EUR","pricing_version":"v1","cost":"0"}]}`; got != want {
		t.Errorf("a priced attempt that lost its usage = %s, want %s", got, want)
	}
	a = Attempt{Provider: "p", Model: "m", Settlement: SettlementReported, Usage: ai.Usage{Output: 9}, PricingVersion: "v1", Cost: cost(t, "3"), Approximate: true}
	if got, want := one(t, Record{Attempts: []Attempt{a}}), `{"attempts":[{"provider":"p","model":"m","settlement":"reported","output":9}]}`; got != want {
		t.Errorf("an attempt without a currency = %s, want %s", got, want)
	}
}

// totals adds up what attempts used and cost, by currency.
func totals(attempts []Attempt) map[string]string {
	sums := map[string]*Attempt{}
	for i := range attempts {
		a := &attempts[i]
		s := sums[a.Currency]
		if s == nil {
			s = &Attempt{}
			sums[a.Currency] = s
		}
		s.Summed += max(a.Summed, 1)
		s.SummedLost += a.LostUsage()
		s.Usage = s.Usage.Add(a.Usage)
		s.Cost = s.Cost.Add(a.Cost)
		s.Approximate = s.Approximate || a.Approximate
	}
	out := map[string]string{}
	for currency, s := range sums {
		out[currency] = fmt.Sprintf("%d attempts, %d lost, %+v, %s, approximate %t", s.Summed, s.SummedLost, s.Usage, s.Cost, s.Approximate)
	}
	return out
}

// decodeOne reads the object text as Decode reads it in a list.
func decodeOne(t testing.TB, text string) Record {
	t.Helper()
	records, err := Decode([]byte("[" + text + "]"))
	if err != nil {
		t.Fatalf("Decode(%s): %v", text, err)
	}
	return records[0]
}

// TestAppendLimit: whatever a record holds, its object stays within
// MaxRecordBytes, every attempt that is not in it is in the sum of its
// currency, and the usage and the cost of the call stay complete.
func TestAppendLimit(t *testing.T) {
	long := priced(t, "openai-prod", 9_007_199_254_740_991, "USD", "27021597764.222973")
	long.Model = strings.Repeat("m", 2000)
	version := priced(t, "openai-prod", 10, "USD", "0.5")
	version.PricingVersion = strings.Repeat("v", 1100)
	lost := priced(t, "azure", 700, "EUR", "0.021")
	lost.Settlement, lost.Approximate = SettlementInterrupted, true
	unpriced := Attempt{Candidate: "local", Provider: "ollama", Model: "llama", Settlement: SettlementReported, Usage: ai.Usage{Input: 30, Output: 5}}
	mixed := []Attempt{failed("openai-prod"), lost, unpriced, failed("mistral"), priced(t, "anthropic-prod", 1200, "USD", "0.0375")}
	for _, tt := range []struct {
		name     string
		attempts []Attempt
		// kept are the providers of the attempts that keep their entry.
		kept []string
		// sums are the currencies of the sums behind them.
		sums []string
	}{
		{"three attempts fit", mixed[:3], []string{"openai-prod", "azure", "ollama"}, nil},
		{"attempts that used nothing give way first", slices.Concat(mixed, mixed[4:], mixed[4:]), []string{"anthropic-prod", "anthropic-prod", "anthropic-prod"}, []string{"", "EUR"}},
		{"one attempt with a long model", []Attempt{long}, nil, []string{"USD"}},
		{"an attempt with a long version between two others", []Attempt{mixed[4], version, mixed[4]}, []string{"anthropic-prod", "anthropic-prod"}, []string{"USD"}},
		{"many attempts in three currencies", slices.Concat(slices.Repeat(mixed, 20), []Attempt{priced(t, "last", 1, "GBP", "0.1")}), []string{"last"}, []string{"", "EUR", "USD"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			text := one(t, Record{Step: "summary", AIModel: "support-chat", Attempts: tt.attempts})
			if len(text) > MaxRecordBytes {
				t.Errorf("the object has %d bytes, more than %d", len(text), MaxRecordBytes)
			}
			r := decodeOne(t, text)
			var kept, sums []string
			for i := range r.Attempts {
				if a := &r.Attempts[i]; a.Summed > 0 {
					sums = append(sums, a.Currency)
				} else {
					if sums != nil {
						t.Errorf("attempt %d follows a sum", i)
					}
					kept = append(kept, a.Provider)
				}
			}
			// The last attempts stay, so what is kept ends as wanted.
			if len(kept) < len(tt.kept) || !slices.Equal(kept[len(kept)-len(tt.kept):], tt.kept) {
				t.Errorf("the object keeps the attempts at %v, want %v last", kept, tt.kept)
			}
			if !slices.Equal(sums, tt.sums) {
				t.Errorf("the object has sums in %q, want %q", sums, tt.sums)
			}
			if want := tt.sums != nil; slices.Contains(r.Truncated, "attempts") != want {
				t.Errorf("truncated = %q, want attempts in it: %t", r.Truncated, want)
			}
			if got, want := totals(r.Attempts), totals(tt.attempts); !reflect.DeepEqual(got, want) {
				t.Errorf("the object adds up to\n%v\nwant\n%v", got, want)
			}
		})
	}
}

// TestAppendExactLimit: an object of MaxRecordBytes is whole, and one byte
// more folds an attempt.
func TestAppendExactLimit(t *testing.T) {
	r := Record{AIModel: "support-chat", Attempts: []Attempt{priced(t, "a", 1, "USD", "1"), priced(t, "b", 1, "USD", "1")}}
	r.Attempts[0].Model += strings.Repeat("m", MaxRecordBytes-len(one(t, r)))
	if text := one(t, r); len(text) != MaxRecordBytes || decodeOne(t, text).Truncated != nil {
		t.Errorf("an object of %d bytes is cut: %s", len(text), text)
	}
	r.Attempts[0].Model += "m"
	got := decodeOne(t, one(t, r))
	if !slices.Equal(got.Truncated, []string{"attempts"}) || got.Attempts[0].Provider != "b" || got.Attempts[1].Summed != 1 {
		t.Errorf("one byte more gives %+v, want the attempt at b and a sum of one", got)
	}
}

// TestAppendManyCurrencies: sums are never left out, even when they take
// more than MaxRecordBytes.
func TestAppendManyCurrencies(t *testing.T) {
	var attempts []Attempt
	for i := range 26 {
		attempts = append(attempts, priced(t, "p", 1, "US"+string(rune('A'+i)), "0.25"))
	}
	text := one(t, Record{AIModel: "support-chat", Attempts: attempts})
	r := decodeOne(t, text)
	if len(text) <= MaxRecordBytes || len(r.Attempts) != 26 {
		t.Errorf("26 currencies take %d bytes in %d entries, want a sum for each", len(text), len(r.Attempts))
	}
	if got, want := totals(r.Attempts), totals(attempts); !reflect.DeepEqual(got, want) {
		t.Errorf("the sums are %v, want %v", got, want)
	}
}

// TestAppendGuardrails: guardrail decisions take the room the attempts leave,
// in their order, and the object says when some are missing.
func TestAppendGuardrails(t *testing.T) {
	var results []Guardrail
	for i := range 30 {
		results = append(results, Guardrail{Policy: fmt.Sprintf("guardrail-%02d", i), Phase: phase.OnResponse, Action: GuardrailFlag})
	}
	alone := decodeOne(t, one(t, Record{AIModel: "m", Guardrails: results}))
	beside := decodeOne(t, one(t, Record{AIModel: "m", Attempts: []Attempt{priced(t, "a", 1, "USD", "1"), priced(t, "b", 1, "USD", "1")}, Guardrails: results}))
	for name, r := range map[string]Record{"alone": alone, "beside two attempts": beside} {
		if n := len(r.Guardrails); n == 0 || n == len(results) || !reflect.DeepEqual(r.Guardrails, results[:n]) {
			t.Errorf("%s, the object holds %d of %d results: %v", name, n, len(results), r.Guardrails)
		}
		if !slices.Equal(r.Truncated, []string{"guardrails"}) {
			t.Errorf("%s, truncated = %q, want guardrails alone", name, r.Truncated)
		}
	}
	if len(beside.Attempts) != 2 || len(beside.Guardrails) >= len(alone.Guardrails) {
		t.Errorf("beside two attempts the object holds %d attempts and %d results, want both attempts and fewer than %d results",
			len(beside.Attempts), len(beside.Guardrails), len(alone.Guardrails))
	}
	// Attempts that fill the object leave no room for any.
	full := Record{Attempts: slices.Repeat([]Attempt{priced(t, "a", 1, "USD", "1")}, 30), Guardrails: results}
	text := one(t, full)
	if r := decodeOne(t, text); len(text) > MaxRecordBytes || !slices.Equal(r.Truncated, []string{"attempts", "guardrails"}) {
		t.Errorf("30 attempts and 30 results take %d bytes, truncated %q", len(text), r.Truncated)
	}
}

// TestAppendDetectors: the names of detectors take the room that the attempts
// and the decisions leave, the first ones first, and the object says when some
// are missing. It stays within MaxRecordBytes however many there are and
// however long one is.
func TestAppendDetectors(t *testing.T) {
	// decided are n decisions with 100 detectors each.
	decided := func(n int) []Guardrail {
		var out []Guardrail
		for i := range n {
			g := Guardrail{Policy: fmt.Sprintf("guardrail-%02d", i), Phase: phase.OnResponse, Action: GuardrailFlag}
			for k := range 100 {
				g.Detectors = append(g.Detectors, fmt.Sprintf("detector-%02d-%02d", i, k))
			}
			out = append(out, g)
		}
		return out
	}
	attempts := func(n int) []Attempt { return slices.Repeat([]Attempt{priced(t, "a", 1, "USD", "1")}, n) }
	long := decided(1)
	long[0].Detectors = []string{"a", strings.Repeat("b", 2000), "c", strings.Repeat("\x01", 200), "d"}
	for _, tt := range []struct {
		name       string
		attempts   []Attempt
		guardrails []Guardrail
		// want is how many of the decisions are there, and names how many names each
		// has. truncated says what is missing.
		want      int
		names     []int
		truncated []string
	}{
		{"one decision", nil, decided(1), 1, []int{49}, []string{"detectors"}},
		{"the first of two decisions takes the room", nil, decided(2), 2, []int{46}, []string{"detectors"}},
		{"beside two attempts", attempts(2), decided(2), 2, []int{26}, []string{"detectors"}},
		{"beside as many attempts as fit", attempts(5), decided(1), 1, []int{2}, []string{"detectors"}},
		{"names too long for any object", nil, long, 1, []int{3}, []string{"detectors"}},
		{"decisions that do not fit either", nil, decided(20), 14, []int{1}, []string{"guardrails", "detectors"}},
		{"attempts that take the room", attempts(30), decided(1), 0, nil, []string{"attempts", "guardrails"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			text := one(t, Record{AIModel: "m", Attempts: tt.attempts, Guardrails: tt.guardrails})
			if len(text) > MaxRecordBytes {
				t.Errorf("the object has %d bytes, more than %d", len(text), MaxRecordBytes)
			}
			r := decodeOne(t, text)
			if !slices.Equal(r.Truncated, tt.truncated) {
				t.Errorf("truncated = %q, want %q", r.Truncated, tt.truncated)
			}
			if !slices.Contains(tt.truncated, "attempts") && !reflect.DeepEqual(r.Attempts, tt.attempts) {
				t.Errorf("the object has the attempts %+v, want all of them", r.Attempts)
			}
			if len(r.Guardrails) != tt.want {
				t.Fatalf("the object has %d decisions, want %d: %+v", len(r.Guardrails), tt.want, r.Guardrails)
			}
			for i, got := range r.Guardrails {
				want := tt.guardrails[i]
				want.Detectors = slices.DeleteFunc(slices.Clone(want.Detectors), func(name string) bool { return len(name) > 100 })
				if n := append(tt.names, make([]int, tt.want)...)[i]; n > 0 {
					want.Detectors = want.Detectors[:n]
				} else {
					want.Detectors = nil
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("decision %d has %d names, want %d: %+v, want %+v", i, len(got.Detectors), len(want.Detectors), got, want)
				}
			}
		})
	}
}

// TestAppendDetectorsExactLimit: an object of MaxRecordBytes has every name, and
// one byte more leaves the last one out and keeps the attempt.
func TestAppendDetectorsExactLimit(t *testing.T) {
	r := Record{
		AIModel: "support-chat", Attempts: []Attempt{priced(t, "a", 1, "USD", "1")},
		Guardrails: []Guardrail{{Policy: "g", Phase: phase.OnChunk, Action: GuardrailBlock, Detectors: []string{"first", "second"}}},
	}
	names := r.Guardrails[0].Detectors
	names[1] += strings.Repeat("d", MaxRecordBytes-len(one(t, r)))
	if text := one(t, r); len(text) != MaxRecordBytes || !reflect.DeepEqual(decodeOne(t, text), r) {
		t.Errorf("an object of %d bytes is cut: %s", len(text), text)
	}
	names[1] += "d"
	want := r
	want.Guardrails = []Guardrail{{Policy: "g", Phase: phase.OnChunk, Action: GuardrailBlock, Detectors: []string{"first"}}}
	want.Truncated = []string{"detectors"}
	if got := decodeOne(t, one(t, r)); !reflect.DeepEqual(got, want) {
		t.Errorf("one byte more gives %+v, want %+v", got, want)
	}
}

// TestAppendLongNames: a name that would crowd out the attempts is cut on a
// whole character, by the size of its JSON text.
func TestAppendLongNames(t *testing.T) {
	for _, tt := range []struct{ name, in, want string }{
		{"a name that just fits", strings.Repeat("s", 128), strings.Repeat("s", 128)},
		{"one byte more", strings.Repeat("s", 129), strings.Repeat("s", 128)},
		{"characters of three bytes", strings.Repeat("\u4e16", 43), strings.Repeat("\u4e16", 42)},
		{"characters that JSON escapes with two bytes", strings.Repeat(`"`, 65), strings.Repeat(`"`, 64)},
		{"characters that JSON escapes with six bytes", strings.Repeat("\x01", 22), strings.Repeat("\x01", 21)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := decodeOne(t, one(t, Record{Step: tt.in, AIModel: tt.in}))
			var truncated []string
			if tt.in != tt.want {
				truncated = []string{"step", "aimodel"}
			}
			if r.Step != tt.want || r.AIModel != tt.want || !slices.Equal(r.Truncated, truncated) {
				t.Errorf("a name of %d bytes = %q and %q, truncated %q", len(tt.in), r.Step, r.AIModel, r.Truncated)
			}
		})
	}
}

// TestAppendRepairs: counts out of range and names that are no text never
// make a record that cannot be read.
func TestAppendRepairs(t *testing.T) {
	r := decodeOne(t, one(t, Record{AIModel: "a\xffb", Attempts: []Attempt{{
		Provider: "p\xc3", Model: "m", Settlement: SettlementReported, Usage: ai.Usage{Input: -1, Output: math.MaxInt64},
	}}}))
	a := r.Attempts[0]
	if r.AIModel != "a\ufffdb" || a.Provider != "p\ufffd" || a.Usage != (ai.Usage{Output: jsonval.MaxSafeInteger}) {
		t.Errorf("the repaired record is %+v", r)
	}
	// So does a sum that passes the range.
	most := Attempt{Provider: strings.Repeat("p", 2000), Model: "m", Settlement: SettlementReported, Usage: ai.Usage{Input: jsonval.MaxSafeInteger}}
	r = decodeOne(t, one(t, Record{Attempts: []Attempt{most, most, most}}))
	if a := r.Attempts[0]; a.Summed != 3 || a.Usage.Input != jsonval.MaxSafeInteger {
		t.Errorf("the sum of three full counts is %+v", a)
	}
}
