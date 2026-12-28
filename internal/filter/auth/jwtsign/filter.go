// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jwtsign

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/transform"
	"github.com/ravindu-rev/ruralz/internal/filter/transform/dotpath"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
)

// Error types a Filter names for the span's error.type
// (filter.Result.Err).
const (
	errTypeCEL          = "cel_error"
	errTypeResultType   = "result_type"
	errTypeInvalidValue = "invalid_value"
	errTypeNullBody     = "null_body"
	errTypePath         = "path_error"
	errTypeOutputCap    = "output_cap"
	errTypeInternal     = "internal"
)

// Causes of cannot decide. Their text never holds response data.
var (
	errNoMessage   = errors.New("no response to sign into")
	errNoKey       = errors.New("no signing key")
	errNullBody    = errors.New("the body is not JSON")
	errPartialBody = errors.New("the response holds part of a body")
	errOutputCap   = errors.New("the body would pass its output cap")
)

// Filter is a compiled auth.jwt-sign Policy. It signs in onResponse only
// and is safe for concurrent use; its key follows rotations of
// config.signingKey through its holder.
type Filter struct {
	signer signer
	// paths is config.paths, in order; claims and target are config.claims
	// and config.target. Exactly one mode is set.
	paths  []dotpath.Path
	claims expr.Program
	target dotpath.Path
	// limit caps the rewritten body: limits.maxResponseBodyBytes.
	limit int64
	keys  *holder

	closed atomic.Bool
	pool   sync.Pool // *scratch
}

var (
	_ filter.Filter = (*Filter)(nil)
	_ filter.Closer = (*Filter)(nil)
)

// Handle signs into the client response in onResponse and continues in
// every other Phase. A response that cannot have content (package
// documentation, "Body") and a generated one pass unchanged; a failure of
// the package documentation ("Failures") cannot decide with the class
// default code and leaves the response as it was, and a spent buffer
// budget or an oversized body returns the SPI sentinel.
func (f *Filter) Handle(ctx context.Context, p phase.Phase, x filter.Exchange) filter.Result {
	if p != phase.OnResponse {
		return filter.Next()
	}
	m := x.Message()
	if m == nil || m.Header() == nil {
		return filter.Undecided("", errNoMessage)
	}
	if m.Generated() || !transform.HasContent(x, m) {
		return filter.Next()
	}
	if transform.Partial(m) {
		return filter.Undecided("", &signError{kind: errTypeNullBody, err: errPartialBody})
	}
	k := f.keys.current()
	if k == nil {
		return filter.Undecided("", &signError{kind: errTypeInternal, err: errNoKey})
	}
	s := f.get(x, int(min(max(f.limit, 0), math.MaxInt)))
	defer f.put(s)
	r := run{f: f, ctx: ctx, x: x, m: m, s: s, k: k, now: x.Now()}
	var err error
	if f.claims != nil {
		err = r.claimsMode()
	} else {
		err = r.pathsMode()
	}
	if err != nil {
		return filter.Undecided("", err)
	}
	return filter.Next()
}

// Close stops the key's watch once no Filter shares its holder.
func (f *Filter) Close() error {
	if f.closed.CompareAndSwap(false, true) && f.keys != nil {
		f.keys.release()
	}
	return nil
}

// scratch is the pooled working state of one call. The memory of its buffers is
// reserved from the Exchange while they hold something.
type scratch struct {
	ed dotpath.Editor
	sc jsonval.Scanner
	// buf holds the documents of a call: the current document and the
	// next one.
	buf [2]jsonval.Buffer
	// val holds the claims of config.claims and tok its token.
	val, tok jsonval.Buffer
	rw       rewriter
}

// get takes a scratch from the pool, for a call that takes its memory from b and
// whose body is at most limit bytes long, 0 for any length.
func (f *Filter) get(b jsonval.Budget, limit int) *scratch {
	s, _ := f.pool.Get().(*scratch)
	if s == nil {
		s = &scratch{}
	}
	s.reset(b, limit)
	return s
}

// put drops every reference s holds to response data, gives back what its buffers
// have reserved, and returns it to the pool.
func (f *Filter) put(s *scratch) {
	s.reset(nil, 0)
	s.rw = rewriter{}
	f.pool.Put(s)
}

