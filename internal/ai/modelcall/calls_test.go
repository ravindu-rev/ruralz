// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall_test

import (
	"context"
	"errors"
	"math"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/estimate"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/problem"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// ptr returns a pointer to v.
func ptr[T any](v T) *T { return &v }

// cost reads a cost that a test writes as text.
func cost(t *testing.T, s string) price.Cost {
	t.Helper()
	c, err := price.ParseCost(s)
	if err != nil {
		t.Fatalf("ParseCost(%q): %v", s, err)
	}
	return c
}

// two returns a model with a cheap candidate and a dear one, both in USD at 1 and
// 2, and at 10 and 20 for each million tokens.
func two(t *testing.T, limits *v1alpha1.AIModelLimits) *modelcall.Model {
	t.Helper()
	return modelcalltest.Model(t, "chat", v1alpha1.AIModelSpec{
		Candidates: []v1alpha1.AIModelCandidate{
			{Name: "cheap", Provider: "a", Model: "small"},
			{Name: "dear", Provider: "b", Model: "large"},
		},
		Limits: limits,
	}, []*modelcall.Provider{
		modelcalltest.Provider(t, "a", modelcalltest.Priced(v1alpha1.AIDialectOpenAI, "small", "USD", "1", "2")),
		modelcalltest.Provider(t, "b", modelcalltest.Priced(v1alpha1.AIDialectAnthropic, "large", "USD", "10", "20")),
	})
}

// chat is a request of the façade for the model chat.
const chat = `{"model":"chat","messages":[{"role":"user","content":"hello"}]}`

func TestModelReadsItsSpec(t *testing.T) {
	providers := []*modelcall.Provider{
		modelcalltest.Provider(t, "a", modelcalltest.Priced(v1alpha1.AIDialectOpenAI, "small", "USD", "1", "2")),
		modelcalltest.Provider(t, "b", v1alpha1.AIProviderSpec{
			Dialect: v1alpha1.AIDialectAnthropic, TokenEstimate: &v1alpha1.TokenEstimate{Ratio: ptr(v1alpha1.Decimal("1.3"))},
		}),
	}
	when := new(program)
	m := modelcalltest.Model(t, "chat", v1alpha1.AIModelSpec{Candidates: []v1alpha1.AIModelCandidate{
		{Name: "first", Provider: "a", Model: "small"},
		{Name: "second", Provider: "b", Model: "large", Weight: ptr(int32(0))},
		{Name: "third", Provider: "a", Model: "other", Weight: ptr(int32(5))},
	}}, providers, nil, when)
	if m.Name != "chat" || len(m.Candidates) != 3 {
		t.Fatalf("NewModel = %+v", m)
	}
	first, second, third := m.Candidates[0], m.Candidates[1], m.Candidates[2]
	for _, c := range []struct {
		name      string
		got, want any
	}{
		{"a weight that is not set counts as 1", first.Weight, int32(1)},
		{"a weight of 0 stays 0", second.Weight, int32(0)},
		{"a weight", third.Weight, int32(5)},
		{"no condition", first.When, expr.Program(nil)},
		{"a condition", second.When, expr.Program(when)},
		{"no condition behind the last one", third.When, expr.Program(nil)},
		{"the place in the list", third.Index, 2},
		{"the provider", second.Provider, providers[1]},
		{"the currency of its prices", first.Currency(), "USD"},
		{"a provider without prices", second.Currency(), ""},
		{"a model without a price", third.Currency(), ""},
		{"the largest ratio", m.Ratio, estimate.Ratio(1_300_000_000)},
		{"no limit of the input", m.MaxInputTokens(), int64(0)},
		{"no limit of the output", m.MaxOutputTokens(), (*int64)(nil)},
		{"no fallback after a refusal", m.ContentPolicyFallback(), false},
		{"no captured content", m.CaptureContent(), false},
	} {
		if !reflect.DeepEqual(c.got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, c.got, c.want)
		}
	}
}

func TestModelNamesAProviderThatIsMissing(t *testing.T) {
	_, err := modelcall.NewModel("chat", &v1alpha1.AIModelSpec{Candidates: []v1alpha1.AIModelCandidate{{Name: "x", Provider: "gone"}}}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "gone") {
		t.Errorf("NewModel = %v, want an error that names the AIProvider", err)
	}
}

func TestModelLimitsAttempts(t *testing.T) {
	for _, c := range []struct {
		name     string
		limits   *v1alpha1.AIModelLimits
		budgeted bool
		want     int
	}{
		{"nothing set", nil, false, 0},
		{"nothing set, beside a Token Budget", nil, true, 2},
		{"other limits set, beside a Token Budget", &v1alpha1.AIModelLimits{MaxOutputTokens: ptr(int64(5))}, true, 2},
		{"set", &v1alpha1.AIModelLimits{MaxAttempts: ptr(int32(3))}, false, 3},
		{"set, beside a Token Budget", &v1alpha1.AIModelLimits{MaxAttempts: ptr(int32(1))}, true, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := two(t, c.limits)
			if got := m.MaxAttempts(c.budgeted); got != c.want {
				t.Errorf("MaxAttempts(%v) = %d, want %d", c.budgeted, got, c.want)
			}
			x := modelcalltest.New(t, modelcalltest.Request{
				Body: chat, Models: []*modelcall.Model{m}, Options: modelcall.Options{Budgeted: c.budgeted},
			})
			made := 0
			for ; made < 10 && x.Call.Another(); made++ {
				modelcalltest.Attempted(x.Call, m.Candidates[0], modelcall.End{Settlement: usage.SettlementFailed})
			}
			if c.want == 0 && made != 10 || c.want != 0 && made != c.want {
				t.Errorf("Another allowed %d attempts, want %d", made, c.want)
			}
		})
	}
}

