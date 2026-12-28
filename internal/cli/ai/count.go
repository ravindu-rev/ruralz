// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/provider"
	"github.com/ravindu-rev/ruralz/internal/buildinfo"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamcred"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamoauth2"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Limits of the calls to providers (targets).
const (
	// maxAccounts is how many AIProviders are measured at once. The models of
	// one are counted one after another, since they share its rate limits.
	maxAccounts = 8
	// countTimeout bounds a call of a count endpoint, and completionTimeout
	// the completion of an ollama server, which may have to load the model.
	countTimeout      = 30 * time.Second
	completionTimeout = 5 * time.Minute
	// maxAnswerBytes is the longest answer that is read.
	maxAnswerBytes = 1 << 20
)

// errSigner is why a model of a provider with credentials.sigv4 is not
// measured: the signer belongs to the AWS SDK, which ruralz does not link.
var errSigner = errors.New("ruralz cannot sign for credentials.sigv4: measure it with an Environment whose overlay sets " +
	"credentials.sigv4 to null, credentials.apiKey to an Amazon Bedrock API key and baseUrl to the endpoint")

// meter has providers count the tokens of a text.
type meter struct {
	clock clock.Clock
	text  string
	guard *egress.Guard
	// tls is the client configuration of the calls to providers and to the
	// token endpoints of credentials.oauth2.
	tls     *tls.Config
	secrets *secrets
}

// measure has every one of accounts count the text for each of its models,
// maxAccounts of them at a time, and stores what became of it. What fails
// for one model or account stops no other; an error is the end of ctx.
func (m *meter) measure(ctx context.Context, accounts []*account) error {
	// The registry obtains the tokens of credentials.oauth2 while it runs.
	registry := upstreamcred.NewRegistry(upstreamcred.Options{Clock: m.clock})
	rctx, stop := context.WithCancel(ctx)
	var running sync.WaitGroup
	running.Go(func() { _ = registry.Run(rctx) })
	defer running.Wait()
	defer stop()

	next := make(chan *account)
	var workers sync.WaitGroup
	for range min(maxAccounts, len(accounts)) {
		workers.Go(func() {
			for a := range next {
				m.account(ctx, registry, a)
			}
		})
	}
	for _, a := range accounts {
		next <- a
	}
	close(next)
	workers.Wait()
	return context.Cause(ctx)
}

// account measures the models of a. An account that cannot be called fails
// for all of them.
func (m *meter) account(ctx context.Context, registry *upstreamcred.Registry, a *account) {
	e, err := m.open(ctx, registry, a)
	if err != nil {
		for i := range a.measured {
			a.measured[i].err = err
		}
		return
	}
	defer e.close()
	for i, model := range a.models {
		a.measured[i].tokens, a.measured[i].err = e.count(ctx, model, m.text)
	}
}

// open returns the endpoint of the provider a, whose credentials it has
// read, and with credentials.oauth2 obtained a token for, so that what is
// wrong with them is known before a model is counted.
func (m *meter) open(ctx context.Context, registry *upstreamcred.Registry, a *account) (*endpoint, error) {
	if a.signs() {
		return nil, errSigner
	}
	base, err := provider.ParseBaseURL(provider.BaseURL(a.spec))
	if err != nil {
		return nil, fmt.Errorf("its baseUrl %w", err)
	}
	values, err := m.secrets.table(ctx, a.secrets)
	if err != nil {
		return nil, err
	}
	e := &endpoint{clock: m.clock, dialect: a.spec.Dialect, base: base, credential: nothing, release: func() {}}
	if k := a.spec.Credentials; k != nil && k.APIKey != nil {
		v, _ := values.Get(secret.RefOf(k.APIKey.SecretRef))
		key, err := provider.Key(v.Reveal())
		if err != nil {
			return nil, errcode.Wrap(upstreamoauth2.CodeUpstreamAuth, err)
		}
		e.credential = func(context.Context) (string, string, error) {
			name, value := provider.KeyHeader(e.dialect, key)
			return name, value, nil
		}
	} else if k != nil && k.OAuth2 != nil {
		tokens, err := upstreamoauth2.Factory{Registry: registry, Guard: m.guard, TLS: m.tls}.
			Tokens(a.name, k.OAuth2, upstreamcred.Holder{Secrets: values})
		if err != nil {
			return nil, err
		}
		e.release = func() { _ = tokens.Close() }
		e.credential = func(ctx context.Context) (string, string, error) {
			value, err := tokens.Authorization(ctx)
			return "Authorization", value, err
		}
		if _, _, err := e.credential(ctx); err != nil {
			e.release()
			return nil, err
		}
	}
	e.client = m.guard.Client(egress.ClientOptions{TLS: m.tls, Destination: egress.Origin(base), MaxBodyBytes: maxAnswerBytes})
	return e, nil
}

