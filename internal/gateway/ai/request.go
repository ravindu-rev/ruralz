// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// own is a request that a Policy of the Upstream has put in the place of the
// client's, for one attempt.
type own struct {
	body *body.Buffer
	// request is what the decoder makes of it, known what the provider calls what it
	// names, and cost what the account holds for both beside its bytes, of which named is
	// for what known.back has.
	request     *dialect.Request
	known       known
	cost, named int64
}

// known is what providers call what a request names, on a Route that tells callers apart
// (docs/architecture/06-ai-llm-gateway.md "Shared provider accounts").
type known struct {
	// ids are the IDs of the stored state, for Attempt.StoredIDs, and origins say where
	// the items of the conversation are from, for Attempt.Origins.
	ids     []string
	origins []dialect.Origin
	// back are the IDs of both, which an answer may say again, for AnswerOptions.StoredIDs.
	back []string
}

// know returns what those providers call what request names, and the memory that this
// takes, which it reserves from memory.
func (r *run) know(memory modelcall.Budget, providers []string, request *dialect.Request) (k known, size int64, err error) {
	stored, items := len(request.StoredIDs), len(request.Items)
	if size = jsonval.ListSize[string](stored); items > 0 {
		size += jsonval.ListSize[dialect.Origin](items) + jsonval.ListSize[string](stored+items)
	}
	if err = memory.Reserve(size); err != nil {
		return known{}, 0, err
	}
	if _, k.ids, err = r.env.Keeper.Resolve(r.principal, providers, request); err != nil {
		memory.Release(size)
		return known{}, 0, err
	}
	k.back, k.origins = k.ids, r.env.Keeper.Origins(r.principal, providers, request)
	if items > 0 {
		k.back = append(make([]string, 0, stored+items), k.ids...)
		for i := range k.origins {
			if id := k.origins[i].ID; id != "" {
				k.back = append(k.back, id)
			}
		}
	}
	return k, size, nil
}

// names returns what the IDs take that a request names which a Policy of the Upstream has
// made. Whoever reads the answer compares its IDs with them, and has the account hold them
// once more: the request may go before the answer does, and the answer before the request.
func (r *run) names() int64 {
	if r.own == nil {
		return 0
	}
	return r.own.named
}

// prepare makes the call for the attempt whose request the Policies of the Upstream
// have left as q, unless the last attempt has made the same one. An error is in
// fatal, but for one that is about the dialect of the candidate alone, which leaves
// the request to the others.
func (r *run) prepare(ctx context.Context, q *http.Request) error {
	request, k := r.request, &r.known
	if _, ok := q.Body.(unread); !ok {
		if err := r.replaced(ctx, q); err != nil {
			r.fatal = refusal(r.call, err)
			return err
		}
		request, k = r.own.request, &r.own.known
	}
	guardrail := dialect.GuardrailOf(q.Header)
	if r.made != nil && r.madeOf == request && r.guardrail == guardrail {
		return nil
	}
	r.guardrail = guardrail
	err := r.write(request, k)
	switch {
	case err == nil:
		r.costs, r.listed = request.Approximate(), request.Operation == dialect.OpModels
	case !r.call.Unfit(r.to, err):
		r.fatal = refusal(r.call, err)
	}
	return err
}

// replaced reads the body that a Policy of the Upstream has put in the place of the
// client's, by the rules by which the Route has read that.
func (r *run) replaced(ctx context.Context, q *http.Request) error {
	r.drop()
	buf, err := body.ReadGate(ctx, q.Body, q.ContentLength, r.env.Limits.RequestBody, r.env.Budget, r.out.Stripe)
	if err != nil {
		return err
	}
	r.own = &own{body: buf}
	again, err := r.call.Again(&r.memory, buf.Bytes())
	if err != nil {
		return err
	}
	r.own.request, r.own.cost = again.Decoded, again.Decoded.Cost()
	if !r.o.Isolated {
		return nil
	}
	k, size, err := r.know(&r.memory, []string{r.to.Provider.Name}, r.own.request)
	if err != nil {
		return err
	}
	r.own.known, r.own.cost = k, r.own.cost+size
	named := jsonval.ListSize[string](cap(k.back))
	for _, id := range r.own.request.StoredIDs {
		named += jsonval.StringSize(int64(len(id.ID)))
	}
	for i := range r.own.request.Items {
		named += jsonval.StringSize(int64(len(r.own.request.Items[i].ID)))
	}
	r.own.named = named
	return nil
}

// write makes the call of the candidate out of request, whose names are in k, within the
// memory that a request may take (docs/architecture/06-ai-llm-gateway.md "Memory of AI
// traffic"). Of that the bytes of the new body stay reserved, and what the answer repeats
// of the request.
func (r *run) write(request *dialect.Request, k *known) error {
	r.unsend()
	return modelcall.Reserving(&r.memory, func(m dialect.Memory) (kept int64, err error) {
		made, err := r.callFor(r.to, request, k, &r.guardrail, m)
		if err != nil {
			return 0, err
		}
		if kept = echoed(made); !same(made.Body, request.Body) {
			kept += jsonval.AllocSize(int64(cap(made.Body)), false)
		}
		r.made, r.madeOf, r.payload, r.paid = made, request, newPayload(made.Body), kept
		return kept, nil
	})
}