// TestReservation checks R of a whole request: in tokens, and in a currency at the
// dearest candidate that the request may use.
func TestReservation(t *testing.T) {
	m := two(t, &v1alpha1.AIModelLimits{MaxOutputTokens: ptr(int64(1000))})
	other := modelcalltest.Model(t, "other", v1alpha1.AIModelSpec{Candidates: []v1alpha1.AIModelCandidate{{Name: "eur", Provider: "c", Model: "m"}}},
		[]*modelcall.Provider{modelcalltest.Provider(t, "c", modelcalltest.Priced(v1alpha1.AIDialectOpenAI, "m", "EUR", "1", "1"))})
	unpriced := modelcalltest.Model(t, "unpriced", v1alpha1.AIModelSpec{Candidates: []v1alpha1.AIModelCandidate{{Name: "u", Provider: "c", Model: "m"}}},
		[]*modelcall.Provider{modelcalltest.Provider(t, "c", modelcalltest.Priced(v1alpha1.AIDialectOpenAI, "another", "USD", "1", "1"))})
	for _, c := range []struct {
		name   string
		steps  map[string]modelcall.Share
		order  []string
		tokens int64
		usd    string
	}{
		{"one call, at the dearest candidate", map[string]modelcall.Share{"a": {Input: 3000, Output: 1000, Candidates: m.Candidates}}, []string{"a"}, 4000, "0.05"},
		{"one call that may use the cheap candidate alone", map[string]modelcall.Share{"a": {Input: 3000, Output: 1000, Candidates: m.Candidates[:1]}}, []string{"a"}, 4000, "0.005"},
		{"the steps of an aggregate", map[string]modelcall.Share{
			"a": {Input: 3000, Output: 1000, Candidates: m.Candidates}, "b": {Input: 1000, Output: 500, Candidates: m.Candidates[:1]},
		}, []string{"a", "b"}, 5500, "0.052"},
		{"a step with a price in another currency", map[string]modelcall.Share{
			"a": {Input: 3000, Output: 1000, Candidates: m.Candidates}, "b": {Input: 1, Output: 1, Candidates: other.Candidates},
		}, []string{"a", "b"}, 4002, ""},
		{"a candidate without a price", map[string]modelcall.Share{"a": {Input: 1, Output: 1, Candidates: unpriced.Candidates}}, []string{"a"}, 2, ""},
		{"nothing to reserve", map[string]modelcall.Share{"a": {Candidates: m.Candidates}}, []string{"a"}, 0, "0"},
		{"as much as a budget holds", map[string]modelcall.Share{
			"a": {Input: jsonval.MaxSafeInteger, Output: 1, Candidates: m.Candidates[:0]}, "b": {Input: math.MaxInt64 / 4, Candidates: m.Candidates[:0]},
		}, []string{"a", "b"}, jsonval.MaxSafeInteger, "0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			calls := modelcalltest.Aggregate(c.steps, c.order...)
			if got := calls.Tokens(); got != c.tokens {
				t.Errorf("Tokens() = %d, want %d", got, c.tokens)
			}
			got, ok := calls.Cost("USD")
			if ok != (c.usd != "") || ok && got.Cmp(cost(t, c.usd)) != 0 {
				t.Errorf("Cost(USD) = %v, %v, want %q", got, ok, c.usd)
			}
		})
	}
}

// TestShareOfAStep checks what a step reserves for an Upstream with several
// models: the largest cap of the output, and any candidate, and of the input the largest
// limit where nobody knows its size.
func TestShareOfAStep(t *testing.T) {
	small := two(t, &v1alpha1.AIModelLimits{MaxInputTokens: ptr(int64(9000)), MaxOutputTokens: ptr(int64(100))})
	large := two(t, &v1alpha1.AIModelLimits{MaxInputTokens: ptr(int64(5000)), MaxOutputTokens: ptr(int64(700))})
	u := &modelcall.Upstream{Name: "llm", Models: []*modelcall.Model{large, small}}
	s := u.Share(50)
	if s.Input != 50 || s.Output != 700 || len(s.Candidates) != 4 {
		t.Errorf("Share(50) = %+v, want E 50, C 700 and 4 candidates", s)
	}
	if u.Ratio() != estimate.One {
		t.Errorf("Ratio() = %d, want %d", u.Ratio(), estimate.One)
	}
	if u.MaxInputTokens() != 9000 {
		t.Errorf("MaxInputTokens() = %d, want 9000", u.MaxInputTokens())
	}
	u.Models = []*modelcall.Model{two(t, nil)}
	if u.MaxInputTokens() != 0 {
		t.Errorf("MaxInputTokens() = %d without a limit, want 0", u.MaxInputTokens())
	}
}