// reset empties the buffers. The claims get no more than the body may have either: their
// token is longer than they are, and has to fit in there.
func (s *scratch) reset(b jsonval.Budget, limit int) {
	for i := range s.buf {
		s.buf[i].Reset(b, limit)
	}
	s.val.Reset(b, limit)
	s.tok.Reset(b, limit)
}

// run is one call's state.
type run struct {
	f   *Filter
	ctx context.Context
	x   filter.Exchange
	m   filter.Message
	s   *scratch
	k   *key
	now time.Time
}

// body returns the response body as a normalized JSON document; empty
// reports an empty body. A body that is not JSON, by its media type or its
// bytes, is null_body.
func (r *run) body() (doc []byte, empty bool, err error) {
	b, err := r.m.Body(r.ctx)
	if err != nil {
		if errors.Is(err, filter.ErrBudget) || errors.Is(err, filter.ErrTooLarge) {
			return nil, false, err
		}
		return nil, false, &signError{kind: errTypeInternal, err: fmt.Errorf("body: %w", err)}
	}
	if len(b) == 0 {
		return nil, true, nil
	}
	if !transform.JSONContent(r.m.Header()) {
		return nil, false, &signError{kind: errTypeNullBody, err: errNullBody}
	}
	if err := r.s.ed.Normalize(&r.s.buf[0], b); err != nil {
		return nil, false, r.editFail("body", err)
	}
	return r.s.buf[0].Bytes(), false, nil
}

// pathsMode replaces each object config.paths matches with its token, the
// paths in order, each over the document the one before it wrote. An
// empty body and a body no path matches pass unchanged.
func (r *run) pathsMode() error {
	doc, empty, err := r.body()
	if err != nil || empty {
		return err
	}
	cur := 0
	r.s.rw = rewriter{run: r}
	changed := false
	for i, p := range r.f.paths {
		out := &r.s.buf[1-cur]
		n, err := r.s.ed.RewriteObjects(out, doc, p, &r.s.rw)
		if err != nil {
			return r.editFail(fmt.Sprintf("config.paths[%d]", i), err)
		}
		if n > 0 {
			doc, cur, changed = out.Bytes(), 1-cur, true
		}
		r.s.buf[1-cur].Drop()
	}
	if !changed {
		return nil
	}
	return r.commit(&r.s.buf[cur], false)
}

// claimsMode builds one token from config.claims and writes it at
// config.target, creating missing objects; an empty body starts from an
// empty object.
func (r *run) claimsMode() error {
	doc, empty, err := r.body()
	if err != nil {
		return err
	}
	val, err := r.f.claims.EvalValue(r.x.Vars())
	if err != nil {
		return r.evalError(err)
	}
	res, ok := val.(expr.Text)
	if !ok {
		return &signError{at: "config.claims", kind: errTypeResultType, err: errNotClaims}
	}
	claims, tok := &r.s.val, &r.s.tok
	claims.Fill(func(dst []byte, most int) (int, error) { return res.PutJSON(dst, most, r.x) })
	switch err := claims.Err(); {
	case errors.Is(err, filter.ErrBudget):
		return err
	case errors.Is(err, jsonval.ErrOutputTooLarge):
		// The token, longer than its claims, has to fit the response body.
		return &signError{at: "config.claims", kind: errTypeOutputCap, err: errOutputCap}
	case err != nil:
		return &signError{at: "config.claims", kind: errTypeResultType, err: err}
	}
	if b := claims.Bytes(); len(b) == 0 || b[0] != '{' {
		return &signError{at: "config.claims", kind: errTypeResultType, err: errNotClaims}
	}
	tooLong := r.token(tok, claims.Bytes())
	if tooLong != nil && !errors.Is(tooLong, jsonval.ErrOutputTooLarge) {
		return tooLong
	}
	claims.Drop()
	if empty {
		r.s.buf[0].Append([]byte("{}"))
		doc = r.s.buf[0].Bytes()
	}
	out := &r.s.buf[1]
	n, err := r.s.ed.Set(out, doc, r.f.target, tok.Bytes())
	switch {
	case tooLong != nil && n > 0:
		// The token alone is over the output cap, and the target has a place for it.
		return r.editFail("config.target", tooLong)
	case err != nil:
		return r.editFail("config.target", err)
	case n == 0:
		return nil
	}
	tok.Drop()
	r.s.buf[0].Drop()
	return r.commit(out, empty)
}

