// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall

import (
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Share is what one call may use, by which a Token Budget reserves for it.
type Share struct {
	// Input is E, the estimated input tokens, and Output C, the cap on the output
	// tokens.
	Input, Output int64
	// Candidates are those that the call may reach.
	Candidates []*Candidate
}

// Tokens returns E + C.
func (s Share) Tokens() int64 { return min(s.Input+s.Output, jsonval.MaxSafeInteger) }

// Cost returns what E and C cost in the currency at the dearest of the
// candidates (price.Dearest). It is false where one of them has no price in the
// currency.
func (s Share) Cost(currency string) (price.Cost, bool) {
	models := make([]*price.Model, 0, len(s.Candidates))
	for _, c := range s.Candidates {
		if c.Price == nil || c.Currency() != currency {
			return price.Cost{}, false
		}
		models = append(models, c.Price)
	}
	return price.Dearest(models, s.Input, s.Output), true
}

// Call is one model call: the one of a Route with an ai Upstream, or that of an
// ai step of a composition.
type Call struct {
	calls    *Calls
	step     string
	upstream *Upstream

	// share is fixed before the first Policy reserves, and reserved says that it is
	// that of a step whose request comes later.
	share    Share
	reserved bool

	// What the Decoder has written.
	endpoint   dialect.Endpoint
	in         dialect.Input
	model      *Model
	candidates []*Candidate
	stream     bool
	input      int64
	estimated  bool
	output     *int64
	check      func(*dialect.Request) error
	// decoded reports a call that has a request, and format how its answer reads.
	decoded bool
	format  dialect.Format
	// request is what the body reads as, and nil where a Policy has replaced that
	// and nobody has asked for the request since.
	request *Request
	// refused is the field that the last Refuse was about.
	refused string

	// What the Router has said (Routed): how many candidates are eligible, all of
	// them until it does, and who hears what becomes of them.
	eligible int
	report   Report

	// What the Forwarder has written. unfit are the candidates whose dialect cannot
	// express the request, and misfit says why the first one cannot.
	attempts []*Attempt
	unfit    []*Candidate
	misfit   error

	// What Policies have written.
	cache      usage.CacheResult
	hit        *Hit
	guardrails []usage.Guardrail

	// answer is the one that Answer has read last, and passing reports one that goes
	// to the Policies event by event.
	answer  *Answer
	passing bool
	// copied is the Copy that gets what the client gets.
	copied *Copy
}

// Decoded is what the surface decoder makes of a request
// (docs/architecture/06-ai-llm-gateway.md "Surface decoder").
type Decoded struct {
	// In is what the decoder has read, and Request what it has made of it, for which
	// it has reserved dialect.Request.Cost from the budget of the request.
	In      dialect.Input
	Request *dialect.Request
	// Model is the AIModel that the request names. A request for the model list
	// names none, so it is nil where the façade answers one itself, and the first
	// of the Upstream behind surface: native.
	Model *Model
	// Candidates are those that the request may use: nil for all of the model, or
	// those of the one provider that holds the stored state which the request
	// names (docs/architecture/06-ai-llm-gateway.md "Shared provider accounts").
	Candidates []*Candidate
	// Input is E, and Estimated false where nothing has asked for it.
	Input     int64
	Estimated bool
	// Output is C, and nil where neither the client nor the model sets a cap.
	Output *int64
	// Check refuses what the API allows and the Route does not, such as a server
	// tool beside a Token Budget. The decoder has asked it about Request already.
	// Call.Request asks it about each body that a Policy puts in the place of that
	// one. nil refuses nothing.
	Check func(*dialect.Request) error
}

// Reserve fixes the share of a step of a composition before it has a request
// (Upstream.Share). The Decoder of the Route calls it, and the cap that the step
// sends is at most Share.Output. The zero Share, without a candidate, is that of a
// step that can call no model.
func (c *Call) Reserve(s Share) { c.share, c.reserved = s, true }

// listsModels is ListsModels for this one call. A step has no request yet, but its
// share says whether it can call a model.
func (c *Call) listsModels() bool {
	if c.reserved {
		return c.share.Tokens() == 0 && len(c.share.Candidates) == 0
	}
	return c.decoded && c.endpoint.Operation == dialect.OpModels
}

// Decode records the request of the call: the Decoder of a Route does so before
// the first onRequestBody Policy, and a step of a composition when it runs. The
// share of the call is E, C and the candidates of d, unless Reserve has fixed it.
func (c *Call) Decode(d Decoded) {
	c.endpoint, c.in, c.model, c.stream = d.Request.Endpoint, d.In, d.Model, d.Request.Stream
	c.input, c.estimated, c.output, c.check = d.Input, d.Estimated, d.Output, d.Check
	if c.candidates = d.Candidates; c.candidates == nil && d.Model != nil {
		c.candidates = d.Model.Candidates
	}
	c.eligible = len(c.candidates)
	// Only the request keeps the body, which a Policy may replace.
	c.in.Body = nil
	c.decoded, c.format = true, d.Request.Format()
	c.request = c.newRequest(d.In.Body, d.Request)
	if !c.reserved {
		c.share = Share{Input: d.Input, Candidates: c.candidates}
		if d.Output != nil {
			c.share.Output = *d.Output
		}
	}
}

// Addressed records the endpoint of a request that the Decoder is about to read,
// so that a refusal of it has the shape of its API too. Decode records it as well.
func (c *Call) Addressed(e dialect.Endpoint) { c.endpoint = e }

// Forget lets go of the request, whose memory goes back before that of the exchange
// does: that of a step of a composition, once its answer is over. What the request
// has used and may use stays, and so does its Endpoint, but nothing says what it
// asked for any more.
func (c *Call) Forget() {
	c.in, c.request, c.check, c.answer = dialect.Input{}, nil, nil, nil
	c.decoded, c.format = false, dialect.Format{}
}

// Step returns the name of the step of the composition that makes the call, and
// "" for the ai Upstream of the Route itself.
func (c *Call) Step() string { return c.step }

// Upstream returns the Upstream that the call goes to.
func (c *Call) Upstream() *Upstream { return c.upstream }

// Endpoint returns the operation of the API that the client has called. Its zero
// value is that of a step that has not run.
func (c *Call) Endpoint() dialect.Endpoint { return c.endpoint }

// Format returns how the client gets the answer, in the API that it has called:
// what a dialect.Reader reads a stream by that every Policy has read whole. It is
// false before the request is decoded.
func (c *Call) Format() (f dialect.Format, ok bool) { return c.format, c.decoded }

// Model returns the AIModel that the client has named, and nil for a request that
// names none or a step that has not run.
func (c *Call) Model() *Model { return c.model }

// Candidates returns the candidates that the request may use, in the order of the
// Bundle. Their conditions are another matter, which a Router looks at.
func (c *Call) Candidates() []*Candidate { return c.candidates }

// Streamed reports a request that asks for a stream.
func (c *Call) Streamed() bool { return c.stream }

// Input returns E, and whether anything on the Route has asked for it: it is 0
// otherwise, whatever the size of the request.
func (c *Call) Input() (tokens int64, estimated bool) { return c.input, c.estimated }

// Output returns C, and false where nothing caps the output.
func (c *Call) Output() (tokens int64, capped bool) {
	if c.output == nil {
		return 0, false
	}
	return *c.output, true
}

// Share returns what the call may use of a Token Budget.
func (c *Call) Share() Share { return c.share }

// Vars returns the CEL variable ai, and nil before the request is decoded. A cap
// that nobody sets and an estimate that nobody asks for read as 0, and the model
// of a request that names none, for the model list, as "".
func (c *Call) Vars() *expr.AI {
	if !c.decoded {
		return nil
	}
	v := &expr.AI{EstimatedInputTokens: c.input, Stream: c.stream}
	if c.model != nil {
		v.Model = c.model.Name
	}
	if c.output != nil {
		v.MaxOutputTokens = *c.output
	}
	return v
}

// Begin starts an attempt at the candidate at the time now. The Forwarder calls
// it for each request that it is about to send, a retry included. An attempt that
// follows one at another candidate is a Provider Fallback, which the Report of the
// call hears of.
func (c *Call) Begin(to *Candidate, now time.Time) *Attempt {
	a := &Attempt{Candidate: to, Number: len(c.attempts) + 1, Started: now}
	if n := len(c.attempts); n > 0 && c.report != nil && c.attempts[n-1].Candidate != to {
		c.report.Fallback(c.attempts[n-1], a)
	}
	c.attempts = append(c.attempts, a)
	return a
}

// Attempts returns the attempts of the call in the order in which they were made.
// The last one is that whose answer the client got, if any did.
func (c *Call) Attempts() []*Attempt { return c.attempts }

// Another reports whether the call may make one more attempt within
// limits.maxAttempts (Model.MaxAttempts).
func (c *Call) Another() bool {
	most := c.model.MaxAttempts(c.calls.options.Budgeted)
	return most == 0 || len(c.attempts) < most
}

// Hit is a completion of the Semantic Cache that the client gets in the place of
// an attempt (docs/architecture/06-ai-llm-gateway.md "Semantic Cache").
type Hit struct {
	// Usage is what the attempt that made it has used, and Cost what that cost in
	// the Currency, "" where it had no price.
	Usage    ai.Usage
	Currency string
	Cost     price.Cost
	// Charge is config.chargeHits: a Token Budget is charged Usage, or Cost, as if
	// the attempt had been made now.
	Charge bool
}

// Cached records what the Semantic Cache has answered, and the completion of a
// hit, nil for anything else.
func (c *Call) Cached(r usage.CacheResult, h *Hit) { c.cache, c.hit = r, h }

// Hit returns the completion of the Semantic Cache that the client gets, and nil
// where there is none.
func (c *Call) Hit() *Hit { return c.hit }

// Decide adds a decision of an ai.guardrail Policy to the record of the call. A Policy
// has one for each Phase and action, so a second one gives the first its Detectors: a
// stream that goes on after a finding may have more of them later.
func (c *Call) Decide(g usage.Guardrail) {
	i := slices.IndexFunc(c.guardrails, func(d usage.Guardrail) bool {
		return d.Policy == g.Policy && d.Phase == g.Phase && d.Action == g.Action
	})
	if i < 0 {
		c.guardrails = append(c.guardrails, g)
		return
	}
	c.guardrails[i].Detectors = g.Detectors
}

// Guardrails returns the decisions of Decide.
func (c *Call) Guardrails() []usage.Guardrail { return c.guardrails }

// Record returns the usage record of the call, once its attempts have ended.
func (c *Call) Record() usage.Record {
	r := usage.Record{Step: c.step, Cache: c.cache, Guardrails: c.guardrails}
	if c.model != nil {
		r.AIModel = c.model.Name
	}
	for _, a := range c.attempts {
		r.Attempts = append(r.Attempts, a.Record())
	}
	return r
}
