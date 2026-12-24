// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package restclient is the ruralz CLI's client of Ruralz Control's REST
// API on 8090 (docs/reference/01-cli-and-api-surface.md "REST API on
// 8090" and "API authentication"): --control names the base URL and
// --token-file the API token, a file under the Node's token rule read
// before any request. The client never sends the token in cleartext
// beyond loopback: over http it tests the connected peer and refuses any
// other before sending a byte. An https Control is verified against the
// system roots plus --ca-file. Proxy variables are ignored. A problem
// document comes back as a *ProblemError, which --output json prints; one
// asking for step-up makes Call prompt for a TOTP code on a terminal and
// send the request again, else it exits 2. Temporary tells a failure that
// passes by itself from the others.
package restclient

import (
	"bufio"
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
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminauth"
	"github.com/ravindu-rev/ruralz/internal/buildinfo"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
)

// Deadlines (targets).
const (
	// DefaultTimeout bounds a whole call.
	DefaultTimeout = 5 * time.Minute
	dialTimeout    = 10 * time.Second
	// DefaultAnswerTimeout bounds how long an answer takes to begin.
	DefaultAnswerTimeout = 30 * time.Second
	// maxBody bounds an answer.
	maxBody = 16 << 20
)

// headerTOTP carries a step-up code.
const headerTOTP = "X-Ruralz-TOTP"

// Config addresses and authenticates one Ruralz Control.
type Config struct {
	// URL is --control, the REST API base.
	URL string
	// TokenFile is --token-file, the API token.
	TokenFile string
	// CAFile is --ca-file, extra trust anchors for https.
	CAFile string
}

// Options are the client's dependencies.
type Options struct {
	// Prompt asks the operator for a step-up TOTP code; nil prompts on a
	// terminal standard input, else refuses.
	Prompt func(ctx context.Context, prompt string) (string, error)
	// Stderr receives the prompt; nil discards it.
	Stderr io.Writer
	// Clock checks the validity of an https Control's certificate, times a
	// call and a silent download and reads a Retry-After date; nil is
	// clock.Real().
	Clock clock.Clock
	// AnswerTimeout bounds how long an answer takes to begin; zero is
	// DefaultAnswerTimeout. A call that has Ruralz Control work first, such
	// as a push it renders, needs more.
	AnswerTimeout time.Duration
}

// Client calls one Ruralz Control.
type Client struct {
	base   *url.URL
	token  string
	http   *http.Client
	prompt func(ctx context.Context, prompt string) (string, error)
	clk    clock.Clock
}

// New checks cfg and reads the token; nothing is sent yet. A bad URL, CA
// file or token file exits 2.
func New(cfg Config, o Options) (*Client, error) {
	if cfg.URL == "" {
		return nil, command.Usagef("--control is required")
	}
	base, err := url.Parse(cfg.URL)
	if err != nil || (base.Scheme != "https" && base.Scheme != "http") || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return nil, command.Usagef("--control %s: an http or https URL with a host and no user, query or fragment", cfg.URL)
	}
	if cfg.TokenFile == "" {
		return nil, command.Usagef("--token-file is required")
	}
	token, err := adminauth.ReadToken(cfg.TokenFile)
	if err != nil {
		return nil, command.NoResultf("--token-file %s: %w", cfg.TokenFile, err)
	}
	roots, err := x509.SystemCertPool()
	if err != nil || roots == nil {
		roots = x509.NewCertPool()
	}
	if cfg.CAFile != "" {
		pem, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, command.NoResultf("--ca-file: %w", err)
		}
		if !roots.AppendCertsFromPEM(pem) {
			return nil, command.NoResultf("--ca-file %s holds no PEM certificate", cfg.CAFile)
		}
	}
	tlsCfg := tlsconf.Client(roots)
	tlsCfg.MinVersion = tls.VersionTLS13
	clk := o.Clock
	if clk == nil {
		clk = clock.Real()
	}
	tlsCfg.Time = clk.Now
	cleartext := base.Scheme == "http"
	answer := o.AnswerTimeout
	if answer == 0 {
		answer = DefaultAnswerTimeout
	}
	dialer := &net.Dialer{Timeout: dialTimeout}
	tr := &http.Transport{
		Proxy:                 nil,
		TLSClientConfig:       tlsCfg,
		ResponseHeaderTimeout: answer,
		DisableKeepAlives:     true,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			if cleartext && !adminauth.Loopback(conn.RemoteAddr().String()) {
				_ = conn.Close()
				return nil, fmt.Errorf("%w: %s is not a loopback peer, and http would send the token in cleartext", errCleartext, conn.RemoteAddr())
			}
			return conn, nil
		},
	}
	prompt := o.Prompt
	if prompt == nil {
		prompt = TerminalPrompt(o.Stderr)
	}
	return &Client{
		base: base, token: token, prompt: prompt, clk: clk,
		http: &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}, nil
}

