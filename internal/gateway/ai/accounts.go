// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/provider"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Account is an AIProvider that Policies call beside the attempts of a request.
type Account struct {
	Provider   *modelcall.Provider
	Credential Credential
	// Base is the base URL of the provider. Client reaches nothing but its origin,
	// through the egress guard of the Node, and follows no redirect.
	Base   *url.URL
	Client *http.Client
}

// Accounts makes the declared remote calls of the Policies of AI Routes: the
// embeddings of ai.semantic-cache and the moderations of ai.guardrail. Each is one
// request without a retry, since failureMode of the Policy says what follows where no
// answer comes in time. It never changes, and any number of requests use it at once.
type Accounts struct {
	clock  clock.Clock
	limits modelcall.Limits
	budget *body.Budget
	of     map[string]*Account
}

var _ modelcall.Accounts = (*Accounts)(nil)

// NewAccounts returns the Accounts of a snapshot: of holds each AIProvider that a
// Policy names, by its metadata.name.
func NewAccounts(c clock.Clock, limits modelcall.Limits, budget *body.Budget, of map[string]*Account) *Accounts {
	return &Accounts{clock: c, limits: limits, budget: budget, of: of}
}

// What a call takes beside its texts, in bytes: textRoom is what the APIs put around
// each of them, the name of the model apart, and callRoom the request itself. sendRoom
// is the longest buffer through which net/http sends a request: over HTTP/2 it is as
// long as the longest frame that the provider takes, if the request is not shorter.
// numberBytes is what one number of a vector takes, and drainBytes how much of an
// error answer is read so that its connection stays.
const (
	textRoom    = 128
	callRoom    = 4 << 10
	sendRoom    = 512 << 10
	numberBytes = 4
	drainBytes  = 4 << 10
)

// Moderate implements modelcall.Accounts. An empty text has nothing in it to object
// to, so none is sent, and without any text there is no call. A moderation endpoint
// reports no tokens, so a call that it answers is settled as reported
// (docs/architecture/06-ai-llm-gateway.md "Settlement").
func (a *Accounts) Moderate(ctx context.Context, x filter.Exchange, m modelcall.Moderation) (flagged bool, attempt *usage.Attempt, err error) {
	texts := func(yield func([]byte) bool) {
		for text := range m.Texts {
			if len(text) > 0 && !yield(text) {
				return
			}
		}
	}
	q := question{
		provider: m.Provider, model: m.Model, x: x, clock: a.clock,
		call: func(at dialect.Attempt) (*dialect.Call, error) { return dialect.ModerationCall(at, texts) },
	}
	for text := range texts {
		q.texts++
		q.size += int64(len(text))
	}
	if q.texts == 0 {
		return false, nil, nil
	}
	q.read = func(f dialect.Format, answer []byte) (u ai.Usage, how usage.Settlement, err error) {
		err = modelcall.Reserving(x, func(m dialect.Memory) (_ int64, err error) {
			flagged, u, _, err = f.Flagged(answer, a.decoded(), m)
			return 0, err
		})
		if err != nil {
			return ai.Usage{}, usage.SettlementNoneReported, err
		}
		return u, usage.SettlementReported, nil
	}
	attempt, err = a.ask(ctx, &q, m.Timeout)
	return flagged && err == nil, attempt, err
}

// Embed implements modelcall.Accounts. Without any text there is no call.
func (a *Accounts) Embed(ctx context.Context, x filter.Exchange, e modelcall.Embedding) (vectors [][]float32, attempt *usage.Attempt, err error) {
	if len(e.Texts) == 0 {
		return nil, nil, nil
	}
	q := question{
		provider: e.Provider, model: e.Model, x: x, clock: a.clock, texts: len(e.Texts),
		call: func(at dialect.Attempt) (*dialect.Call, error) {
			return dialect.EmbeddingsCall(at, e.Texts, e.Dimensions)
		},
	}
	for _, text := range e.Texts {
		q.size += int64(len(text))
	}
	q.read = func(f dialect.Format, answer []byte) (u ai.Usage, how usage.Settlement, err error) {
		u, how, err = a.counted(x, f, answer)
		if err == nil {
			vectors, err = vectorsOf(x, f, answer, len(e.Texts), e.Dimensions)
		}
		return u, how, err
	}
	attempt, err = a.ask(ctx, &q, e.Timeout)
	if err != nil {
		return nil, attempt, err
	}
	return vectors, attempt, nil
}

