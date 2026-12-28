// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Copy is the answer to a call as the one document in which its API gives it to a
// client that asks for no stream: what the Semantic Cache keeps of it
// (docs/architecture/06-ai-llm-gateway.md "Semantic Cache").
//
// It is made of what the client gets, while that goes out (Calls.Sent), so it has
// what the Policies have made of the answer, and of a stream it holds the document
// and not the events. On a Route whose calls are Rewritten it is made of what the
// provider has sent (filter.Exchange.TeeResponse), since the Policies that change it
// run once more on what the cache answers with. Either way there is none unless the
// client has got the answer to its end.
type Copy struct {
	call     *Call
	assembly *dialect.Assembly
	// tee holds what the provider has sent, on a Route that needs it.
	tee filter.Tee

	// reserve takes memory from the budget of x, which is only set during a call, and
	// held is what it has taken.
	reserve dialect.Memory
	x       filter.Exchange
	held    int64

	// whole says that the client has got the answer to its end.
	whole bool
	err   error
}

// ErrCut is the error of a Copy whose client did not get the answer to its end.
var ErrCut = errors.New("modelcall: the client did not get the whole answer")

const (
	// copyCost bounds the memory that goes into a Copy, for each byte of the longest
	// document that its Policy has a use for: the index of an event takes several
	// times the length of that, and the last one of some streams repeats the answer.
	copyCost = 32
	// copyStream is how many times as long as its document the stream of an answer
	// may be: an event for each token has a few hundred bytes for the four that a
	// token has on average.
	copyStream = 64
)

// Copy begins the copy of the answer at hand, in onResponse, for a Policy that has a
// use for a document of at most most bytes. It is nil for an answer that no model has
// written. Only one Policy of a Route has a Copy.
func (c *Call) Copy(x filter.Exchange, most int) *Copy {
	m := x.Message()
	if !c.fromModel(m) {
		return nil
	}
	out := &Copy{call: c}
	out.reserve, c.copied = out.take, out
	h := m.Header()
	if c.calls.options.Rewritten {
		// What the Policies have made of the fields is not what the provider has sent.
		_, h = x.LegResponse()
	}
	out.assembly = dialect.NewAssembly(c.format, c.format.Framing(h.Get("Content-Type")), dialect.AssemblyOptions{
		MaxDocument: most, MaxFrame: int(c.calls.options.Limits.Chunk), MaxCost: copyCost * int64(most),
	})
	if !c.calls.options.Rewritten {
		return out
	}
	limit := min(copyStream*int64(most), c.calls.options.Limits.ResponseBody)
	if out.tee = x.TeeResponse(limit); out.tee == nil {
		out.fail(x, refusedTee(h, limit))
	}
	return out
}

// refusedTee returns why there is no tee of at most limit bytes for an answer with the
// header h: its length, or else limits.maxBufferedBytes.
func refusedTee(h http.Header, limit int64) error {
	if n, err := strconv.ParseInt(h.Get("Content-Length"), 10, 64); err == nil && n > limit {
		return errTooLarge()
	}
	return filter.ErrBudget
}

// Sent takes b, what the client has got next of the body of the answer, for the Copy of
// the call, if a Policy has begun one, and last once the client has all of it, which may
// come without a byte. b is valid during the call, and x is the Exchange of the request.
func (c *Calls) Sent(x filter.Exchange, b []byte, last bool) {
	o := c.One()
	if o == nil || o.copied == nil {
		return
	}
	if o.copied.tee == nil && len(b) > 0 {
		o.copied.add(x, b)
	}
	o.copied.whole = o.copied.whole || last
}

// add takes p, the next bytes of the answer. An answer that makes no document lets go
// of all that there was of it.
func (c *Copy) add(x filter.Exchange, p []byte) {
	if c.err != nil {
		return
	}
	c.x = x
	err := c.assembly.Write(p, c.reserve)
	if c.x = nil; err != nil {
		c.fail(x, err)
	}
}

// take is the dialect.Memory of the Copy.
func (c *Copy) take(n int64) error {
	if err := c.x.Reserve(n); err != nil {
		return err
	}
	c.held += n
	return nil
}

// fail ends the Copy with err.
func (c *Copy) fail(x filter.Exchange, err error) {
	c.err = err
	c.Release(x)
}

// Document returns the document, in Finish, once and for all. It stays reserved until
// Release. An answer without one has an error:
//
//   - ErrCut for one that the client did not get to its end,
//   - one that matches jsonval.ErrTooLarge for one that the Policy has no use for
//     because of its length,
//   - one that matches filter.ErrBudget where limits.maxBufferedBytes had no room for
//     the Copy, and
//   - any other for one that makes no document, as the answer of a provider does not
//     that breaks the rules of its API.
func (c *Copy) Document(x filter.Exchange) ([]byte, error) {
	if c.tee != nil {
		c.fromLeg(x)
	}
	if c.err == nil && !c.whole {
		c.fail(x, ErrCut)
	}
	if c.err != nil {
		return nil, c.err
	}
	var u ai.Usage
	if n := len(c.call.attempts); n > 0 {
		u = c.call.attempts[n-1].Usage
	}
	state := dialect.UsageNone
	if u != (ai.Usage{}) {
		state = dialect.UsageFinal
	}
	c.x = x
	doc, err := c.assembly.Document(u, state, c.reserve)
	if c.x = nil; err != nil {
		c.fail(x, err)
	}
	return doc, err
}

// fromLeg takes what the provider has sent from the tee, if the client has got all that
// the Policies have made of it.
func (c *Copy) fromLeg(x filter.Exchange) {
	body, whole := c.tee.Result()
	if whole && c.whole {
		c.add(x, body)
		return
	}
	c.whole = false
	if t, ok := c.tee.(interface {
		Skipped() (skipped bool, reason int)
	}); ok {
		switch skipped, reason := t.Skipped(); {
		case skipped && reason == emit.SkipSizeLimit:
			c.fail(x, errTooLarge())
		case skipped:
			c.fail(x, filter.ErrBudget)
		}
	}
}

// Release lets go of the answer and gives back to the budget of x what the Copy has
// taken for it. A Copy that has made no document until then makes none any more.
func (c *Copy) Release(x filter.Exchange) {
	if c.err == nil {
		c.err = ErrCut
	}
	c.assembly, c.tee = nil, nil
	x.Release(c.held)
	c.held = 0
}