// TestDraftsOfAnUpstream checks which operations a step may ask an Upstream for in a body:
// those of the façade, whatever its models speak, or of each API that the models behind a
// native surface have, once, and at a path that is known only those that it is of.
func TestDraftsOfAnUpstream(t *testing.T) {
	const openai, mistral, ollama = v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectMistral, v1alpha1.AIDialectOllama
	of := func(dialects ...v1alpha1.AIDialect) (out []*modelcall.Model) {
		for _, d := range dialects {
			p := modelcalltest.Provider(t, "acme", v1alpha1.AIProviderSpec{Dialect: d})
			spec := v1alpha1.AIModelSpec{Candidates: []v1alpha1.AIModelCandidate{{Name: "acme", Provider: "acme", Model: "m"}}}
			out = append(out, modelcalltest.Model(t, "chat", spec, []*modelcall.Provider{p}))
		}
		return out
	}
	facade := &modelcall.Upstream{Surface: v1alpha1.AISurfaceOpenAI, Dialect: openai, Models: of(ollama)}
	native := &modelcall.Upstream{Surface: v1alpha1.AISurfaceNative, Dialect: mistral, Models: of(mistral, openai, mistral)}
	for _, c := range []struct {
		name string
		up   *modelcall.Upstream
		path string
		want []dialect.Draft
	}{
		{"the façade", facade, "", dialect.Drafts(openai, true, "")},
		{"a path of the façade", facade, "/v1/embeddings", dialect.Drafts(openai, true, "/v1/embeddings")},
		{"the façade, Responses", facade, "/v1/responses", dialect.Drafts(openai, true, "/v1/responses")},
		{"a path that it does not serve", facade, "/api/chat", nil},
		{"models of two APIs", native, "", slices.Concat(dialect.Drafts(mistral, false, ""), dialect.Drafts(openai, false, ""))},
		{"a path of both", native, "/v1/chat/completions", slices.Concat(dialect.Drafts(mistral, false, "/v1/chat/completions"), dialect.Drafts(openai, false, "/v1/chat/completions"))},
		{"a path of one", native, "/v1/responses", dialect.Drafts(openai, false, "/v1/responses")},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := c.up.Drafts(c.path); !slices.Equal(got, c.want) || c.path == "" && len(got) < 2 {
				t.Errorf("Drafts(%q) = %+v, want %+v", c.path, got, c.want)
			}
		})
	}
}

// TestCharge checks what a request is charged for each way in which an attempt
// ends, against the share of its own call.
func TestCharge(t *testing.T) {
	m := two(t, nil)
	cheap, dear := m.Candidates[0], m.Candidates[1]
	share := modelcall.Share{Input: 3000, Output: 1000, Candidates: m.Candidates} // 0.05 USD
	used := ai.Usage{Input: 1000, Output: 500}                                    // 0.002 USD at the cheap one
	type attempt struct {
		to  *modelcall.Candidate
		end modelcall.End
	}
	eur := modelcalltest.Model(t, "eur", v1alpha1.AIModelSpec{Candidates: []v1alpha1.AIModelCandidate{{Name: "eur", Provider: "c", Model: "m"}, {Name: "free", Provider: "c", Model: "none"}}},
		[]*modelcall.Provider{modelcalltest.Provider(t, "c", modelcalltest.Priced(v1alpha1.AIDialectOpenAI, "m", "EUR", "1", "1"))}).Candidates
	for _, c := range []struct {
		name     string
		attempts []attempt
		hit      *modelcall.Hit
		tokens   int64
		usd      string
	}{
		{"no attempt", nil, nil, 0, "0"},
		{"usage reported", []attempt{{cheap, modelcall.End{Settlement: usage.SettlementReported, Usage: used}}}, nil, 1500, "0.002"},
		{"an error status, or never sent", []attempt{{cheap, modelcall.End{Settlement: usage.SettlementFailed}}}, nil, 0, "0"},
		{"usage lost: all that was reserved", []attempt{{cheap, modelcall.End{Settlement: usage.SettlementDisconnect}}}, nil, 4000, "0.05"},
		{"usage lost, with a partial one that is less", []attempt{{cheap, modelcall.End{Settlement: usage.SettlementInterrupted, Usage: used}}}, nil, 4000, "0.05"},
		{"usage lost, with a partial one that is more", []attempt{{dear, modelcall.End{Settlement: usage.SettlementInterrupted, Usage: ai.Usage{Input: 9000, Output: 1000}}}}, nil, 10000, "0.11"},
		{"no usage in a whole answer", []attempt{{cheap, modelcall.End{Settlement: usage.SettlementNoneReported}}}, nil, 4000, "0.05"},
		{"an answer that is too large", []attempt{{cheap, modelcall.End{Settlement: usage.SettlementOversized}}}, nil, 4000, "0.05"},
		{"canceled by Provider Fallback, then served", []attempt{
			{dear, modelcall.End{Settlement: usage.SettlementAbandoned}}, {cheap, modelcall.End{Settlement: usage.SettlementReported, Usage: used}},
		}, nil, 5500, "0.052"},
		{"failed, then served", []attempt{
			{dear, modelcall.End{Settlement: usage.SettlementFailed}}, {cheap, modelcall.End{Settlement: usage.SettlementReported, Usage: used}},
		}, nil, 1500, "0.002"},
		{"a price in another currency", []attempt{{eur[0], modelcall.End{Settlement: usage.SettlementReported, Usage: used}}}, nil, 1500, "0.05"},
		{"no price", []attempt{{eur[1], modelcall.End{Settlement: usage.SettlementReported, Usage: used}}}, nil, 1500, "0.05"},
		{"no price, and nothing used", []attempt{{eur[1], modelcall.End{Settlement: usage.SettlementReported}}}, nil, 0, "0"},
		{"a hit is free", nil, &modelcall.Hit{Usage: used, Currency: "USD", Cost: cost(t, "0.3")}, 0, "0"},
		{"a hit under chargeHits", nil, &modelcall.Hit{Usage: used, Currency: "USD", Cost: cost(t, "0.3"), Charge: true}, 1500, "0.3"},
	} {
		t.Run(c.name, func(t *testing.T) {
			calls := modelcalltest.Aggregate(map[string]modelcall.Share{"a": share, "b": {Input: 1_000_000, Candidates: m.Candidates}}, "a", "b")
			call := calls.Step("a")
			for _, a := range c.attempts {
				modelcalltest.Attempted(call, a.to, a.end)
			}
			if c.hit != nil {
				call.Cached(usage.CacheHit, c.hit)
			}
			if got := calls.Charge(); got != c.tokens {
				t.Errorf("Charge() = %d, want %d", got, c.tokens)
			}
			if got := calls.ChargeCost("USD"); got.Cmp(cost(t, c.usd)) != 0 {
				t.Errorf("ChargeCost(USD) = %v, want %s", got, c.usd)
			}
		})
	}
}

