// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/estimate"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/composition"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Steps are those steps of a composition that call ai Upstreams
// (docs/architecture/06-ai-llm-gateway.md "Several models in one Route"): each makes
// a model call of its own, whose request is there once the step runs. It is the
// Decoder of the Route too, which has a modelcall.Call ready for each of them, and
// any number of requests use it at once, as do the steps of one request.
type Steps struct {
	env   *Env
	o     Options
	steps []modelStep
}

// Step is a step of a composition that calls an ai Upstream.
type Step struct {
	Name     string
	Upstream *Upstream
	// Method is that of its request, and "" for that of the client's.
	Method string
	// Path is the escaped path of its request without the query, and "" where only the run
	// tells it.
	Path string
}

// modelStep is a Step with what all requests of it share.
type modelStep struct {
	Step
	// betas are those that some candidate of the Upstream may get.
	betas []string
	// drafts are the operations that it may ask for in a body.
	drafts []dialect.Draft
}

var (
	_ snapshot.Decoder = (*Steps)(nil)
	_ composition.Leg  = (*Steps)(nil)
)

// NewSteps returns the ai steps of a Route with the Policies of o, which has none
// yet. Of o only Budgeted and Isolated matter, since those Policies read the merged
// response and not the answer of a step.
func NewSteps(env *Env, o Options) *Steps {
	return &Steps{env: env, o: Options{Budgeted: o.Budgeted, Isolated: o.Isolated}}
}

// Add adds a step. It is for the snapshot compiler, before the first request.
func (s *Steps) Add(of Step) {
	st := modelStep{Step: of, drafts: of.Upstream.Drafts(of.Path)}
	for _, m := range of.Upstream.Models {
		for _, c := range m.Candidates {
			for _, beta := range c.Provider.Spec.AllowedBetas {
				if !slices.Contains(st.betas, beta) {
					st.betas = append(st.betas, beta)
				}
			}
		}
	}
	s.steps = append(s.steps, st)
}

// Decode implements snapshot.Decoder: the value is the modelcall.Calls of the
// request, with a Call for each step in the order of the composition. None has a
// request before its step runs, so there is none to refuse yet. Beside a Token Budget
// the share of each is fixed here, before the first Policy reserves for them.
func (s *Steps) Decode(ctx context.Context, x filter.Exchange) (v any, refused *filter.Response) {
	calls := modelcall.New(modelcall.Options{
		Limits: s.env.Limits, Budgeted: s.o.Budgeted, Composition: true, Accounts: s.env.Accounts,
	})
	for i := range s.steps {
		calls.Add(s.steps[i].Name, s.steps[i].Upstream.Upstream)
	}
	if s.o.Budgeted && len(s.steps) > 0 {
		if err := s.share(ctx, x, calls); err != nil {
			return calls, refusal(calls.All()[0], err)
		}
	}
	return calls, nil
}

// share fixes what each of calls may use of a Token Budget before its step has a request
// (docs/architecture/06-ai-llm-gateway.md "Several models in one Route"): E of the body of
// the client, where the step sends that, at the largest ratio among the models that it can
// reach, with the largest cap and all the candidates of these. Nobody knows the size of a
// part by reference, so with one E is the largest limit of these models at least. E is never
// less than what the surface decoder makes of the request later, unless a Policy adds to
// that or the text is so long that only samples of it are encoded, which are other ones each
// time.
func (s *Steps) share(ctx context.Context, x filter.Exchange, calls *modelcall.Calls) error {
	sent, err := x.Message().Body(ctx)
	if err != nil {
		return err
	}
	// Steps that may ask for the same operation count the body once.
	counted := map[dialect.Draft][]*estimate.Input{}
	for i, call := range calls.All() {
		st := &s.steps[i]
		if cmp.Or(st.Method, x.Method()) != http.MethodPost || len(st.drafts) == 0 {
			// No other request has a model read or write anything.
			call.Reserve(modelcall.Share{})
			continue
		}
		input := int64(0)
		for _, d := range st.drafts {
			if x.Method() != http.MethodPost {
				// The body of the client goes only with its method.
				break
			}
			if counted[d] == nil {
				if counted[d], err = s.inputs(x, sent, d); err != nil {
					return err
				}
			}
			for _, in := range counted[d] {
				n, err := in.TokensAt(estimate.InputOptions{Ratio: st.Upstream.Ratio()})
				if err != nil {
					return err
				}
				if in.HasReference() {
					n = max(n, st.Upstream.MaxInputTokens())
				}
				input = max(input, n)
			}
		}
		share := st.Upstream.Share(input)
		if !slices.ContainsFunc(st.drafts, dialect.Draft.Generates) {
			share.Output = 0
		}
		call.Reserve(share)
	}
	return nil
}

