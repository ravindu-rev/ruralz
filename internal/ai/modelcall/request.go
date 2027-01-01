// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall

import (
	"context"
	"errors"
	"iter"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Request is the request of a call as the Policies that ran before have left it.
type Request struct {
	// Decoded is the request as the dialect library reads it: its tools, its stored
	// IDs, its parts. It never changes; a body that a Policy changes is another
	// Request.
	Decoded *dialect.Request
	// body is what it was read from.
	body []byte
	// buffer is what it takes to read the longest text with escape sequences, or in
	// pieces, and buffered what is reserved for that.
	buffer, buffered int64
	call             *Call
	// budget is that of the Policy which has asked for the request last.
	budget Budget
}

// newRequest returns the Request of body.
func (c *Call) newRequest(body []byte, r *dialect.Request) *Request {
	return &Request{Decoded: r, body: body, buffer: bufferSize(longest(&r.Content)), call: c}
}

// errChanged reports a body that a Policy has changed into another request.
const errChanged = "is not what the client asked for: a Policy has changed it"

// Request returns the request as it stands, in onRequestBody and onRoute: decoded
// again where a Policy has put another body in its place, with the same rules. The
// AIModel, E, C and what a Token Budget reserves are those of the first one, and a
// body that asks for a stream where the client did not, or the other way round, is
// refused.
//
// An error that Refuse knows is about the request. Any other is
// filter.ErrBudget, or one of Message.Body.
func (c *Call) Request(ctx context.Context, x filter.Exchange) (*Request, error) {
	m := x.Message()
	if !c.decoded || m == nil || m.Status() != 0 {
		return nil, filter.ErrNotAvailable
	}
	body, err := m.Body(ctx)
	if err != nil {
		return nil, err
	}
	if c.request == nil || !same(c.request.body, body) {
		c.dropRequest(x)
		r, err := c.Again(x, body)
		if err != nil {
			return nil, err
		}
		c.request, c.format = r, r.Decoded.Format()
	}
	r := c.request
	if r.budget = x; r.buffer > r.buffered {
		if err := x.Reserve(r.buffer - r.buffered); err != nil {
			return nil, err
		}
		r.buffered = r.buffer
	}
	return r, nil
}

// dropRequest lets go of the request, whose body a Policy has replaced, and gives
// back to b what is reserved for it.
func (c *Call) dropRequest(b Budget) {
	if r := c.request; r != nil {
		held := r.Decoded.Cost() + r.buffered
		c.request = nil
		b.Release(held)
	}
}

// Again decodes a body that a Policy has put in the place of the request, by the
// rules of Call.Request, which does it for a Policy of the Route. The Forwarder
// does it for one of the Upstream, whose body is that of one attempt alone. What
// the Request holds, dialect.Request.Cost, stays reserved from b.
func (c *Call) Again(b Budget, body []byte) (*Request, error) {
	in, most := c.in, filter.DecodedLimitFactor*c.calls.options.Limits.RequestBody
	in.Body = body
	// The AIModel stays that of the first body, whatever this one names, and so does its
	// dialect.
	spoken := func(func(string) bool) v1alpha1.AIDialect { return c.endpoint.Dialect }
	var r *dialect.Request
	err := Reserving(b, func(m dialect.Memory) (int64, error) {
		again, err := c.upstream.Decode(in, dialect.Options{MaxCost: most, Memory: m, Dialect: spoken})
		switch {
		case err != nil:
		case again.Stream != c.stream:
			err = dialect.Refuse("stream", errChanged)
		case c.check != nil:
			err = c.check(again)
		}
		if err != nil {
			return 0, err
		}
		r = again
		return r.Cost(), nil
	})
	if err != nil {
		return nil, err
	}
	return c.newRequest(body, r), nil
}

// Texts returns all inline text of the request, for the caller alone. Apply puts
// a new body in the place of the message's.
func (r *Request) Texts() *Texts {
	content := &r.Decoded.Content
	return &Texts{
		budget: r.budget, asked: true, signed: r.Decoded.API.SignsReasoning(),
		source: func(t *Text, yield func(*Text) bool) { whole(content, t, yield) },
		change: func(ctx context.Context, x filter.Exchange, changes []change) error {
			body, held, err := rewritten(x, r.body, content, changes)
			if err != nil || same(body, r.body) {
				return err
			}
			// What the old body reads as goes before the data plane gives its memory back.
			r.call.dropRequest(x)
			r.body, r.Decoded, content = nil, nil, nil
			return replace(ctx, x, body, held)
		},
	}
}

// rewrites returns the changes for the dialect library, for a body whose first
// text has the number first.
func rewrites(changes []change, first int) []dialect.Rewrite {
	out := make([]dialect.Rewrite, len(changes))
	for i, c := range changes {
		out[i] = dialect.Rewrite{Text: c.at - first, With: c.with}
	}
	return out
}

// Uninspected is input of a request that no detector of ai.guardrail reads.
type Uninspected struct {
	// Class is what config.allow calls it.
	Class v1alpha1.GuardrailInput

	content *dialect.Content
	at      dialect.Span
}

// Field returns the path of the input in the body.
func (u Uninspected) Field() string { return u.content.Field(u.at) }

// Refusal returns the error that refuses the request for the input, for
// Call.Refuse.
func (u Uninspected) Refusal() error {
	return dialect.Refuse(u.Field(), "is input of the class "+string(u.Class)+", which ai.guardrail does not read or allow")
}

// Uninspected yields the first input of each class that the request holds, the
// parts of its messages before its tools
// (docs/architecture/06-ai-llm-gateway.md "Uninspected input").
func (r *Request) Uninspected() iter.Seq[Uninspected] {
	return func(yield func(Uninspected) bool) {
		content := &r.Decoded.Content
		var seen [2]string
		for i := range content.Parts {
			p := &content.Parts[i]
			class := p.Kind.Class()
			if class == "" || class == seen[0] || class == seen[1] {
				continue
			}
			seen[0], seen[1] = class, seen[0]
			if !yield(Uninspected{v1alpha1.GuardrailInput(class), content, p.Value}) {
				return
			}
		}
		for _, t := range r.Decoded.Tools {
			if t.Server {
				yield(Uninspected{v1alpha1.GuardrailInputServerTools, content, t.Value})
				return
			}
		}
	}
}

// Refuse returns the response to a request that is refused because of err, and
// false where err says nothing about the request: a fault of the Node or of the
// Policy itself, for which the Policy cannot decide. It remembers the field that a
// refusal names, which Calls.Problem puts where the API of the client has it.
//
//   - A dialect.Refusal is 400 RZ-AI-002, with the field in its detail.
//   - A StatusError has the status for its code, and its own field and detail.
//   - Any other error with a code, such as one of package estimate, has the
//     status that the registry gives the code, and 400 for RZ-AI-002.
//   - A request that takes more memory than the Node allows for it, an error that
//     matches jsonval.ErrTooLarge, is 413 RZ-RT-003.
func (c *Call) Refuse(err error) (*filter.Response, bool) {
	c.refused = ""
	var refusal *dialect.Refusal
	var status *StatusError
	code, coded := errcode.CodeOf(err)
	if !coded {
		var own interface{ Code() string }
		if errors.As(err, &own) {
			code = own.Code()
		}
	}
	switch {
	case errors.As(err, &refusal):
		c.refused = refusal.Field
		return &filter.Response{Status: http.StatusBadRequest, Code: code, Detail: refusal.Detail()}, true
	case errors.As(err, &status):
		c.refused = status.Field
		return &filter.Response{Status: status.Status, Code: code, Detail: status.Detail}, true
	case code == "RZ-AI-002":
		// The registry gives it no single status, since ai.mcp has others for it.
		return &filter.Response{Status: http.StatusBadRequest, Code: code}, true
	case code != "":
		if s := errcode.Status(code); s != 0 {
			return &filter.Response{Status: s, Code: code}, true
		}
		return nil, false
	case errors.Is(err, jsonval.ErrTooLarge):
		return &filter.Response{Status: http.StatusRequestEntityTooLarge, Code: "RZ-RT-003"}, true
	default:
		return nil, false
	}
}
