// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package usage

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
)

// full is a record with every member.
func full(t testing.TB) Record {
	t.Helper()
	return Record{
		Step: "summary", AIModel: "support-chat", Cache: CacheMiss,
		Attempts: []Attempt{
			{Candidate: "primary", Provider: "anthropic-prod", Model: "claude-sonnet-4-5", Settlement: SettlementFailed},
			{
				Candidate: "backup", Provider: "openai-prod", Model: "gpt-4.1-mini", Settlement: SettlementReported,
				Usage:    ai.Usage{Input: 1, CacheRead: 2, CacheWrite: 3, ExtendedCacheWrite: 4, Output: 6, Reasoning: 5, WebSearches: 7, WebFetches: 8},
				Currency: "USD", PricingVersion: "2026-09-01", Cost: cost(t, "0.0375"), Approximate: true,
			},
		},
		Guardrails: []Guardrail{
			{Policy: "guardrail-support", Phase: phase.OnRequestBody, Action: GuardrailRedact, Detectors: []string{"card-number", "code-names"}},
			{Policy: "guardrail-support", Phase: phase.OnChunk, Action: GuardrailBlock},
		},
	}
}

// TestDecodeReadsWhatAppendWrites: every settlement, cache result, guardrail
// action and Phase comes back as it was written, and so do several records.
func TestDecodeReadsWhatAppendWrites(t *testing.T) {
	records := []Record{full(t)}
	for _, s := range []Settlement{
		SettlementReported, SettlementFailed, SettlementDisconnect, SettlementInterrupted, SettlementNoneReported, SettlementAbandoned, SettlementOversized,
	} {
		records = append(records, Record{Attempts: []Attempt{{Provider: "p", Model: "m", Settlement: s}}})
	}
	for _, c := range []CacheResult{CacheHit, CacheMiss, CacheBypass} {
		records = append(records, Record{AIModel: "support-chat", Cache: c})
	}
	for p := phase.OnRequestHeaders; p < phase.Count; p++ {
		for _, a := range []GuardrailAction{GuardrailBlock, GuardrailRedact, GuardrailFlag, GuardrailSkip} {
			records = append(records, Record{Guardrails: []Guardrail{{Policy: "g", Phase: p, Action: a}}})
		}
	}
	got, err := Decode(Append(nil, records))
	if err != nil {
		t.Fatal(err)
	}
	for i := range records {
		if !reflect.DeepEqual(got[i], records[i]) {
			t.Errorf("record %d comes back as\n%+v\nwant\n%+v", i, got[i], records[i])
		}
	}
	if len(got) != len(records) {
		t.Errorf("%d records come back, want %d", len(got), len(records))
	}
}

// TestDecodeSum: the sum of attempts that did not fit has a number of them
// in place of what names a single one.
func TestDecodeSum(t *testing.T) {
	got, err := Decode([]byte(`[{"aimodel":"m","attempts":[{"summed":5,"usage_missing":2,"input":40,"currency":"USD","cost":"0.5","approximate":true}],"truncated":["attempts"]}]`))
	if err != nil {
		t.Fatal(err)
	}
	want := []Record{{
		AIModel: "m", Truncated: []string{"attempts"},
		Attempts: []Attempt{{Summed: 5, SummedLost: 2, Usage: ai.Usage{Input: 40}, Currency: "USD", Cost: cost(t, "0.5"), Approximate: true}},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the sum is %+v, want %+v", got, want)
	}
	if n := got[0].Attempts[0].LostUsage(); n != 2 {
		t.Errorf("the sum lost %d usages, want 2", n)
	}
}

// TestDecodeDetectors: a guardrail decision is read with the names of its
// detectors and without them.
func TestDecodeDetectors(t *testing.T) {
	for _, tt := range []struct {
		name, members string
		want          []string
	}{
		{"without the member", ``, nil},
		{"an empty list", `,"detectors":[]`, nil},
		{"one name", `,"detectors":["code-names"]`, []string{"code-names"}},
		{"several names", `,"detectors":["card-number","code-names"]`, []string{"card-number", "code-names"}},
	} {
		got, err := Decode([]byte(`[{"guardrails":[{"policy":"g","phase":"onChunk","action":"flag"` + tt.members + `}]}]`))
		want := []Record{{Guardrails: []Guardrail{{Policy: "g", Phase: phase.OnChunk, Action: GuardrailFlag, Detectors: tt.want}}}}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: Decode = %+v, %v, want %+v", tt.name, got, err, want)
		}
	}
}