// decoded is how much memory reading a whole answer may take
// (docs/architecture/06-ai-llm-gateway.md "Memory of AI traffic").
func (a *Accounts) decoded() int64 { return filter.DecodedLimitFactor * a.limits.ResponseBody }

// counted returns the usage that answer reports, which stands behind all its vectors,
// and the settlement that follows from it.
func (a *Accounts) counted(x filter.Exchange, f dialect.Format, answer []byte) (ai.Usage, usage.Settlement, error) {
	held := int64(0)
	defer func() { x.Release(held) }()
	take := func(n int64) error {
		if err := x.Reserve(n); err != nil {
			return err
		}
		held += n
		return nil
	}
	s := dialect.NewScanner(f, dialect.AnswerOptions{MaxCost: a.decoded()})
	_, err := s.FeedWith(answer, take)
	if err == nil {
		err = s.CloseWith(take)
	}
	if err == nil && s.Failure != nil {
		err = errAnswer
	}
	if u, state := s.Usage(); err == nil && state == dialect.UsageFinal {
		return u, usage.SettlementReported, nil
	}
	return ai.Usage{}, usage.SettlementNoneReported, err
}

// vectorsOf returns the vectors in answer, one for each of so many texts, each of so many
// dimensions where that is above 0.
func vectorsOf(x filter.Exchange, f dialect.Format, answer []byte, texts int, dimensions int64) ([][]float32, error) {
	// All numbers are in one array, and each but the last one of a vector has a comma
	// behind it.
	numbers := int64(bytes.Count(answer, []byte{','}) + texts)
	most := jsonval.ListSize[[]float32](texts) + jsonval.AllocSize(numbers*numberBytes, false) + callRoom
	if err := x.Reserve(most); err != nil {
		return nil, err
	}
	defer x.Release(most)
	vectors, err := f.Vectors(answer)
	if err != nil {
		return nil, err
	}
	for _, v := range vectors {
		if dimensions > 0 && int64(len(v)) != dimensions {
			return nil, &unanswered{text: fmt.Sprintf("its vectors have %d dimensions and not %d", len(v), dimensions)}
		}
	}
	return vectors, nil
}

// question is what one call asks of an account.
type question struct {
	provider, model string
	x               filter.Exchange
	clock           clock.Clock
	// texts is how many texts the call has, and size how many bytes they are.
	texts int
	size  int64
	// call makes the request within the MaxBody of the attempt.
	call func(dialect.Attempt) (*dialect.Call, error)
	// read takes out of the whole answer what the call is for, and returns what the
	// provider has counted.
	read func(f dialect.Format, answer []byte) (ai.Usage, usage.Settlement, error)
}

// ask makes the call of q and prices it. The attempt is nil where the Node has not got
// as far as sending it.
func (a *Accounts) ask(ctx context.Context, q *question, timeout time.Duration) (*usage.Attempt, error) {
	to := a.of[q.provider]
	if to == nil {
		return nil, undecided(q.provider, errNoAccount)
	}
	made, held, err := q.write(to)
	if err != nil {
		return nil, undecided(q.provider, err)
	}
	defer q.x.Release(held)
	within, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	timer := a.clock.AfterFunc(timeout, func() {
		cancel(&unanswered{text: fmt.Sprintf("no whole answer came within %s", timeout), kind: "deadline", err: resilience.ErrAttemptTimeout})
	})
	defer timer.Stop()
	end, err := a.exchange(within, to, made, q)
	switch {
	case err == nil:
	case ctx.Err() != nil:
		// The request is over, and the call with it.
		if err = context.Cause(ctx); end.Settlement == usage.SettlementInterrupted && resilience.Canceled(ctx) {
			end.Settlement = usage.SettlementDisconnect
		}
	default:
		if cause := context.Cause(within); cause != nil {
			err = cause
		}
		err = undecided(q.provider, err)
	}
	attempt := &usage.Attempt{Provider: to.Provider.Name, Model: q.model, Settlement: end.Settlement, Usage: end.Usage}
	if f := end.Failure; f != nil {
		attempt.ErrorClass = f.Class.String()
	}
	if p, ok := to.Provider.Prices.Model(q.model); ok {
		attempt.Currency, attempt.PricingVersion = to.Provider.Prices.Currency(), to.Provider.Prices.Version()
		attempt.Cost, attempt.Approximate = p.Cost(end.Usage, false)
	}
	return attempt, err
}