// errCleartext reports a token refused over cleartext.
var errCleartext = errors.New("restclient: cleartext beyond loopback")

// ProblemError is a problem document the API answered.
type ProblemError struct {
	Status int    `json:"status"`
	Code   string `json:"code"`
	Detail string `json:"detail"`
	StepUp bool   `json:"stepUp"`
	// Diagnostics are the findings of a Bundle Ruralz Control refused, a
	// JSON array in the form of ruralz bundle validate --output json.
	Diagnostics json.RawMessage `json:"diagnostics"`
	// Rollout is the ID of the revert that RZ-CP-006 holds for an approval.
	Rollout string `json:"rollout"`
	// RetryAfter is how long the answer asks to wait before the next
	// request, zero when it does not.
	RetryAfter time.Duration `json:"-"`

	doc []byte
}

var _ command.ProblemDocument = (*ProblemError)(nil)

// ProblemJSON returns the document as received, which --output json prints.
func (e *ProblemError) ProblemJSON() []byte { return e.doc }

// Error names the code once: the API's detail begins with it when the
// error it words does.
func (e *ProblemError) Error() string {
	detail := command.Printable(e.Detail)
	switch {
	case detail == "":
		return fmt.Sprintf("%s (HTTP %d)", e.Code, e.Status)
	case strings.HasPrefix(detail, e.Code+": "):
		return detail
	default:
		return e.Code + ": " + detail
	}
}

// temporaryError is a failure that may pass by itself: the request reached
// no replica, or a proxy before the replicas found none.
type temporaryError struct{ error }

func (e temporaryError) Unwrap() error { return e.error }

// Codes that answer for the moment of a request, not for what it asks.
const (
	codeNoLeader   = "RZ-CP-004"
	codeOverloaded = "RZ-CP-010"
)

// Temporary reports whether err may pass without anyone acting: no replica
// answered, the deployment has no leader just now (RZ-CP-004), or the
// replica sheds load (RZ-CP-010), which says when to try again with
// ProblemError.RetryAfter. A caller that waits for something keeps asking
// after such an error.
func Temporary(err error) bool {
	if pe, ok := errors.AsType[*ProblemError](err); ok {
		return pe.Code == codeNoLeader || pe.Code == codeOverloaded
	}
	_, ok := errors.AsType[temporaryError](err)
	return ok
}

// refusal returns the error of an answer that is no success, whose body is
// b: its problem document, or its status when it holds none.
func (c *Client) refusal(method, path string, resp *http.Response, b []byte) error {
	pe := &ProblemError{Status: resp.StatusCode}
	if json.Unmarshal(b, pe) == nil && pe.Code != "" {
		pe.RetryAfter, pe.doc = c.retryAfter(resp.Header), b
		return command.NoResult(pe)
	}
	err := fmt.Errorf("%s %s: HTTP %d", method, path, resp.StatusCode)
	switch resp.StatusCode {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return command.NoResult(temporaryError{err})
	default:
		return command.NoResult(err)
	}
}

// retryAfter reads the Retry-After header, seconds or a date; zero without
// one.
func (c *Client) retryAfter(h http.Header) time.Duration {
	v := h.Get("Retry-After")
	if s, err := strconv.ParseUint(v, 10, 31); err == nil {
		return time.Duration(s) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(0, t.Sub(c.clk.Now()))
	}
	return 0
}

// Call sends one request with a JSON body when in is not nil, decodes a
// 2xx JSON answer into out when out is not nil, and answers a step-up
// demand by prompting for a code and calling again once. path is escaped
// and may hold a query.
func (c *Client) Call(ctx context.Context, method, path string, in, out any) error {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return err
		}
	}
	err := c.call(ctx, method, path, body, "", out)
	var pe *ProblemError
	if !errors.As(err, &pe) || !pe.StepUp {
		return err
	}
	code, perr := c.prompt(ctx, "TOTP code: ")
	if perr != nil {
		return command.NoResultf("%s needs step-up TOTP: %v", path, perr)
	}
	return c.call(ctx, method, path, body, strings.TrimSpace(code), out)
}