// TestChargeOfAnAttemptNobodyEnded: what the Forwarder forgot may have cost all
// that was reserved.
func TestChargeOfAnAttemptNobodyEnded(t *testing.T) {
	m := two(t, nil)
	calls := modelcalltest.Aggregate(map[string]modelcall.Share{"a": {Input: 10, Output: 5, Candidates: m.Candidates}}, "a")
	calls.Step("a").Begin(m.Candidates[0], time.Unix(1, 0))
	if got := calls.Charge(); got != 15 {
		t.Errorf("Charge() = %d, want the 15 that were reserved", got)
	}
}

// TestAttemptEndsOnce: the first end counts, and it prices the usage.
func TestAttemptEndsOnce(t *testing.T) {
	m := two(t, nil)
	x := modelcalltest.New(t, modelcalltest.Request{Body: chat, Models: []*modelcall.Model{m}})
	a := x.Call.Begin(m.Candidates[1], time.Unix(10, 0))
	end := modelcall.End{
		Settlement: usage.SettlementReported, Usage: ai.Usage{Input: 100, Output: 10}, Stop: dialect.StopLength, Reason: "length",
	}
	a.End(time.Unix(12, 0), end)
	a.End(time.Unix(20, 0), modelcall.End{Settlement: usage.SettlementDisconnect})
	if a.Number != 1 || !a.Started.Equal(time.Unix(10, 0)) || !a.Ended.Equal(time.Unix(12, 0)) || a.Settlement != usage.SettlementReported ||
		a.Stop != dialect.StopLength || a.Reason != "length" {
		t.Errorf("the attempt is %+v", a)
	}
	want := usage.Attempt{
		Candidate: "dear", Provider: "b", Model: "large", Settlement: usage.SettlementReported, Usage: end.Usage,
		Currency: "USD", PricingVersion: "2026-01-01", Cost: cost(t, "0.0012"),
	}
	if got := a.Record(); got.Cost.Cmp(want.Cost) != 0 {
		t.Errorf("Record().Cost = %v, want %v", got.Cost, want.Cost)
	} else if got.Cost = want.Cost; !reflect.DeepEqual(got, want) {
		t.Errorf("Record() = %+v, want %+v", got, want)
	}
	if b := x.Call.Begin(m.Candidates[0], time.Unix(13, 0)); b.Number != 2 || len(x.Call.Attempts()) != 2 {
		t.Errorf("the second attempt has the number %d of %d", b.Number, len(x.Call.Attempts()))
	}
}