// TestDecodeUnknownMembers: a newer Node may write members this release does
// not know, at every level.
func TestDecodeUnknownMembers(t *testing.T) {
	got, err := Decode([]byte(`[{"aimodel":"m","region":{"name":"eu"},"attempts":[{"provider":"p","model":"m","settlement":"reported","audio":[1,2]}],` +
		`"guardrails":[{"policy":"g","phase":"onChunk","action":"flag","score":0.5}]}]`))
	if err != nil {
		t.Fatal(err)
	}
	want := []Record{{
		AIModel:    "m",
		Attempts:   []Attempt{{Provider: "p", Model: "m", Settlement: SettlementReported}},
		Guardrails: []Guardrail{{Policy: "g", Phase: phase.OnChunk, Action: GuardrailFlag}},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Decode = %+v, want %+v", got, want)
	}
}

// TestDecodeRefuses: a member that is not what Append writes refuses the
// list, with the place of the member and never its value.
func TestDecodeRefuses(t *testing.T) {
	const (
		noText  = "it is not a non-empty string"
		noCount = "it is not a whole number from 0 to 9007199254740991"
		noValue = "it is no value of this member"
		missing = "it is missing"
		alone   = "it is there without the currency"
		single  = "it names what only a single attempt has"
	)
	attempt := func(members string) string {
		return `[{"attempts":[{"provider":"p","model":"m","settlement":"reported",` + members + `}]}]`
	}
	decision := func(members string) string {
		return `[{"guardrails":[{"policy":"g","phase":"onChunk","action":"flag",` + members + `}]}]`
	}
	for _, tt := range []struct{ name, in, want string }{
		{"no list", `{"aimodel":"hunter2"}`, "ai: it is not a list"},
		{"a null", `null`, "ai: it is not a list"},
		{"no object", `[{},"hunter2"]`, "ai[1]: it is not an object"},
		{"a step that is no text", `[{"step":7}]`, "ai[0].step: " + noText},
		{"an empty model", `[{"aimodel":""}]`, "ai[0].aimodel: " + noText},
		{"a name beyond the limit", `[{"aimodel":"` + strings.Repeat("a", 1025) + `"}]`, "ai[0].aimodel: it is longer than 1024 bytes"},
		{"an unknown cache result", `[{"cache":"hunter2"}]`, "ai[0].cache: " + noValue},
		{"attempts that are no list", `[{"attempts":{}}]`, "ai[0].attempts: it is not a list"},
		{"an attempt that is no object", `[{"attempts":[[]]}]`, "ai[0].attempts[0]: it is not an object"},
		{"an attempt without a provider", `[{"attempts":[{"model":"m","settlement":"reported"}]}]`, "ai[0].attempts[0].provider: " + missing},
		{"an attempt without a model", `[{"attempts":[{"provider":"p","settlement":"reported"}]}]`, "ai[0].attempts[0].model: " + missing},
		{"an attempt without a settlement", `[{"attempts":[{"provider":"p","model":"m"}]}]`, "ai[0].attempts[0].settlement: " + missing},
		{"an unknown settlement", `[{"attempts":[{"provider":"p","model":"m","settlement":"hunter2"}]}]`, "ai[0].attempts[0].settlement: " + noValue},
		{"a candidate that is no text", attempt(`"candidate":null`), "ai[0].attempts[0].candidate: " + noText},
		{"a count that is text", attempt(`"input":"12"`), "ai[0].attempts[0].input: " + noCount},
		{"a count below zero", attempt(`"cache_read":-1`), "ai[0].attempts[0].cache_read: " + noCount},
		{"a count with a fraction", attempt(`"cache_write":1.5`), "ai[0].attempts[0].cache_write: " + noCount},
		{"a count with an exponent", attempt(`"extended_cache_write":1e3`), "ai[0].attempts[0].extended_cache_write: " + noCount},
		{"a count above the range", attempt(`"output":9007199254740992`), "ai[0].attempts[0].output: " + noCount},
		{"a count far above the range", attempt(`"reasoning":99999999999999999999`), "ai[0].attempts[0].reasoning: " + noCount},
		{"searches that are no count", attempt(`"web_search":true`), "ai[0].attempts[0].web_search: " + noCount},
		{"fetches that are no count", attempt(`"web_fetch":[]`), "ai[0].attempts[0].web_fetch: " + noCount},
		{"a currency that is no code", attempt(`"currency":"usd","cost":"1"`), "ai[0].attempts[0].currency: it is not three capital letters"},
		{"a currency that is a formula", attempt(`"currency":"=A1","cost":"1"`), "ai[0].attempts[0].currency: it is not three capital letters"},
		{"a currency of four letters", attempt(`"currency":"USDT","cost":"1"`), "ai[0].attempts[0].currency: it is not three capital letters"},
		{"a currency without a cost", attempt(`"currency":"USD"`), "ai[0].attempts[0].cost: " + missing},
		{"a cost that is a number", attempt(`"currency":"USD","cost":0.5`), "ai[0].attempts[0].cost: " + noText},
		{"a cost with an exponent", attempt(`"currency":"USD","cost":"5e-1"`), "ai[0].attempts[0].cost: it is not a decimal number"},
		{"a cost below zero", attempt(`"currency":"USD","cost":"-0.5"`), "ai[0].attempts[0].cost: it is not a decimal number"},
		{"a cost without a currency", attempt(`"cost":"0.5"`), "ai[0].attempts[0].cost: " + alone},
		{"a version without a currency", attempt(`"pricing_version":"v1"`), "ai[0].attempts[0].pricing_version: " + alone},
		{"an approximate cost without a currency", attempt(`"approximate":true`), "ai[0].attempts[0].approximate: " + alone},
		{"an approximate that is no boolean", attempt(`"currency":"USD","cost":"1","approximate":"yes"`), "ai[0].attempts[0].approximate: it is not true or false"},
		{"a sum that names a provider", `[{"attempts":[{"summed":2,"provider":"p"}]}]`, "ai[0].attempts[0].provider: " + single},
		{"a sum that names a version", `[{"attempts":[{"summed":2,"currency":"USD","pricing_version":"v1","cost":"1"}]}]`, "ai[0].attempts[0].pricing_version: " + single},
		{"a sum that lost more than it has", `[{"attempts":[{"summed":2,"usage_missing":3}]}]`, "ai[0].attempts[0].usage_missing: it is more than the attempts added up"},
		{"a single attempt that counts lost ones", attempt(`"usage_missing":1`), "ai[0].attempts[0].usage_missing: it is more than the attempts added up"},
		{"a guardrail decision without a Policy", `[{"guardrails":[{"phase":"onChunk","action":"flag"}]}]`, "ai[0].guardrails[0].policy: " + missing},
		{"a guardrail decision without a Phase", `[{"guardrails":[{"policy":"g","action":"flag"}]}]`, "ai[0].guardrails[0].phase: " + missing},
		{"an unknown Phase", `[{"guardrails":[{"policy":"g","phase":"hunter2","action":"flag"}]}]`, "ai[0].guardrails[0].phase: " + noValue},
		{"a guardrail decision without an action", `[{"guardrails":[{"policy":"g","phase":"onChunk"}]}]`, "ai[0].guardrails[0].action: " + missing},
		{"an unknown action", `[{"guardrails":[{"policy":"g","phase":"onChunk","action":"hunter2"}]}]`, "ai[0].guardrails[0].action: " + noValue},
		{"detectors that are no list", decision(`"detectors":"hunter2"`), "ai[0].guardrails[0].detectors: it is not a list"},
		{"a detector that is no text", decision(`"detectors":["a",7]`), "ai[0].guardrails[0].detectors[1]: " + noText},
		{"a detector without a name", decision(`"detectors":[""]`), "ai[0].guardrails[0].detectors[0]: " + noText},
		{"a detector with a name beyond the limit", decision(`"detectors":["` + strings.Repeat("a", 1025) + `"]`), "ai[0].guardrails[0].detectors[0]: it is longer than 1024 bytes"},
		{"too many detectors", decision(`"detectors":[` + strings.Repeat(`"a",`, 1024) + `"a"]`), "ai[0].guardrails[0].detectors: it has too many entries"},
		{"a truncated that is no list", `[{"truncated":"attempts"}]`, "ai[0].truncated: it is not a list"},
		{"a truncated that names nothing", `[{"truncated":[""]}]`, "ai[0].truncated[0]: " + noText},
		{"a truncated with a name beyond the limit", `[{"truncated":["` + strings.Repeat("a", 1025) + `"]}]`, "ai[0].truncated[0]: it is longer than 1024 bytes"},
		{"too many records", "[" + strings.Repeat("{},", 1024) + "{}]", "ai: it has too many entries"},
		{"too many attempts", `[{"attempts":[` + strings.Repeat("{},", 1024) + `{}]}]`, "ai[0].attempts: it has too many entries"},
		{"too many guardrail decisions", `[{"guardrails":[` + strings.Repeat("{},", 1024) + `{}]}]`, "ai[0].guardrails: it has too many entries"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Decode([]byte(tt.in))
			if err == nil {
				t.Fatalf("Decode took %s as %+v", tt.in, got)
			}
			if err.Error() != tt.want || got != nil {
				t.Errorf("Decode = %v, %q, want no record and %q", got, err, tt.want)
			}
		})
	}
}