// request returns a request to path, which is escaped and may hold a query,
// below --control, with the token and the CLI's name and version, which the
// request's span in Ruralz Control holds.
func (c *Client) request(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	u := *c.base
	path, u.RawQuery, _ = strings.Cut(path, "?")
	u.RawPath = strings.TrimSuffix(u.EscapedPath(), "/") + path
	var err error
	if u.Path, err = url.PathUnescape(u.RawPath); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("User-Agent", "ruralz/"+buildinfo.Get().Version)
	return req, nil
}

// unanswered returns the error of a request without an answer.
func unanswered(ctx context.Context, method, path string, err error) error {
	switch {
	case errors.Is(err, errCleartext):
		return command.NoResultf("%v", err)
	case ctx.Err() != nil:
		return command.NoResultf("%s %s: %w", method, path, err)
	default:
		return command.NoResult(temporaryError{fmt.Errorf("%s %s: %w", method, path, err)})
	}
}

// errUnfinished reports a call without a whole answer after DefaultTimeout.
var errUnfinished = fmt.Errorf("no whole answer within %v", DefaultTimeout)

// call sends one request and reads its answer, within DefaultTimeout. An
// answer that comes once the call has ended is none: a server that sees its
// client leave may end the answer there as if it were whole, or answer
// with an empty 200, which would look like a success.
func (c *Client) call(ctx context.Context, method, path string, body []byte, totp string, out any) error {
	cctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	limit := c.clk.AfterFunc(DefaultTimeout, func() { cancel(errUnfinished) })
	defer limit.Stop()
	req, err := c.request(cctx, method, path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if totp != "" {
		req.Header.Set(headerTOTP, totp)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return unanswered(ctx, method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err == nil {
		err = context.Cause(cctx)
	}
	if err != nil {
		return unanswered(ctx, method, path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return c.refusal(method, path, resp, b)
	}
	if len(b) > maxBody {
		return command.NoResultf("%s %s: the answer is longer than %d bytes", method, path, maxBody)
	}
	if out != nil && len(b) > 0 {
		if err := json.Unmarshal(b, out); err != nil {
			return command.NoResultf("%s %s: the answer: %w", method, path, err)
		}
	}
	return nil
}

// Download sends one request without a body and streams a 2xx answer
// into w, however long it takes while bytes keep arriving: an answer
// silent for DefaultTimeout fails, and so does one the server breaks off
// and one whose end comes once ctx has ended, which may only look whole
// (call). It returns the answer's headers.
func (c *Client) Download(ctx context.Context, method, path string, w io.Writer) (http.Header, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	req, err := c.request(ctx, method, path, http.NoBody)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, unanswered(ctx, method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
		return nil, c.refusal(method, path, resp, b)
	}
	idle := c.clk.AfterFunc(DefaultTimeout, func() { cancel(errSilent) })
	defer idle.Stop()
	_, err = io.Copy(w, &idleReader{r: resp.Body, idle: idle})
	if cause := context.Cause(ctx); cause != nil {
		err = cause
	}
	if err != nil {
		return nil, command.NoResultf("%s %s: the answer broke off: %w", method, path, err)
	}
	return resp.Header, nil
}

// errSilent reports a download silent for DefaultTimeout.
var errSilent = fmt.Errorf("no byte arrived for %v", DefaultTimeout)

// idleReader restarts its timer on every read that returns bytes.
type idleReader struct {
	r    io.Reader
	idle clock.Timer
}

func (r *idleReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 {
		r.idle.Reset(DefaultTimeout)
	}
	return n, err
}

// TerminalPrompt returns a function that asks a person for a line: it writes
// a prompt to stderr and reads standard input, and refuses when that is no
// terminal.
func TerminalPrompt(stderr io.Writer) func(ctx context.Context, prompt string) (string, error) {
	return func(_ context.Context, prompt string) (string, error) {
		if !command.IsTerminal(os.Stdin) {
			return "", errors.New("standard input is not a terminal")
		}
		if stderr != nil {
			_, _ = io.WriteString(stderr, prompt)
		}
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && line == "" {
			return "", err
		}
		return line, nil
	}
}