// inputs counts the body sent as the input of the operation d, in each form in which its
// request may have it. What the API takes for no part of the prompt counts by its length,
// such as a number in a member that it does not know, for a Policy may make a prompt of
// that. A body that no surface decoder reads is text from its first byte to its last.
func (s *Steps) inputs(memory modelcall.Budget, sent []byte, d dialect.Draft) ([]*estimate.Input, error) {
	var out []*estimate.Input
	input := func(size int64) *estimate.Input {
		return s.env.Estimator.Input(estimate.InputOptions{Size: size, Random: s.env.Random})
	}
	most := filter.DecodedLimitFactor * s.env.Limits.RequestBody
	err := modelcall.Reserving(memory, func(m dialect.Memory) (int64, error) {
		r, err := d.Decode(sent, dialect.Options{MaxCost: most, Memory: m})
		var refused *dialect.Refusal
		if err != nil && !errors.As(err, &refused) {
			return 0, err
		}
		// One text after the other is counted, and an Input that has them all keeps a few
		// numbers.
		if err := m(estimate.MaxBytes); err != nil {
			return 0, err
		}
		if refused != nil {
			in := input(int64(len(sent)))
			out, err = append(out, in), in.Text(sent)
			in.Drop()
			return 0, err
		}
		for _, pieces := range r.Forms() {
			in := input(r.Size())
			if err = count(in, pieces, r.Parts); err == nil {
				err = in.Unread(r.Rest())
			}
			if err != nil {
				return 0, err
			}
			in.Drop()
			out = append(out, in)
		}
		return 0, nil
	})
	return out, err
}

// Leg implements composition.Leg: the model call of the step t.Step. Its answer is
// one document within t.MaxBodyBytes that the Node holds whole.
func (s *Steps) Leg(ctx context.Context, o *snapshot.Outbound, t upstream.Target) (*snapshot.UpstreamResponse, error) {
	i := slices.IndexFunc(s.steps, func(st modelStep) bool { return st.Name == t.Step })
	calls := modelcall.Of(o.X)
	if i < 0 || calls == nil {
		return nil, errUndecoded
	}
	r := &run{
		env: s.env, up: s.steps[i].Upstream, o: s.o, call: calls.Step(t.Step), principal: principal(o.X), step: t.Step, most: t.MaxBodyBytes,
	}
	r.begin(ctx, o)
	returned := false
	defer func() {
		if !returned {
			r.fault(ctx)
		}
	}()
	u, err := r.compose(ctx, o, t, s.steps[i].betas)
	if u == nil && err == nil {
		u, err = r.forward(ctx)
	}
	returned = true
	return u, err
}

// draft is the request of a step before it has a candidate. The Policies of the
// Upstream get it first, so that the surface decoder reads what they have made of it,
// and the first attempt takes their changes over instead of running them again.
type draft struct {
	// was is the header that the Policies got and is the one that they left. path and
	// query are what they left too.
	was, is     http.Header
	path, query string
	// body is what one of them has put in the place of the client's, and nil where
	// none has.
	body *body.Buffer
}

// compose makes the request of the step t: its method and target with the header and,
// where the step sends it, the body of the client, as the Policies of the Upstream
// leave them, read by the surface decoder. It returns the result of the step where
// that is there already: the answer of a Policy, a refusal, or the façade's model
// list.
func (r *run) compose(ctx context.Context, o *snapshot.Outbound, t upstream.Target, betas []string) (*snapshot.UpstreamResponse, error) {
	r.msg = message{method: t.Method, path: t.Path, query: t.RawQuery, header: withhold(o.X.Header(), o.Withheld)}
	// The Policies see the header fields of the API that the step asks for. A path that
	// has none is for the decoder to refuse, unless they set another one.
	endpoint, _ := r.up.Endpoint(t.Method, t.Path)
	r.draft = &draft{was: endpoint.ProviderHeader(r.msg.header, betas)}
	in := dialect.Input{Method: t.Method, Header: r.msg.header}
	if o.Body != nil {
		sent, err := o.X.Message().Body(ctx)
		if err != nil {
			return r.refuse(ctx, err)
		}
		r.msg.body, in.Body = sent, sent
	}
	q := (&http.Request{
		Method: t.Method, URL: &url.URL{RawQuery: t.RawQuery}, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: r.draft.was.Clone(), Body: unread{}, ContentLength: int64(len(r.msg.body)),
	}).WithContext(ctx)
	routematch.SetRequestPath(q.URL, t.Path)
	if o.Hooks != nil {
		r.hooks = o.Hooks.BeginLeg(ctx, r.up.Name, r.step)
		leg := &filter.Leg{Upstream: r.up.Name, Step: r.step, Attempt: 1, Request: q, MaxBodyBytes: r.most}
		if g := r.hooks.OnUpstreamRequest(ctx, leg); g != nil {
			return r.answered(ctx, g), nil
		}
		if leg.Request != nil {
			q = leg.Request
		}
	}
	d := r.draft
	d.is, d.path, d.query = q.Header, routematch.RequestPath(q.URL), q.URL.RawQuery
	in.Path, in.Query = d.path, kept(t.RawQuery, d.query)
	if _, ok := q.Body.(unread); !ok {
		var err error
		if d.body, err = body.ReadGate(ctx, q.Body, q.ContentLength, r.env.Limits.RequestBody, r.env.Budget, r.out.Stripe); err != nil {
			return r.refuse(ctx, err)
		}
		// What the client asks for in its header holds with this body too, whose coding is
		// the one that the Policies name.
		in.Header, in.Body = r.msg.header.Clone(), d.body.Bytes()
		in.Header["Content-Encoding"] = d.is["Content-Encoding"]
	}
	of := decoder{env: r.env, up: r.up, o: r.o, memory: &r.memory, principal: r.principal, step: true}
	request, err := of.decode(r.call, in)
	if err != nil {
		return r.refuse(ctx, err)
	}
	r.request = request
	if r.call.Model() == nil {
		u := modelList(r.env, r.up)
		r.leave(ctx)
		return u, nil
	}
	if err := r.identify(&r.memory); err != nil {
		return r.refuse(ctx, err)
	}
	// The steps of an aggregate share the exchange, so each has variables of its own.
	vars := *o.X.Vars()
	vars.AI = r.call.Vars()
	r.vars = &vars
	return nil, nil
}