// TestErrorClassOfARecord: the record of an attempt that failed has the class of its
// failure, which the metrics count it by. One whose client left before it was sent has no
// failure, and one that failed behind the request has reached the provider, so it settles
// otherwise.
func TestErrorClassOfARecord(t *testing.T) {
	m := two(t, nil)
	x := modelcalltest.New(t, modelcalltest.Request{Body: chat, Models: []*modelcall.Model{m}})
	for _, tt := range []struct {
		name       string
		settlement usage.Settlement
		failure    *modelcall.Failure
		want       string
	}{
		{"a refused credential", usage.SettlementFailed, &modelcall.Failure{Class: dialect.FailureCredential}, "credential"},
		{"an invalid request", usage.SettlementFailed, &modelcall.Failure{Class: dialect.FailureInvalid}, "invalid_request"},
		{"a client that left first", usage.SettlementFailed, nil, ""},
		{"a stream that broke off", usage.SettlementInterrupted, &modelcall.Failure{Class: dialect.FailurePreContent}, ""},
	} {
		if got := modelcalltest.Attempted(x.Call, m.Candidates[0], modelcall.End{Settlement: tt.settlement, Failure: tt.failure}).Record(); got.ErrorClass != tt.want {
			t.Errorf("%s: Record().ErrorClass = %q, want %q", tt.name, got.ErrorClass, tt.want)
		}
	}
}

// TestFailureOf keeps what a routing asks of a failure: its class, and how long the
// provider wants to be left alone.
func TestFailureOf(t *testing.T) {
	now := time.Unix(100, 0)
	format := dialect.Format{Dialect: v1alpha1.AIDialectOpenAI, API: dialect.APIChat, Operation: dialect.OpGenerate}
	f := modelcall.FailureOf(format.Classify(http.StatusTooManyRequests, http.Header{"Retry-After": {"7"}}, []byte(`{"error":{"code":"rate_limit_exceeded"}}`)), now)
	want := modelcall.Failure{Class: dialect.FailureRateLimit, Status: 429, Code: "rate_limit_exceeded", Cooldown: 7 * time.Second, Stated: true}
	if *f != want || !f.RateLimited() {
		t.Errorf("FailureOf = %+v, want %+v", *f, want)
	}
	f = modelcall.FailureOf(format.Classify(http.StatusBadGateway, nil, nil), now)
	if f.Class != dialect.FailureServer || f.Stated || f.RateLimited() {
		t.Errorf("FailureOf a 502 = %+v, want a server error without a cooldown", *f)
	}
	if (*modelcall.Failure)(nil).RateLimited() {
		t.Error("an attempt without a failure is no rate limit")
	}
}

// TestRecords: a call of a request that named no model leaves no record, and one
// beside the attempts leaves its own.
func TestRecords(t *testing.T) {
	m := two(t, nil)
	accounts := &modelcalltest.Accounts{Usage: ai.Usage{Input: 3}}
	x := modelcalltest.New(t, modelcalltest.Request{Body: chat, Models: []*modelcall.Model{m}, Options: modelcall.Options{Accounts: accounts}})
	if _, err := x.Calls.Moderate(t.Context(), x, modelcall.Moderation{Provider: "mod", Model: "omni", Texts: slices.Values([][]byte{[]byte("a"), []byte("b")})}); err != nil {
		t.Fatalf("Moderate: %v", err)
	}
	if _, err := x.Calls.Embed(t.Context(), x, modelcall.Embedding{Provider: "emb", Model: "e", Texts: []string{"c"}}); err != nil {
		t.Fatalf("Embed: %v", err)
	}
	decision := usage.Guardrail{Policy: "g", Phase: phase.OnRequestBody, Action: usage.GuardrailFlag}
	x.Call.Decide(decision)
	x.Call.Cached(usage.CacheMiss, nil)
	modelcalltest.Attempted(x.Call, m.Candidates[0], modelcall.End{Settlement: usage.SettlementFailed})
	want := []usage.Record{
		{AIModel: "chat", Cache: usage.CacheMiss, Guardrails: []usage.Guardrail{decision}, Attempts: []usage.Attempt{{
			Candidate: "cheap", Provider: "a", Model: "small", Settlement: usage.SettlementFailed, Currency: "USD", PricingVersion: "2026-01-01",
		}}},
		{Attempts: []usage.Attempt{{Provider: "mod", Model: "omni", Settlement: usage.SettlementReported, Usage: ai.Usage{Input: 3}}}},
		{Attempts: []usage.Attempt{{Provider: "emb", Model: "e", Settlement: usage.SettlementReported, Usage: ai.Usage{Input: 3}}}},
	}
	if got := x.Calls.Records(); string(usage.Append(nil, got)) != string(usage.Append(nil, want)) {
		t.Errorf("Records() = %s, want %s", usage.Append(nil, got), usage.Append(nil, want))
	}
	if !slices.Equal(accounts.Moderated[0], []string{"a", "b"}) || !slices.Equal(accounts.Embeddings[0].Texts, []string{"c"}) {
		t.Errorf("the accounts were asked about %q and %+v", accounts.Moderated, accounts.Embeddings)
	}

	unnamed := modelcall.New(modelcall.Options{})
	unnamed.Add("", &modelcall.Upstream{})
	if got := unnamed.Records(); len(got) != 0 {
		t.Errorf("Records() of a request that was refused = %+v, want none", got)
	}
}

