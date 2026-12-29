// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package property

import (
	"fmt"
	"math/big"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Units of a budget.
const (
	tbTokens   = "tokens"
	tbCurrency = "USD"
)

// tbAmounts is one amount in both units: tokens and millionths of a USD.
type tbAmounts struct{ tokens, micros int64 }

// of returns the amount in unit.
func (a tbAmounts) of(unit string) int64 {
	if unit == tbTokens {
		return a.tokens
	}
	return a.micros
}

// tbPrices are the prices of one model in plain fractions, per token: the
// arithmetic that internal/ai/price is held against.
type tbPrices struct {
	in, out, read, write, extended *big.Rat
	above                          int64
	long                           *tbPrices
}

// at returns the prices of an attempt with input tokens of input.
func (p *tbPrices) at(input int64) *tbPrices {
	if p.long != nil && input > p.above {
		return p.long
	}
	return p
}

// dearest is the highest price an input token can have.
func (p *tbPrices) dearest() *big.Rat {
	d := p.in
	for _, q := range []*big.Rat{p.write, p.extended} {
		if q.Cmp(d) > 0 {
			d = q
		}
	}
	return d
}

// cost is what an attempt that used u costs.
func (p *tbPrices) cost(u ai.Usage) *big.Rat {
	q := p.at(u.AllInput())
	return tbSum(tbTimes(u.Input, q.in), tbTimes(u.CacheRead, q.read), tbTimes(u.CacheWrite, q.write),
		tbTimes(u.ExtendedCacheWrite, q.extended), tbTimes(u.Output, q.out))
}

// most is the most that input and output tokens cost by p, whatever becomes of
// the Prompt Cache.
func (p *tbPrices) most(input, output int64) *big.Rat {
	return tbSum(tbTimes(input, p.dearest()), tbTimes(output, p.out))
}

// margin reports whether a prompt of e estimated tokens may be billed by
// longPrompt: raised by 10%, it passes aboveTokens.
func (p *tbPrices) margin(e int64) bool { return p.long != nil && 11*e > 10*p.above }

// reserve is R for e input and c output tokens: within the margin, the dearer of
// what the two sets of prices ask.
func (p *tbPrices) reserve(e, c int64) *big.Rat {
	if !p.margin(e) {
		return p.most(e, c)
	}
	return tbMax(p.most(min(e, p.above), c), p.long.most(e, c))
}

// tbTimes returns n × p.
func tbTimes(n int64, p *big.Rat) *big.Rat { return new(big.Rat).Mul(new(big.Rat).SetInt64(n), p) }

// tbSum returns the sum of xs.
func tbSum(xs ...*big.Rat) *big.Rat {
	sum := new(big.Rat)
	for _, x := range xs {
		sum.Add(sum, x)
	}
	return sum
}

// tbMax returns the larger of x and y.
func tbMax(x, y *big.Rat) *big.Rat {
	if x.Cmp(y) > 0 {
		return x
	}
	return y
}

// tbAbove returns by how much x passes y, 0 when it does not.
func tbAbove(x, y *big.Rat) *big.Rat { return tbMax(new(big.Rat).Sub(x, y), new(big.Rat)) }

// tbMicros returns x in millionths, rounded up.
func tbMicros(x *big.Rat) int64 {
	m := new(big.Rat).Mul(x, big.NewRat(1_000_000, 1))
	n, rest := new(big.Int).QuoRem(m.Num(), m.Denom(), new(big.Int))
	if rest.Sign() > 0 {
		n.Add(n, big.NewInt(1))
	}
	return n.Int64()
}

// tbDecimal returns thousandths as an authored price.
func tbDecimal(thousandths int64) *v1alpha1.Decimal {
	return new(v1alpha1.Decimal(fmt.Sprintf("%d.%03d", thousandths/1000, thousandths%1000)))
}

// tbProvider is what the AIProvider of a candidate authors for its model, and how
// the provider behaves.
type tbProvider struct {
	price v1alpha1.ModelPrice
	// ratio is its tokenEstimate, "" for none, and counts how many tokens it
	// counts for a thousand of o200k_base, whatever the ratio says.
	ratio  v1alpha1.Decimal
	counts int64
	// reasons is true for a provider whose reasoning comes on top of the cap, as
	// gemini's does.
	reasons bool
}

// tbCandidate is one candidate of an AIModel.
type tbCandidate struct {
	*modelcall.Candidate
	tbProvider
	ref *tbPrices
}

// tbModel is an AIModel.
type tbModel struct {
	*modelcall.Model
	candidates []*tbCandidate
}

// model draws the i-th AIModel, with one to three candidates.
func (w *tbWorld) model(i int) *tbModel {
	w.t.Helper()
	limits := v1alpha1.AIModelLimits{MaxOutputTokens: new(16 + w.r.Int64N(500)), MaxAttempts: new(int32(1 + w.r.IntN(3)))} //nolint:gosec // G115: 1 to 3.
	if w.r.IntN(3) == 0 {
		limits.MaxInputTokens = new(60 + w.r.Int64N(2000))
	}
	providers := make([]tbProvider, 1+w.r.IntN(3))
	for j := range providers {
		in := w.r.Int64N(8) * 700
		out := in * (1 + w.r.Int64N(6))
		p := v1alpha1.ModelPrice{Model: "m", InputPerMillionTokens: *tbDecimal(in), OutputPerMillionTokens: *tbDecimal(out)}
		if w.r.IntN(2) == 0 {
			p.CachedInputPerMillionTokens = tbDecimal(in / 10)
		}
		if w.r.IntN(2) == 0 {
			p.CacheWriteInputPerMillionTokens = tbDecimal(in * 5 / 4)
		}
		if w.r.IntN(3) == 0 {
			p.ExtendedCacheWriteInputPerMillionTokens = tbDecimal(in * 2)
		}
		if n := w.r.IntN(4); n > 0 {
			// Most long prompts cost more, and some less.
			longIn, longOut := in*2, out*3/2
			if n == 1 {
				longIn, longOut = in/2, out*2/3
			}
			p.LongPrompt = &v1alpha1.LongPromptPrice{
				AboveTokens: 20 + w.r.Int64N(150), InputPerMillionTokens: *tbDecimal(longIn), OutputPerMillionTokens: *tbDecimal(longOut),
			}
			if w.r.IntN(2) == 0 {
				p.LongPrompt.CacheWriteInputPerMillionTokens = tbDecimal(longIn * 5 / 4)
			}
		}
		providers[j] = tbProvider{
			price: p, ratio: pick(w.r, []v1alpha1.Decimal{"0.9", "1.0", "1.15", "1.3"}),
			counts: 700 + w.r.Int64N(700), reasons: w.r.IntN(3) == 0,
		}
	}
	return w.modelOf(i, limits, providers...)
}

// modelOf returns the i-th AIModel with the limits, and a candidate at each of the
// providers.
func (w *tbWorld) modelOf(i int, limits v1alpha1.AIModelLimits, providers ...tbProvider) *tbModel {
	w.t.Helper()
	spec := &v1alpha1.AIModelSpec{Limits: &limits}
	accounts := map[string]*modelcall.Provider{}
	for j, p := range providers {
		at := &v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectOpenAI, Pricing: &v1alpha1.Pricing{
			Currency: tbCurrency, Version: "2026-10", Models: []v1alpha1.ModelPrice{p.price},
		}}
		if p.ratio != "" {
			at.TokenEstimate = &v1alpha1.TokenEstimate{Models: []v1alpha1.ModelTokenEstimate{{Model: p.price.Model, Ratio: p.ratio}}}
		}
		name := fmt.Sprintf("account-%d-%d", i, j)
		account, err := modelcall.NewProvider(name, at)
		if err != nil {
			w.t.Fatal(err)
		}
		accounts[name] = account
		spec.Candidates = append(spec.Candidates, v1alpha1.AIModelCandidate{Name: fmt.Sprintf("candidate-%d", j), Provider: name, Model: p.price.Model})
	}
	model, err := modelcall.NewModel(fmt.Sprintf("model-%d", i), spec, accounts, nil)
	if err != nil {
		w.t.Fatal(err)
	}
	m := &tbModel{Model: model}
	for j, p := range providers {
		m.candidates = append(m.candidates, &tbCandidate{Candidate: model.Candidates[j], tbProvider: p, ref: w.prices(p.price)})
	}
	return m
}

