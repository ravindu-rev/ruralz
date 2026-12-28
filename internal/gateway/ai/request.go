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
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// own is a request that a Policy of the Upstream has put in the place of the
// client's, for one attempt.
type own struct {
	body *body.Buffer
	// request is what the decoder makes of it, ids what the provider calls the stored
	// state that it names, and cost what the account holds for it beside its bytes.
	request *dialect.Request
	ids     []string
	cost    int64
}

// prepare makes the call for the attempt whose request the Policies of the Upstream
// have left as q, unless the last attempt has made the same one. An error is in
// fatal, but for one that is about the dialect of the candidate alone, which leaves
// the request to the others.
func (r *run) prepare(ctx context.Context, q *http.Request) error {
	request, ids := r.request, r.ids
	if _, ok := q.Body.(unread); !ok {
		if err := r.replaced(ctx, q); err != nil {
			r.fatal = refusal(r.call, err)
			return err
		}
		request, ids = r.own.request, r.own.ids
	}
	if r.made != nil && r.madeOf == request {
		return nil
	}
	err := r.write(request, ids)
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
	if r.o.Isolated {
		_, r.own.ids, err = r.env.Keeper.Resolve(r.principal, []string{r.to.Provider.Name}, r.own.request)
	}
	return err
}

// write makes the call of the candidate out of request, whose stored state the
// provider knows by ids, within the memory that a request may take
// (docs/architecture/06-ai-llm-gateway.md "Memory of AI traffic"). Of that the bytes
// of the new body stay reserved.
func (r *run) write(request *dialect.Request, ids []string) error {
	r.unsend()
	a := dialect.Attempt{
		Provider: r.to.Provider.Spec, Model: r.to.Model, OutputCap: request.CapOutput(r.limit()), StoredIDs: ids,
		DisablePromptCache: promptCacheOff(r.call.Model().Spec),
	}
	switch r.to.Provider.Spec.Dialect {
	case v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectMistral:
		a.PromptCacheKey = r.key
	default:
	}
	cost, most := request.CallCost(), filter.DecodedLimitFactor*r.env.Limits.RequestBody
	for a.MaxBody = min(2*int64(len(request.Body))+maxHeld, most); ; a.MaxBody = most {
		if err := r.memory.Reserve(cost + a.MaxBody); err != nil {
			return err
		}
		made, err := request.Call(r.shown, a)
		kept := int64(0)
		if err == nil && !same(made.Body, request.Body) {
			kept = int64(len(made.Body))
		}
		r.memory.Release(cost + a.MaxBody - kept)
		var over *dialect.SizeError
		switch {
		case errors.As(err, &over) && a.MaxBody < most:
			// Hardly any request needs more than twice its own size.
		case err != nil:
			return err
		default:
			r.made, r.madeOf, r.payload, r.paid = made, request, newPayload(made.Body), kept
			return nil
		}
	}
}

// limit returns C, and nil where nothing caps the output.
func (r *run) limit() *int64 {
	if c, capped := r.call.Output(); capped {
		return &c
	}
	return nil
}

// unsend lets go of the call of the last attempt.
func (r *run) unsend() {
	if r.payload != nil {
		r.payload.drop()
	}
	r.memory.Release(r.paid)
	r.made, r.madeOf, r.payload, r.paid = nil, nil, nil, 0
}

// drop is unsend for the request of a Policy of the Upstream too.
func (r *run) drop() {
	r.unsend()
	if o := r.own; o != nil {
		r.memory.Release(o.cost)
		o.body.Release()
		r.own = nil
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

// added returns the query parameters that the Policies of the Upstream have added to
// or changed in was, but for those by which a client hands over a credential:
// Credential.Attach looks for none there.
func added(was, is string) string {
	if was == is {
		return ""
	}
	before, _ := url.ParseQuery(was)
	after, _ := url.ParseQuery(is)
	for name, values := range after {
		if name == "key" || name == "access_token" || slices.Equal(before[name], values) {
			delete(after, name)
		}
	}
	return after.Encode()
}

// join puts two raw queries together.
func join(a, b string) string {
	if a == "" || b == "" {
		return a + b
	}
	return a + "&" + b
}