// refuse returns the result of a step whose request err refuses. The end of the
// request, or of the composition, is no fault of it.
func (r *run) refuse(ctx context.Context, err error) (*snapshot.UpstreamResponse, error) {
	if ctx.Err() != nil {
		return nil, r.ended(ctx)
	}
	return r.answered(ctx, refusal(r.call, err)), nil
}

// drafted reports whether nothing of a step went out yet, so that the request that is
// about to is the one of its draft.
func (r *run) drafted() bool { return r.draft != nil && len(r.call.Attempts()) == 0 }

// redraft makes q, the request of an attempt as its Policies see it, that of a step:
// for the first attempt what they have left of the draft, and for any other one the
// client's own again, whose body only they had replaced.
func (r *run) redraft(q *http.Request, allowed []string) {
	d := r.draft
	switch {
	case r.drafted():
		carry(q.Header, d.was, d.is)
		d.unlist(q.Header, allowed)
		routematch.SetRequestPath(q.URL, d.path)
		q.URL.RawQuery = d.query
	case d.body != nil:
		q.Body = io.NopCloser(bytes.NewReader(r.msg.body))
	}
}

// unlist takes those betas out of h, the header for a candidate with the allowedBetas
// allowed, that the client has asked for and only another candidate may get. A field
// that the Policies have changed brings them along.
func (d *draft) unlist(h http.Header, allowed []string) {
	for _, name := range [...]string{"Anthropic-Beta", "Openai-Beta"} {
		if slices.Equal(d.was[name], d.is[name]) {
			continue
		}
		theirs := slices.Clone(allowed)
		client := listOf(d.was[name])
		for _, v := range listOf(h[name]) {
			if !slices.Contains(client, v) {
				theirs = append(theirs, v)
			}
		}
		if left := dialect.ProviderHeader(http.Header{name: h[name]}, theirs)[name]; left != nil {
			h[name] = left
		} else {
			delete(h, name)
		}
	}
}

// listOf returns the values of a field that is a list.
func listOf(lines []string) []string {
	var out []string
	for _, line := range lines {
		for v := range strings.SplitSeq(line, ",") {
			out = append(out, strings.TrimSpace(v))
		}
	}
	return out
}

// kept returns those query parameters of was that the Policies of the Upstream have
// left as they were in is. The others are theirs (added).
func kept(was, is string) string {
	if was == is {
		return was
	}
	before, _ := url.ParseQuery(was)
	after, err := url.ParseQuery(is)
	if err != nil {
		// The decoder says so.
		return is
	}
	for name, values := range before {
		if !slices.Equal(after[name], values) {
			delete(before, name)
		}
	}
	return before.Encode()
}

// stepHooks are the upstream-leg Phases of a step. Those of its first request ran on
// the draft, and its answer is no stream whose messages a Policy could wait for.
type stepHooks struct {
	snapshot.LegRun
	r *run
}

// OnUpstreamRequest implements snapshot.LegRun.
func (h stepHooks) OnUpstreamRequest(ctx context.Context, leg *filter.Leg) *filter.Response {
	if h.r.drafted() {
		return nil
	}
	return h.LegRun.OnUpstreamRequest(ctx, leg)
}

// Keep implements snapshot.LegRun.
func (stepHooks) Keep(*filter.Leg, emit.Span) bool { return false }