// prices reads authored prices in plain fractions.
func (w *tbWorld) prices(p v1alpha1.ModelPrice) *tbPrices {
	w.t.Helper()
	perToken := func(d, otherwise *v1alpha1.Decimal) *big.Rat {
		if d == nil {
			d = otherwise
		}
		x, ok := new(big.Rat).SetString(string(*d))
		if !ok {
			w.t.Fatalf("price %q", *d)
		}
		return x.Quo(x, big.NewRat(1_000_000, 1))
	}
	tier := func(in, out, read, write, extended *v1alpha1.Decimal) *tbPrices {
		if write == nil {
			write = in
		}
		return &tbPrices{in: perToken(in, nil), out: perToken(out, nil), read: perToken(read, in), write: perToken(write, in), extended: perToken(extended, write)}
	}
	ref := tier(&p.InputPerMillionTokens, &p.OutputPerMillionTokens, p.CachedInputPerMillionTokens, p.CacheWriteInputPerMillionTokens, p.ExtendedCacheWriteInputPerMillionTokens)
	if l := p.LongPrompt; l != nil {
		ref.above = l.AboveTokens
		ref.long = tier(&l.InputPerMillionTokens, &l.OutputPerMillionTokens, l.CachedInputPerMillionTokens, l.CacheWriteInputPerMillionTokens, l.ExtendedCacheWriteInputPerMillionTokens)
	}
	return ref
}