// nothing is the credential of a provider without one.
func nothing(context.Context) (name, value string, err error) { return "", "", nil }

// endpoint is where one provider is called.
type endpoint struct {
	clock   clock.Clock
	dialect v1alpha1.AIDialect
	base    *url.URL
	// client reaches the origin of base alone and follows no redirect.
	client *http.Client
	// credential returns the header field that authenticates a call, without
	// a name for a provider that takes none.
	credential func(ctx context.Context) (name, value string, err error)
	// release gives back the hold on a token.
	release func()
}

// close ends the use of e.
func (e *endpoint) close() {
	e.client.CloseIdleConnections()
	e.release()
}

// operation is the call by which a dialect counts the tokens of a text.
type operation struct {
	// path is the escaped path of the API below the base URL.
	path string
	body map[string]any
	// member of the answer holds the count.
	member  string
	timeout time.Duration
}

// operationOf returns the call that has a provider of dialect d, whose base
// URL has the path basePath, count the tokens of text as a message to model
// (docs/architecture/06-ai-llm-gateway.md "Authoritative usage and
// estimates"). An ollama server has no call for it, but reports the input of
// a completion, which is capped at one token of output and refused, not cut,
// when it is longer than the context of the model
// (https://docs.ollama.com/api/chat, and truncate in
// https://github.com/ollama/ollama/blob/main/api/types.go).
func operationOf(d v1alpha1.AIDialect, basePath, model, text string) (operation, error) {
	message := []any{map[string]any{"role": "user", "content": text}}
	parts := []any{map[string]any{"text": text}}
	switch d {
	case v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectMistral:
		return operation{
			path: "/v1/responses/input_tokens", member: "input_tokens", timeout: countTimeout,
			body: map[string]any{"model": model, "input": text},
		}, nil
	case v1alpha1.AIDialectAnthropic:
		return operation{
			path: "/v1/messages/count_tokens", member: "input_tokens", timeout: countTimeout,
			body: map[string]any{"model": model, "messages": message},
		}, nil
	case v1alpha1.AIDialectGemini:
		version := "/v1beta"
		if versioned(basePath) {
			version = ""
		}
		return operation{
			path: version + "/models/" + url.PathEscape(model) + ":countTokens", member: "totalTokens", timeout: countTimeout,
			body: map[string]any{"contents": []any{map[string]any{"role": "user", "parts": parts}}},
		}, nil
	case v1alpha1.AIDialectBedrock:
		converse := map[string]any{"messages": []any{map[string]any{"role": "user", "content": parts}}}
		return operation{
			path: "/model/" + url.PathEscape(model) + "/count-tokens", member: "inputTokens", timeout: countTimeout,
			body: map[string]any{"input": map[string]any{"converse": converse}},
		}, nil
	case v1alpha1.AIDialectOllama:
		return operation{
			path: "/api/chat", member: "prompt_eval_count", timeout: completionTimeout,
			body: map[string]any{
				"model": model, "messages": message, "stream": false, "truncate": false,
				"options": map[string]any{"num_predict": 1},
			},
		}, nil
	default:
		return operation{}, fmt.Errorf("ruralz knows no count endpoint of dialect %s", d)
	}
}

// versioned reports whether a segment of path is the version of an API, such
// as v1 or v1beta1: the base URL of Gemini models on Vertex AI ends below
// one.
func versioned(path string) bool {
	const digits = "0123456789"
	return slices.ContainsFunc(strings.Split(path, "/"), func(segment string) bool {
		number, ok := strings.CutPrefix(segment, "v")
		stage := strings.TrimLeft(number, digits)
		return ok && stage != number && slices.Contains([]string{"", "alpha", "beta"}, strings.TrimRight(stage, digits))
	})
}

// request returns the request of op, whose URL keeps the path and the query
// of the base URL.
func (e *endpoint) request(ctx context.Context, op operation) (*http.Request, error) {
	body, err := json.Marshal(op.body)
	if err != nil {
		return nil, err
	}
	u := *e.base
	u.User, u.Fragment, u.RawFragment = nil, "", ""
	u.RawPath = strings.TrimRight(e.base.EscapedPath(), "/") + op.path
	if u.Path, err = url.PathUnescape(u.RawPath); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "ruralz/"+buildinfo.Get().Version)
	if e.dialect == v1alpha1.AIDialectAnthropic {
		req.Header.Set("Anthropic-Version", "2023-06-01")
	}
	name, value, err := e.credential(ctx)
	if err != nil {
		return nil, err
	}
	if name != "" {
		req.Header.Set(name, value)
	}
	return req, nil
}