// TestDecide: a second decision with the Policy, the Phase and the action of one that is
// there gives that one its detectors, and any other stands behind it.
func TestDecide(t *testing.T) {
	x := modelcalltest.New(t, modelcalltest.Request{Body: chat})
	first := usage.Guardrail{Policy: "g", Phase: phase.OnChunk, Action: usage.GuardrailRedact, Detectors: []string{"b"}}
	with := func(change func(*usage.Guardrail)) usage.Guardrail {
		g := first
		change(&g)
		return g
	}
	policy := with(func(g *usage.Guardrail) { g.Policy = "h" })
	other := with(func(g *usage.Guardrail) { g.Phase = phase.OnResponse })
	action := with(func(g *usage.Guardrail) { g.Action = usage.GuardrailFlag })
	more := with(func(g *usage.Guardrail) { g.Detectors = []string{"a", "b"} })
	for _, g := range []usage.Guardrail{first, policy, other, action, more} {
		x.Call.Decide(g)
	}
	if got, want := x.Call.Guardrails(), []usage.Guardrail{more, policy, other, action}; !reflect.DeepEqual(got, want) {
		t.Errorf("Guardrails() = %+v, want %+v", got, want)
	}
}

// TestRecordOfAFailedCallBesideTheAttempts: one that failed leaves its record too,
// and one that nobody makes is an error of the Policy's own.
func TestRecordOfAFailedCallBesideTheAttempts(t *testing.T) {
	gone := errors.New("gone")
	x := modelcalltest.New(t, modelcalltest.Request{Body: chat, Options: modelcall.Options{Accounts: &modelcalltest.Accounts{Err: gone, Flagged: true}}})
	if flagged, err := x.Calls.Moderate(t.Context(), x, modelcall.Moderation{Provider: "mod", Texts: slices.Values([][]byte{})}); flagged || !errors.Is(err, gone) {
		t.Errorf("Moderate = %v, %v, want false and the error", flagged, err)
	}
	if r := x.Calls.Records(); len(r) != 2 || r[1].Attempts[0].Settlement != usage.SettlementInterrupted {
		t.Errorf("Records() = %+v, want one of the moderation", r)
	}
	none := modelcalltest.New(t, modelcalltest.Request{Body: chat})
	if _, err := none.Calls.Embed(t.Context(), none, modelcall.Embedding{}); err == nil || !strings.HasPrefix(err.Error(), "RZ-AI-014") {
		t.Errorf("Embed without accounts = %v, want RZ-AI-014", err)
	}
	if _, err := none.Calls.Moderate(t.Context(), none, modelcall.Moderation{}); err == nil || !strings.HasPrefix(err.Error(), "RZ-AI-014") {
		t.Errorf("Moderate without accounts = %v, want RZ-AI-014", err)
	}
}

// unsent is an Accounts whose calls end before anything is sent.
type unsent struct{ err error }

// Moderate implements modelcall.Accounts.
func (a unsent) Moderate(context.Context, filter.Exchange, modelcall.Moderation) (bool, *usage.Attempt, error) {
	return false, nil, a.err
}

// Embed implements modelcall.Accounts.
func (a unsent) Embed(context.Context, filter.Exchange, modelcall.Embedding) ([][]float32, *usage.Attempt, error) {
	return nil, nil, a.err
}

// TestSettled: whoever makes a call beside the attempts gets the attempt that the
// record has, once for each call that was sent, whether or not it was answered.
func TestSettled(t *testing.T) {
	gone := errors.New("gone")
	for _, c := range []struct {
		name     string
		accounts modelcall.Accounts
		want     []usage.Settlement
	}{
		{"answered", &modelcalltest.Accounts{Usage: ai.Usage{Input: 3}}, []usage.Settlement{usage.SettlementReported, usage.SettlementReported}},
		{"without an answer", &modelcalltest.Accounts{Err: gone}, []usage.Settlement{usage.SettlementInterrupted, usage.SettlementInterrupted}},
		{"not sent", unsent{gone}, nil},
	} {
		x := modelcalltest.New(t, modelcalltest.Request{Body: chat, Options: modelcall.Options{Accounts: c.accounts}})
		var got []usage.Attempt
		settled := func(a *usage.Attempt) { got = append(got, *a) }
		_, moderated := x.Calls.Moderate(t.Context(), x, modelcall.Moderation{Provider: "mod", Model: "omni", Texts: slices.Values([][]byte{[]byte("a")}), Settled: settled})
		_, embedded := x.Calls.Embed(t.Context(), x, modelcall.Embedding{Provider: "emb", Model: "e", Texts: []string{"c"}, Settled: settled})
		if fails := c.name != "answered"; (moderated != nil) != fails || (embedded != nil) != fails {
			t.Errorf("%s: the errors are %v and %v", c.name, moderated, embedded)
		}
		records := x.Calls.Records()[1:]
		if len(got) != len(c.want) || len(records) != len(c.want) {
			t.Errorf("%s: %+v were settled and %+v recorded, want %d of each", c.name, got, records, len(c.want))
			continue
		}
		for i, want := range c.want {
			if !reflect.DeepEqual(got[i], records[i].Attempts[0]) || got[i].Settlement != want || got[i].Provider != []string{"mod", "emb"}[i] {
				t.Errorf("%s: the attempt %d is %+v and its record %+v, want the same with %s", c.name, i, got[i], records[i], want)
			}
		}
	}
}