// write makes the request of q and leaves its bytes, those that are on their way to the
// provider once more, and callRoom reserved, held in all. JSON takes at most six bytes for
// one of a text.
func (q *question) write(to *Account) (made *dialect.Call, held int64, err error) {
	err = modelcall.Reserving(q.x, func(m dialect.Memory) (int64, error) {
		if err := m(callRoom); err != nil {
			return 0, err
		}
		if made, err = q.call(dialect.Attempt{
			Provider: to.Provider.Spec, Model: q.model, Memory: m,
			MaxBody: 6*q.size + int64(q.texts)*int64(textRoom+len(q.model)) + callRoom,
		}); err != nil {
			return 0, err
		}
		sent := jsonval.AllocSize(min(int64(len(made.Body))+1, sendRoom), false)
		if err := m(sent); err != nil {
			return 0, err
		}
		held = callRoom + jsonval.AllocSize(int64(cap(made.Body)), false) + sent
		return held, nil
	})
	if err != nil {
		return nil, 0, err
	}
	return made, held, nil
}

// exchange sends the call made, reads its answer and returns how the attempt has ended.
// The time that this takes is not the gateway's, but that of a declared remote call
// (docs/architecture/10-observability.md "Gateway-added time").
func (a *Accounts) exchange(ctx context.Context, to *Account, made *dialect.Call, q *question) (modelcall.End, error) {
	answer, end, err := a.fetch(ctx, to, made, q.x)
	if err != nil {
		return end, err
	}
	defer answer.Release()
	// An answer that comes once the call is over is none: one that a server ends when
	// its client leaves may look whole.
	if err := context.Cause(ctx); err != nil {
		return modelcall.End{Settlement: usage.SettlementInterrupted}, err
	}
	u, how, err := q.read(made.Format, answer.Bytes())
	if errors.Is(err, jsonval.ErrTooLarge) {
		how = usage.SettlementOversized
	}
	return modelcall.End{Settlement: how, Usage: u}, err
}

// failed returns the end of an attempt that its provider has not got, or has answered
// with an error status, for a reason of the class.
func failed(class dialect.FailureClass) modelcall.End {
	return modelcall.End{Settlement: usage.SettlementFailed, Failure: &modelcall.Failure{Class: class}}
}

// fetch sends the call and returns the whole answer to it, or how the attempt has ended
// without one.
func (a *Accounts) fetch(ctx context.Context, to *Account, made *dialect.Call, x filter.Exchange) (*body.Buffer, modelcall.End, error) {
	wait := x.Excluder()
	wait.Enter(a.clock.Now())
	defer func() { wait.Leave(a.clock.Now()) }()
	u, err := provider.CallURL(to.Provider.Spec.Dialect, to.Base, made.Path, made.Query)
	if err != nil {
		return nil, failed(dialect.FailureConnect), err
	}
	// The transport may read the request after its answer, and the bytes are reserved
	// for as long as the call only.
	sent := newPayload(made.Body)
	defer sent.drop()
	var reached atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { reached.Store(true) }})
	h := made.Header
	// The transport would ask for a coding, and name itself, where the fields are
	// missing.
	h["Accept-Encoding"], h["User-Agent"] = []string{"identity"}, []string{""}
	r := (&http.Request{
		Method: made.Method, URL: u, Host: u.Host, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Header: h,
		Body: sent.reader(), ContentLength: int64(len(made.Body)),
		GetBody: func() (io.ReadCloser, error) { return sent.reader(), nil },
	}).WithContext(ctx)
	// Nothing changes, logs or copies the request behind its credential.
	if err := to.Credential.Attach(ctx, wait, r); err != nil {
		if resilience.Canceled(ctx) {
			// The client has left, and the credential is not at fault.
			return nil, failed(dialect.FailureConnect), err
		}
		return nil, failed(dialect.FailureCredential), err
	}
	resp, err := to.Client.Do(r)
	switch {
	case errors.Is(err, egress.ErrRedirect):
		return nil, failed(dialect.FailureServer), err
	case err != nil && !reached.Load():
		if resilience.Expired(ctx) {
			return nil, failed(dialect.FailurePreContent), err
		}
		return nil, failed(dialect.FailureConnect), err
	case errors.Is(err, egress.ErrBodyTooLarge):
		return nil, modelcall.End{Settlement: usage.SettlementOversized}, err
	case err != nil:
		return nil, modelcall.End{Settlement: usage.SettlementInterrupted}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		class, err := rejected(resp, made.Format, x)
		return nil, failed(class), err
	}
	answer, err := body.ReadGate(ctx, resp.Body, resp.ContentLength, a.limits.ResponseBody, a.budget, x.Stripe())
	switch {
	case errors.Is(err, body.ErrTooLarge), errors.Is(err, egress.ErrBodyTooLarge):
		return nil, modelcall.End{Settlement: usage.SettlementOversized}, egress.ErrBodyTooLarge
	case err != nil:
		return nil, modelcall.End{Settlement: usage.SettlementInterrupted}, err
	}
	return answer, modelcall.End{}, nil
}