// count has the provider count the tokens of text for model, with one call.
// An answer that comes once the call has ended is none, as one that a server
// ends when its client leaves may look whole. An error is a fixed text for
// each kind of failure: what a provider writes into an answer may repeat the
// text or the credential, and net/http repeats the URL.
func (e *endpoint) count(ctx context.Context, model, text string) (int64, error) {
	op, err := operationOf(e.dialect, e.base.Path, model, text)
	if err != nil {
		return 0, err
	}
	cctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	limit := e.clock.AfterFunc(op.timeout, func() {
		cancel(fmt.Errorf("no whole answer came within %s", command.FormatDuration(op.timeout)))
	})
	defer limit.Stop()
	req, err := e.request(cctx, op)
	if err != nil {
		return 0, causeOr(cctx, err)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return 0, causeOr(cctx, unanswered(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return 0, causeOr(cctx, refusal(resp.StatusCode))
	}
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, causeOr(cctx, unanswered(err))
	}
	if err := context.Cause(cctx); err != nil {
		return 0, err
	}
	return tokensIn(answer, op.member)
}

// causeOr returns why ctx ended, if it has, since err then only follows from
// it, else err.
func causeOr(ctx context.Context, err error) error {
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return err
}

// tokensIn returns the count that member of answer holds.
func tokensIn(answer []byte, member string) (int64, error) {
	v, _, err := jsonval.Decode(answer, jsonval.Options{})
	o, ok := v.(*jsonval.Object)
	if err != nil || !ok {
		return 0, errors.New("its answer is not a JSON object")
	}
	v, _ = o.Get(member)
	number, _ := v.(json.Number)
	tokens, err := strconv.ParseInt(string(number), 10, 64)
	if err != nil || tokens <= 0 || tokens > jsonval.MaxSafeInteger {
		return 0, fmt.Errorf("its answer has no %s above zero", member)
	}
	return tokens, nil
}

// refusal returns what an answer with status, another than 200, says about
// the count.
func refusal(status int) error {
	var why string
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		why = "the provider refuses the credentials, or their use for this model"
	case http.StatusNotFound:
		why = "the provider has no such model, or no count endpoint at this baseUrl"
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		why = "the provider has no such model, or cannot count this text for it"
	case http.StatusRequestEntityTooLarge:
		why = "the text is too long for the provider"
	case http.StatusPaymentRequired, http.StatusTooManyRequests:
		why = "a limit of the account is reached"
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		why = "the provider took too long"
	default:
		why = "the provider did not count"
		if status >= http.StatusInternalServerError {
			why = "the provider failed or has no capacity"
		}
	}
	return fmt.Errorf("%s (HTTP status %d)", why, status)
}

// unanswered returns why a call has no whole answer, from the error of
// net/http.
func unanswered(err error) error {
	var outer *url.Error
	if errors.As(err, &outer) {
		err = outer.Err
	}
	// The error of a connection that was never made names the address and
	// what the operating system or the resolver said, and nothing else.
	var op *net.OpError
	for e := err; errors.As(e, &op); e = op.Err {
		if op.Op == "dial" {
			return op
		}
	}
	var (
		authority x509.UnknownAuthorityError
		name      x509.HostnameError
		invalid   x509.CertificateInvalidError
		unproven  *tls.CertificateVerificationError
		record    tls.RecordHeaderError
		timeout   net.Error
	)
	switch {
	case errors.Is(err, egress.ErrDenied):
		return err
	case errors.Is(err, egress.ErrRedirect):
		return errors.New("the provider answered with a redirect, which is never followed")
	case errors.Is(err, egress.ErrBodyTooLarge):
		return errors.New("its answer is longer than 1 MiB")
	case errors.As(err, &authority):
		return errors.New("its certificate comes from no authority that this machine trusts")
	case errors.As(err, &name):
		return errors.New("its certificate is for another host name")
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		return errors.New("its certificate has expired or is not valid yet")
	case errors.As(err, &unproven):
		return errors.New("its certificate cannot be verified")
	case errors.Is(err, http.ErrSchemeMismatch), errors.As(err, &record):
		return errors.New("there is no TLS server at its baseUrl")
	case errors.As(err, &timeout) && timeout.Timeout():
		return errors.New("the connection took too long")
	default:
		return errors.New("the connection failed before a whole answer came")
	}
}