// TestCurrencies keeps each currency of a reservation once.
func TestCurrencies(t *testing.T) {
	calls := modelcall.New(modelcall.Options{})
	for _, c := range []string{"USD", "EUR", "USD"} {
		calls.Reserved(c)
	}
	if got := calls.Currencies(); !slices.Equal(got, []string{"USD", "EUR"}) {
		t.Errorf("Currencies() = %q", got)
	}
}

// TestOf finds the calls of a request, and one call only where a request has one.
func TestOf(t *testing.T) {
	x := modelcalltest.New(t, modelcalltest.Request{Body: strings.Replace(chat, "{", `{"stream":true,`, 1)})
	if modelcall.Of(x) != x.Calls || x.Calls.One() != x.Call || !x.Calls.Streamed() || !x.Call.Streamed() || x.Calls.Budgeted() {
		t.Error("Of does not find the call of an ai Upstream that asks for a stream")
	}
	for _, protocol := range []any{nil, "graphql", 5} {
		if got := modelcall.Of(&filtertest.Exchange{ProtocolV: protocol}); got != nil || got.One() != nil {
			t.Errorf("Of a request with the protocol value %v = %v, want nil", protocol, got)
		}
	}
	steps := modelcalltest.Aggregate(map[string]modelcall.Share{"a": {Input: 1}, "b": {Input: 2}}, "a", "b")
	if steps.One() != nil || steps.Streamed() || len(steps.All()) != 2 || steps.Step("b").Share().Input != 2 || steps.Step("c") != nil || !steps.Budgeted() {
		t.Error("the steps of a composition are taken for a call of the Route")
	}
	if s := steps.Step("a"); s.Model() != nil || s.Vars() != nil || s.Step() != "a" || s.Upstream().Name != "a" || s.Endpoint() != (dialect.Endpoint{}) {
		t.Error("a step that has not run has a request")
	}
}

// TestListsModels: a request asks for nothing but the list of models where that is what
// the client has called, on either surface, and a composition where none of its steps can
// call a model. One that reserves nothing may call one all the same.
func TestListsModels(t *testing.T) {
	asked := func(r modelcalltest.Request) *modelcall.Calls { return modelcalltest.New(t, r).Calls }
	list := func(d v1alpha1.AIDialect, path string) *modelcall.Calls {
		return asked(modelcalltest.Request{Method: http.MethodGet, Dialect: d, Path: path})
	}
	steps := func(shares ...modelcall.Share) *modelcall.Calls {
		of, order := map[string]modelcall.Share{}, make([]string, len(shares))
		for i, s := range shares {
			order[i] = strconv.Itoa(i)
			of[order[i]] = s
		}
		return modelcalltest.Aggregate(of, order...)
	}
	able := modelcall.Share{Candidates: two(t, nil).Candidates}
	undecoded := modelcall.New(modelcall.Options{})
	undecoded.Add("", &modelcall.Upstream{Name: "llm"})
	for _, c := range []struct {
		name  string
		calls *modelcall.Calls
		want  bool
	}{
		{"the list of the façade", list("", "/v1/models"), true},
		{"the list of openai", list(v1alpha1.AIDialectOpenAI, "/v1/models"), true},
		{"the list of anthropic", list(v1alpha1.AIDialectAnthropic, "/v1/models"), true},
		{"the list of gemini", list(v1alpha1.AIDialectGemini, "/v1beta/models"), true},
		{"the list of mistral", list(v1alpha1.AIDialectMistral, "/v1/models"), true},
		{"the list of ollama", list(v1alpha1.AIDialectOllama, "/api/tags"), true},
		{"a completion", asked(modelcalltest.Request{Body: chat, Input: 7}), false},
		{"a completion that reserves nothing", asked(modelcalltest.Request{Body: chat, Output: ptr(int64(0))}), false},
		{"embeddings", asked(modelcalltest.Request{Path: "/v1/embeddings", Body: `{"model":"chat","input":"hello"}`}), false},
		{"steps that can call no model", steps(modelcall.Share{}, modelcall.Share{}), true},
		{"steps of which one can, and reserves nothing", steps(modelcall.Share{}, able), false},
		{"a request that is not decoded yet", undecoded, false},
		{"no call", modelcall.New(modelcall.Options{}), false},
		{"no request of an AI Route", nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := c.calls.ListsModels(); got != c.want {
				t.Errorf("ListsModels() = %t, want %t", got, c.want)
			}
		})
	}
}

// TestStepKeepsItsShare: the request of a step does not change what was reserved
// for it, and its candidates are its own.
func TestStepKeepsItsShare(t *testing.T) {
	m := two(t, nil)
	share := modelcall.Share{Input: 5000, Output: 700, Candidates: m.Candidates}
	calls := modelcalltest.Aggregate(map[string]modelcall.Share{"a": share}, "a")
	x := modelcalltest.New(t, modelcalltest.Request{Body: chat, Models: []*modelcall.Model{m}})
	r, err := x.Call.Request(t.Context(), x)
	if err != nil {
		t.Fatal(err)
	}
	step := calls.Step("a")
	step.Decode(modelcall.Decoded{Request: r.Decoded, Model: m, Candidates: m.Candidates[:1], Input: 10, Estimated: true, Output: ptr(int64(20))})
	if got := step.Share(); got.Input != 5000 || got.Output != 700 || len(got.Candidates) != 2 || calls.Tokens() != 5700 {
		t.Errorf("Share() = %+v, want what was reserved", got)
	}
	tokens, capped := step.Output()
	if input, estimated := step.Input(); input != 10 || !estimated || tokens != 20 || !capped || len(step.Candidates()) != 1 {
		t.Errorf("the step has E %d, C %d and %d candidates, want its own 10, 20 and 1", input, tokens, len(step.Candidates()))
	}
}

