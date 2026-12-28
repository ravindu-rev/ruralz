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
	// longest is the length of the longest text with escape sequences, which takes
	// a buffer to read, and buffered what is reserved for one.
	longest, buffered int64
}

// newRequest returns the Request of body.
func newRequest(body []byte, r *dialect.Request) *Request {
	out := &Request{Decoded: r, body: body}
	for _, t := range r.Texts {
		if t.Escaped {
			out.longest = max(out.longest, int64(t.End-t.Start))
		}
	}
	return out
}

// reads reports whether r was read from these very bytes. Those of another body
// are never at the same place, since r keeps its own.
func (r *Request) reads(body []byte) bool {
	return len(body) == len(r.body) && (len(body) == 0 || &body[0] == &r.body[0])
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
	if c.request == nil || m == nil || m.Status() != 0 {
		return nil, filter.ErrNotAvailable
	}
	body, err := m.Body(ctx)
	if err != nil {
		return nil, err
	}
	r := c.request
	if !r.reads(body) {
		if r, err = c.again(x, body); err != nil {
			return nil, err
		}
	}
	if r.longest > r.buffered {
		if err := x.Reserve(r.longest - r.buffered); err != nil {
			return nil, err
		}
		r.buffered = r.longest
	}
	if r != c.request {
		x.Release(c.request.Decoded.Cost() + c.request.buffered)
		c.request = r
	}
	return r, nil
}

// again decodes a body that a Policy has put in the place of the client's.
func (c *Call) again(x filter.Exchange, body []byte) (*Request, error) {
	in, most := c.in, filter.DecodedLimitFactor*c.calls.options.Limits.RequestBody
	in.Body = body
	var r *dialect.Request
	err := Within(x, int64(len(body)), most, func(bound int64) (int64, error) {
		var err error
		if r, err = c.upstream.Decode(in, dialect.Options{MaxCost: bound}); err != nil {
			return 0, err
		}
		return r.Cost(), nil
	})
	if err != nil {
		return nil, err
	}
	switch {
	case r.Stream != c.stream:
		err = dialect.Refuse("stream", errChanged)
	case c.check != nil:
		err = c.check(r)
	}
	if err != nil {
		x.Release(r.Cost())
		return nil, err
	}
	return newRequest(body, r), nil
}

// Texts returns all inline text of the request, for the caller alone. Apply puts
// a new body in the place of the message's.
func (r *Request) Texts() *Texts {
	return &Texts{
		source: func(t *Text, yield func(*Text) bool) {
			for i := range r.Decoded.Texts {
				if t.reset(&r.Decoded.Content, i, i); !yield(t) {
					return
				}
			}
		},
		change: func(ctx context.Context, x filter.Exchange, changes []change) error {
			var body []byte
			err := changing(x, len(r.body), func(most int64) (err error) {
				body, err = r.Decoded.Rewrite(rewrites(changes, 0), most)
				return err
			})
			if err != nil {
				return err
			}
			return x.Message().SetBody(ctx, body)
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
//   - A StatusError has the status for its code.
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
		return &filter.Response{Status: status.Status, Code: code}, true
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