// TestDecodeRefusesText: the list must be one strict JSON text of bounded
// size, and an error never quotes it.
func TestDecodeRefusesText(t *testing.T) {
	for _, tt := range []struct {
		name, in string
		want     error
	}{
		{"nothing", "", jsonval.ErrSyntax},
		{"a text cut short", `[{"aimodel":"hunter2"`, jsonval.ErrSyntax},
		{"text behind the list", `[] hunter2`, jsonval.ErrSyntax},
		{"a member twice", `[{"aimodel":"hunter2","aimodel":"b"}]`, jsonval.ErrDuplicateName},
		{"invalid UTF-8", "[{\"aimodel\":\"hunter2\xff\"}]", jsonval.ErrInvalidUTF8},
		{"a deep nest", strings.Repeat("[", 17) + strings.Repeat("]", 17), jsonval.ErrDepth},
		{"a text beyond the limit", "[" + strings.Repeat(" ", MaxListBytes) + "]", errListSize},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Decode([]byte(tt.in))
			if !errors.Is(err, tt.want) || got != nil {
				t.Fatalf("Decode = %v, %v, want %v", got, err, tt.want)
			}
			if strings.Contains(err.Error(), "hunter2") {
				t.Errorf("the error quotes the text: %v", err)
			}
		})
	}
}