// rejected returns the class and the error of an answer with an error status. What the
// provider says is read for its class alone, and where there is no room to read it, the
// status tells that.
func rejected(resp *http.Response, f dialect.Format, x filter.Exchange) (dialect.FailureClass, error) {
	e := &unanswered{text: fmt.Sprintf("it answered with the status %d", resp.StatusCode)}
	if x.Reserve(drainBytes+classifyRoom) != nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, drainBytes))
		return f.Classify(resp.StatusCode, resp.Header, nil).Class, e
	}
	defer x.Release(drainBytes + classifyRoom)
	text := make([]byte, drainBytes)
	n, _ := io.ReadFull(resp.Body, text)
	class := f.Classify(resp.StatusCode, resp.Header, text[:n]).Class
	if class == dialect.FailureContextWindow {
		e.err = modelcall.ErrTooLong
	}
	return class, e
}

// errNoAccount reports a call of an AIProvider that the snapshot was not told of.
var errNoAccount = &unanswered{text: "no Policy of the Revision calls it"}

// errAnswer reports an answer that is an error in spite of its status.
var errAnswer = &unanswered{text: "its answer is an error"}

// unanswered says in the words of the Node why a call has no answer. What a provider
// writes may repeat a text or the credential, and net/http repeats the URL.
type unanswered struct {
	text string
	// kind is the error.type for the span of the Policy, "" for none of its own.
	kind string
	// err is the cause, for errors.Is.
	err error
}

// Error implements error.
func (e *unanswered) Error() string { return e.text }

// Unwrap returns the cause.
func (e *unanswered) Unwrap() error { return e.err }

// ErrorType names the cause in the span of the Policy.
func (e *unanswered) ErrorType() string { return e.kind }

// undecided returns the error of a call of the AIProvider name that err has ended
// without an answer, as Calls.Moderate has it.
func undecided(name string, err error) error {
	if errors.Is(err, filter.ErrBudget) {
		return filter.ErrBudget
	}
	return errcode.Wrap(codeUndecided, fmt.Errorf("AIProvider %s: %w", name, explain(err)))
}

// explain returns err, or what the Node says of it where its own text may hold a part
// of the request or of the answer.
func explain(err error) error {
	var (
		said      *unanswered
		refused   *dialect.Refusal
		op        *net.OpError
		authority x509.UnknownAuthorityError
		unproven  *tls.CertificateVerificationError
	)
	text := "the connection failed before a whole answer came"
	switch _, coded := errcode.CodeOf(err); {
	case coded, errors.As(err, &said), errors.As(err, &refused):
		return err
	case errors.Is(err, egress.ErrDenied):
		text = "its address is one that RURALZ_FETCH_ALLOW does not list"
	case errors.Is(err, egress.ErrRedirect):
		text = "it answered with a redirect, which is never followed"
	case errors.Is(err, egress.ErrBodyTooLarge), errors.Is(err, jsonval.ErrTooLarge):
		text = "its answer is longer than limits.maxResponseBodyBytes allows"
	case errors.Is(err, dialect.ErrMalformed):
		text = "its answer is not what its API documents"
	case errors.As(err, &authority), errors.As(err, &unproven):
		text = "its certificate cannot be verified"
	case errors.As(err, &op) && op.Op == "dial":
		text = "no connection to it could be made"
	}
	return &unanswered{text: text, err: err}
}