// token appends to dst the JSON string of the token of claims, a claims
// object: its exp must be a NumericDate at most MaxExpiry ahead of the
// request's start. A token that is longer than dst may get is
// jsonval.ErrOutputTooLarge.
func (r *run) token(dst *jsonval.Buffer, claims []byte) error {
	if err := r.ctx.Err(); err != nil {
		return err
	}
	if err := checkExp(&r.s.sc, claims, r.now); err != nil {
		return &signError{at: "claims", kind: errTypeInvalidValue, err: err}
	}
	n := r.f.signer.tokenLen(r.k, len(claims)) + len(`""`)
	if n > dst.Left() {
		return jsonval.ErrOutputTooLarge
	}
	dst.Extend(n, func(b []byte) ([]byte, error) {
		b, err := r.f.signer.appendToken(append(b, '"'), r.k, claims)
		if err != nil {
			return b, &signError{at: "signature", kind: errTypeInternal, err: err}
		}
		return append(b, '"'), nil
	})
	return dst.Err()
}

// evalError classifies a runtime error of config.claims: result_type for
// a result of the wrong type, the SPI sentinel when response.body could
// not be decoded for lack of buffer budget or past its decoded limit, else
// cel_error.
func (r *run) evalError(err error) error {
	kind := errTypeCEL
	var ee *expr.EvalError
	if errors.As(err, &ee) {
		switch ee.Kind {
		case expr.KindResultType:
			kind = errTypeResultType
		case expr.KindBody:
			if _, derr := r.m.Decoded(r.ctx); errors.Is(derr, filter.ErrBudget) || errors.Is(derr, filter.ErrTooLarge) {
				return derr
			}
		default:
		}
	}
	return &signError{at: "config.claims", kind: kind, err: err}
}

// editFail classifies an Editor error at the field at: path_error,
// output_cap, a Rewriter's own error and that of a spent buffer budget as they
// are, and null_body for a body that is not JSON.
func (r *run) editFail(at string, err error) error {
	var se *signError
	switch {
	case errors.As(err, &se), errors.Is(err, filter.ErrBudget), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.Is(err, dotpath.ErrPath):
		return &signError{at: at, kind: errTypePath, err: err}
	case errors.Is(err, jsonval.ErrOutputTooLarge):
		return &signError{at: at, kind: errTypeOutputCap, err: errOutputCap}
	default:
		return &signError{at: at, kind: errTypeNullBody, err: errNullBody}
	}
}

// commit gives the response its rewritten body, together with the bytes that are
// reserved for it, and applies the validators rule; created marks a body written
// where there was none, which takes Content-Type application/json.
func (r *run) commit(doc *jsonval.Buffer, created bool) error {
	body, held, err := doc.Take()
	if err != nil {
		return err
	}
	if err := r.m.SetReservedBody(r.ctx, body, held); err != nil {
		r.x.Release(held)
		if errors.Is(err, filter.ErrBudget) || errors.Is(err, filter.ErrTooLarge) {
			return err
		}
		return &signError{at: "body", kind: errTypeInternal, err: err}
	}
	transform.MarkRewritten(r.m.Header(), created)
	return nil
}

// rewriter replaces one claims object config.paths matches with its
// token (dotpath.Rewriter).
type rewriter struct{ run *run }

// Rewrite appends the JSON string of obj's token.
func (w *rewriter) Rewrite(dst *jsonval.Buffer, obj []byte) error {
	return w.run.token(dst, obj)
}

// signError is a failure of one field or step: a CEL runtime error, a
// claims refusal, a path error, a body that is not JSON, an output over
// its cap or a signature that could not be computed. It names the span's
// error.type; its text names the field and the failure, never response
// data.
type signError struct {
	at   string
	kind string
	err  error
}

// Error returns the Policy type, the field and the cause's text.
func (e *signError) Error() string {
	if e.at == "" {
		return string(Type) + ": " + e.err.Error()
	}
	return string(Type) + ": " + e.at + ": " + e.err.Error()
}

// Unwrap returns the cause.
func (e *signError) Unwrap() error { return e.err }

// ErrorType returns the span's error.type.
func (e *signError) ErrorType() string { return e.kind }