// TestDecodeValue: a list that another encoding held is read by the same
// rules.
func TestDecodeValue(t *testing.T) {
	o := jsonval.NewObject(2)
	o.Set("aimodel", "support-chat")
	a := jsonval.NewObject(4)
	a.Set("provider", "p")
	a.Set("model", "m")
	a.Set("settlement", "abandoned")
	a.Set("output", json.Number("7"))
	o.Set("attempts", []any{a})
	got, err := DecodeValue([]any{o})
	want := []Record{{AIModel: "support-chat", Attempts: []Attempt{{Provider: "p", Model: "m", Settlement: SettlementAbandoned, Usage: ai.Usage{Output: 7}}}}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("DecodeValue = %+v, %v, want %+v", got, err, want)
	}
	a.Set("output", 7.0)
	if _, err := DecodeValue([]any{o}); err == nil {
		t.Error("DecodeValue took a floating-point count")
	}
}

// TestLostUsage: a settlement says what a Token Budget charges and whether
// the usage of the attempt is known.
func TestLostUsage(t *testing.T) {
	for _, tt := range []struct {
		s    Settlement
		want ai.Outcome
		lost int64
	}{
		{SettlementReported, ai.OutcomeReported, 0},
		{SettlementFailed, ai.OutcomeUnserved, 0},
		{SettlementDisconnect, ai.OutcomeUsageLost, 1},
		{SettlementInterrupted, ai.OutcomeUsageLost, 1},
		{SettlementNoneReported, ai.OutcomeUsageLost, 1},
		{SettlementAbandoned, ai.OutcomeUsageLost, 1},
		{SettlementOversized, ai.OutcomeUsageLost, 1},
	} {
		a := Attempt{Settlement: tt.s}
		if got := tt.s.Outcome(); got != tt.want || a.LostUsage() != tt.lost {
			t.Errorf("%s has the outcome %d and lost %d usages, want %d and %d", tt.s, got, a.LostUsage(), tt.want, tt.lost)
		}
	}
}