// tbStep is one model call: a request's only one, or that of an ai step of an
// aggregate.
type tbStep struct {
	// model is the one it names. What a step names is not known when the request
	// reserves: upstream then has the models it may name, and is nil otherwise.
	model    *tbModel
	upstream []*tbModel
	// most caps its output.
	most int64
	// e and c are E and C of its share, and ref its R in currency in plain
	// fractions.
	e, c int64
	ref  *big.Rat
	// text and media are what its request holds: tokens of o200k_base, those that a
	// step adds included, and the tokens the provider counts for its media.
	text, media int64
	call        *modelcall.Call
	// hit is the completion of the Semantic Cache that the client got instead of an
	// attempt.
	hit *tbHit
}

// tbAttempt is one attempt of a step.
type tbAttempt struct {
	at *tbCandidate
	// ended is how it ended, "" for one that nobody ended.
	ended usage.Settlement
	// used is what the provider counted, read what of it the Node had read when
	// the attempt ended.
	used, read ai.Usage
}

// tbHit is a completion of the Semantic Cache: what the attempt that made it used,
// and whether a Token Budget pays for it again.
type tbHit struct {
	at      *tbCandidate
	used    ai.Usage
	charged bool
}

// usage draws what at counts for a call of input tokens whose output is capped at
// most.
func (w *tbWorld) usage(at *tbCandidate, input, most int64) ai.Usage {
	u := ai.Usage{Output: w.r.Int64N(most + 1)}
	if w.r.IntN(3) == 0 {
		u.Output = most
	}
	if at.reasons && w.r.IntN(2) == 0 {
		u.Reasoning = w.r.Int64N(2*most + 1)
		u.Output += u.Reasoning
	}
	u.Input = w.r.Int64N(input + 1)
	u.CacheRead = w.r.Int64N(input - u.Input + 1)
	u.CacheWrite = w.r.Int64N(input - u.Input - u.CacheRead + 1)
	u.ExtendedCacheWrite = input - u.Input - u.CacheRead - u.CacheWrite
	return u
}

// attempts draws the attempts of one step: at most limits.maxAttempts, and none
// when no candidate was eligible, the step's request is over limits.maxInputTokens
// or the Semantic Cache answered.
func (w *tbWorld) attempts(s *tbStep) []tbAttempt {
	input := func(at *tbCandidate) int64 { return (s.text*at.counts+999)/1000 + s.media }
	if most := s.model.MaxInputTokens(); most > 0 && s.e > most {
		return nil
	}
	if s.upstream == nil && w.r.IntN(8) == 0 {
		// The prompt that made it may have been the longer one; its cap was the
		// same.
		at := pick(w.r, s.model.candidates)
		s.hit = &tbHit{at: at, used: w.usage(at, input(at)*(80+w.r.Int64N(60))/100, s.most), charged: w.r.IntN(2) == 0}
		return nil
	}
	n := w.r.IntN(s.model.MaxAttempts(true) + 1)
	w.note(n == 0, "a request without an attempt")
	w.note(n > 1, "a second attempt")
	out := make([]tbAttempt, 0, n)
	for range n {
		at := pick(w.r, s.model.candidates)
		u := w.usage(at, input(at), s.most)
		a := tbAttempt{at: at, ended: usage.SettlementReported, used: u, read: u}
		switch w.r.IntN(6) {
		case 0:
			a.ended, a.used, a.read = usage.SettlementFailed, ai.Usage{}, ai.Usage{}
			w.saw["an unserved attempt"] = true
		case 1:
			// What the Node read before the attempt ended: nothing, the input
			// alone, or some of the output too.
			a.ended = pick(w.r, []usage.Settlement{
				usage.SettlementDisconnect, usage.SettlementInterrupted, usage.SettlementNoneReported,
				usage.SettlementAbandoned, usage.SettlementOversized, "",
			})
			a.read.Output = w.r.Int64N(u.Output + 1)
			a.read.Reasoning = min(a.read.Reasoning, a.read.Output)
			if a.ended == "" || w.r.IntN(3) == 0 {
				a.read = ai.Usage{}
			}
			w.saw["a lost usage"] = true
			w.note(a.ended == "", "an attempt that nobody ended")
			w.note(a.ended == usage.SettlementDisconnect, "a client that left")
			w.note(a.read.Tokens() > s.e+s.c, "a partial usage above R")
		}
		out = append(out, a)
	}
	return out
}