// TestVars is what CEL reads as the variable ai.
func TestVars(t *testing.T) {
	x := modelcalltest.New(t, modelcalltest.Request{Body: chat, Input: 7, Output: ptr(int64(9))})
	if got, want := *x.Call.Vars(), (expr.AI{Model: "chat", EstimatedInputTokens: 7, MaxOutputTokens: 9}); got != want {
		t.Errorf("Vars() = %+v, want %+v", got, want)
	}
	bare := modelcalltest.New(t, modelcalltest.Request{Body: chat})
	if got, want := *bare.Call.Vars(), (expr.AI{Model: "chat"}); got != want {
		t.Errorf("Vars() without a cap or an estimate = %+v, want %+v", got, want)
	}
	if _, capped := bare.Call.Output(); capped {
		t.Error("Output() reports a cap that nobody has set")
	}
	list := modelcalltest.New(t, modelcalltest.Request{Method: http.MethodGet, Path: "/v1/models", Models: []*modelcall.Model{two(t, nil)}})
	if got := list.Call.Vars(); got == nil || *got != (expr.AI{}) || list.Call.Endpoint().Operation != dialect.OpModels {
		t.Errorf("Vars() of a request for the model list = %+v, want one that names no model", got)
	}
}

// TestProblem is the body of an error in the shape that the client reads.
func TestProblem(t *testing.T) {
	x := modelcalltest.New(t, modelcalltest.Request{Body: chat})
	p := problem.New("RZ-AI-002", "0123")
	x.Call.Refuse(dialect.Refuse("messages[0].content", "is not allowed here"))
	if _, body := x.Calls.Problem(p); !strings.HasPrefix(string(body), `{"error":{"message":`) || !strings.Contains(string(body), `"param":"messages[0].content"`) {
		t.Errorf("Problem = %s, want an error of OpenAI with the field", body)
	}
	// Another refusal, about no field.
	x.Call.Refuse(estimate.ErrInput)
	if _, body := x.Calls.Problem(p); !strings.Contains(string(body), `"param":null`) {
		t.Errorf("Problem = %s, want one without the field of an earlier refusal", body)
	}
	bedrock := modelcalltest.New(t, modelcalltest.Request{Dialect: v1alpha1.AIDialectBedrock, Body: `{"messages":[{"role":"user","content":[{"text":"a"}]}]}`})
	if extra, body := bedrock.Calls.Problem(p); extra.Get("X-Amzn-Errortype") == "" || !strings.HasPrefix(string(body), `{"message":`) {
		t.Errorf("Problem = %v, %s, want an exception of AWS", extra, body)
	}
	composed := modelcalltest.Aggregate(map[string]modelcall.Share{"a": {}}, "a")
	if extra, body := composed.Problem(p); extra != nil || string(body) != string(problem.Append(nil, p)) {
		t.Errorf("Problem of a composition = %v, %s, want the plain document", extra, body)
	}
}

// TestExhausted is the error of a call that no candidate has answered.
func TestExhausted(t *testing.T) {
	m := two(t, nil)
	limit := modelcall.End{Settlement: usage.SettlementFailed, Failure: &modelcall.Failure{Class: dialect.FailureRateLimit}}
	down := modelcall.End{Settlement: usage.SettlementFailed, Failure: &modelcall.Failure{Class: dialect.FailureServer}}
	for _, c := range []struct {
		name     string
		attempts []modelcall.End
		status   int
		code     string
	}{
		{"no candidate is eligible", nil, http.StatusServiceUnavailable, "RZ-AI-004"},
		{"rate limits alone", []modelcall.End{limit, limit}, http.StatusServiceUnavailable, "RZ-AI-005"},
		{"a rate limit and another failure", []modelcall.End{limit, down}, http.StatusBadGateway, "RZ-AI-005"},
		{"another failure", []modelcall.End{down}, http.StatusBadGateway, "RZ-AI-005"},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := modelcalltest.New(t, modelcalltest.Request{Body: chat, Models: []*modelcall.Model{m}})
			for _, a := range c.attempts {
				modelcalltest.Attempted(x.Call, m.Candidates[0], a)
			}
			err := x.Call.Exhausted()
			r, ok := x.Call.Refuse(err)
			if err.Status != c.status || !ok || r.Status != c.status || r.Code != c.code {
				t.Errorf("Exhausted() = %d %v, answered with %+v, want %d %s", err.Status, err, r, c.status, c.code)
			}
		})
	}
}

// program is a condition that nobody evaluates.
type program struct{ expr.Program }