// kept reports whether got are the first decisions of want, each with names of
// its detectors in their order: all of them, unless missing says that some are
// left out.
func kept(got, want []Guardrail, missing []string) bool {
	if len(got) > len(want) || len(got) < len(want) && !slices.Contains(missing, TruncatedGuardrails) {
		return false
	}
	for i, g := range got {
		names := want[i].Detectors
		if g.Policy != want[i].Policy || g.Phase != want[i].Phase || g.Action != want[i].Action ||
			len(g.Detectors) != len(names) && !slices.Contains(missing, TruncatedDetectors) {
			return false
		}
		for _, name := range g.Detectors {
			at := slices.Index(names, name)
			if at < 0 {
				return false
			}
			names = names[at+1:]
		}
	}
	return true
}

// FuzzDecode: Decode never fails but with an error, and of what it takes the
// usage, the cost and the guardrail decisions that fit are the same once
// written and read again.
func FuzzDecode(f *testing.F) {
	f.Add(Append(nil, []Record{full(f)}))
	f.Add(Append(nil, []Record{{Attempts: []Attempt{priced(f, strings.Repeat("p", 1000), 5, "USD", "0.1"), priced(f, "b", 9, "EUR", "7"), failed("c")}}}))
	f.Add([]byte(`[{"attempts":[{"summed":2,"input":5}],"truncated":["attempts"]}]`))
	f.Add([]byte(`[{"aimodel":"\u0000\ud83d\ude00","cache":"hit"}]`))
	f.Add([]byte(`[{"guardrails":[{"policy":"g","phase":"onChunk","action":"flag","detectors":["a","` + strings.Repeat("b", 900) + `","c"]},{"policy":"h","phase":"onChunk","action":"block","detectors":["` + strings.Repeat("d", 200) + `"]}]}]`))
	f.Fuzz(func(t *testing.T, data []byte) {
		records, err := Decode(data)
		if err != nil {
			return
		}
		again, err := Decode(Append(nil, records))
		if err != nil {
			t.Fatalf("Decode refuses what Append wrote of %q: %v", data, err)
		}
		for i := range records {
			if got, want := totals(again[i].Attempts), totals(records[i].Attempts); !reflect.DeepEqual(got, want) {
				t.Errorf("record %d of %q adds up to %v once written again, want %v", i, data, got, want)
			}
			if got, want := again[i].Guardrails, records[i].Guardrails; !kept(got, want, again[i].Truncated) {
				t.Errorf("record %d of %q has the decisions %+v and %q missing once written again, want %+v", i, data, got, again[i].Truncated, want)
			}
		}
	})
}