// echoed returns the memory of what the answer to the call c repeats of its request.
func echoed(c *dialect.Call) int64 { return jsonval.AllocSize(int64(cap(c.Echo)), false) }

// callFor makes the call of the candidate c out of request, with the guardrail that the
// Policies of the attempt have left, or nil for that of the client, and with memory from m.
func (r *run) callFor(c *modelcall.Candidate, request *dialect.Request, k *known, guardrail *dialect.Guardrail, m dialect.Memory) (*dialect.Call, error) {
	if err := m(request.CallCost()); err != nil {
		return nil, err
	}
	a := dialect.Attempt{
		Provider: c.Provider.Spec, Account: c.Provider.Name, Model: c.Model, OutputCap: request.CapOutput(r.limit()),
		StoredIDs: k.ids, Origins: k.origins, DisablePromptCache: promptCacheOff(r.call.Model().Spec), Guardrail: guardrail,
		MaxBody: filter.DecodedLimitFactor * r.env.Limits.RequestBody, MaxEvent: r.env.Limits.Chunk, Memory: m,
	}
	switch c.Provider.Spec.Dialect {
	case v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectMistral:
		a.PromptCacheKey = r.key
	default:
	}
	return request.Call(r.shown, a)
}

// fits reports whether the candidate c can take the request of the client. In the client's
// own dialect that depends on its provider and its model alone. For another one the Node
// makes the call to find out, and keeps nothing of it. Without memory for that, the answer
// is yes.
func (r *run) fits(c *modelcall.Candidate) bool {
	if !r.request.Facade || c.Provider.Spec.Dialect == r.request.Dialect {
		return r.request.Suits(c.Provider.Spec, c.Model) == nil
	}
	r.drop()
	err := modelcall.Reserving(&r.memory, func(m dialect.Memory) (int64, error) {
		_, err := r.callFor(c, r.request, &r.known, nil, m)
		return 0, err
	})
	var refusal *dialect.Refusal
	return !errors.As(err, &refusal)
}

// limit returns C, and nil where nothing caps the output.
func (r *run) limit() *int64 {
	if c, capped := r.call.Output(); capped {
		return &c
	}
	return nil
}

// unsend lets go of the call of the last attempt, before its memory goes back.
func (r *run) unsend() {
	sent, paid := r.payload, r.paid
	r.made, r.madeOf, r.payload, r.paid = nil, nil, nil, 0
	if sent != nil {
		sent.drop()
	}
	r.memory.Release(paid)
}

// drop is unsend for the request of a Policy of the Upstream too.
func (r *run) drop() {
	r.unsend()
	if o := r.own; o != nil {
		r.own, o.request, o.known = nil, nil, known{}
		r.memory.Release(o.cost)
		o.body.Release()
	}
}

// promptCacheOff reports cache.prompt.mode: disabled.
func promptCacheOff(m *v1alpha1.AIModelSpec) bool {
	c := m.Cache
	return c != nil && c.Prompt != nil && c.Prompt.Mode != nil && *c.Prompt.Mode == v1alpha1.PromptCacheModeDisabled
}

// withhold returns h without the first values of the fields that o keeps from every
// Upstream (snapshot.Outbound.Withheld).
func withhold(h http.Header, first map[string]int) http.Header {
	if len(first) == 0 {
		return h
	}
	h = h.Clone()
	for name, n := range first {
		if values := h[name]; len(values) > n {
			h[name] = values[n:]
		} else {
			delete(h, name)
		}
	}
	return h
}

// carry makes in h, the header of the call, the changes that the Policies of the
// Upstream have made in the one that they got: was before and is after them. The
// fields that frame the message are not theirs.
func carry(h, was, is http.Header) {
	for name, values := range is {
		if !frames(name) && !slices.Equal(was[name], values) {
			h[name] = slices.Clone(values)
		}
	}
	for name := range was {
		if _, ok := is[name]; !ok && !frames(name) {
			delete(h, name)
		}
	}
}

// frames reports whether the field with the canonical name says how the message is
// framed or where it goes.
func frames(name string) bool {
	switch name {
	case "Accept-Encoding", "Connection", "Content-Encoding", "Content-Length", "Expect", "Host", "Keep-Alive",
		"Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade":
		return true
	default:
		return false
	}
}

// carryQuery returns made, the query of the call, with the changes that the Policies of
// the Upstream have made in the one that they got: was before and is after them. A
// parameter by which a client hands over a credential is not theirs, for
// Credential.Attach looks for none there, nor is an alt that is in the call already: the
// Node reads the answer in that format.
func carryQuery(made, was, is string) string {
	if was == is {
		return made
	}
	out, _ := url.ParseQuery(made)
	before, _ := url.ParseQuery(was)
	after, _ := url.ParseQuery(is)
	_, format := out["alt"]
	theirs := func(name string) bool {
		return name != "key" && name != "access_token" && (name != "alt" || !format) && !slices.Equal(before[name], after[name])
	}
	for name := range before {
		if theirs(name) {
			delete(out, name)
		}
	}
	for name, values := range after {
		if theirs(name) {
			out[name] = values
		}
	}
	return out.Encode()
}
