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
// document comes back as a *ProblemError; one asking for step-up makes
// Call prompt for a TOTP code on a terminal and send the request again,
// else it exits 2.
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
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminauth"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
)

// Deadlines (targets).
const (
	// DefaultTimeout bounds a whole call.
	DefaultTimeout = 5 * time.Minute
	dialTimeout    = 10 * time.Second
	headerTimeout  = 30 * time.Second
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
	// Clock checks the validity of an https Control's certificate and
	// times a silent download; nil is clock.Real().
	Clock clock.Clock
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
	dialer := &net.Dialer{Timeout: dialTimeout}
	tr := &http.Transport{
		Proxy:                 nil,
		TLSClientConfig:       tlsCfg,
		ResponseHeaderTimeout: headerTimeout,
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
		prompt = terminalPrompt(o.Stderr)
	}
	return &Client{
		base: base, token: token, prompt: prompt, clk: clk,
		http: &http.Client{Transport: tr, Timeout: DefaultTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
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
}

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

// Call sends one request with a JSON body when in is not nil, decodes a
// 2xx JSON answer into out when out is not nil, and answers a step-up
// demand by prompting for a code and calling again once.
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

// call sends one request.
func (c *Client) call(ctx context.Context, method, path string, body []byte, totp string, out any) error {
	u := *c.base
	u.Path = strings.TrimSuffix(u.Path, "/") + path
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if totp != "" {
		req.Header.Set(headerTOTP, totp)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if errors.Is(err, errCleartext) {
			return command.NoResultf("%v", err)
		}
		return command.NoResultf("%s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return command.NoResultf("%s %s: %w", method, path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		pe := &ProblemError{Status: resp.StatusCode}
		if json.Unmarshal(b, pe) != nil || pe.Code == "" {
			return command.NoResultf("%s %s: HTTP %d", method, path, resp.StatusCode)
		}
		return command.NoResult(pe)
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
// silent for DefaultTimeout fails, and so does one the server breaks off.
// It returns the answer's headers.
func (c *Client) Download(ctx context.Context, method, path string, w io.Writer) (http.Header, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	u := *c.base
	u.Path = strings.TrimSuffix(u.Path, "/") + path
	req, err := http.NewRequestWithContext(ctx, method, u.String(), http.NoBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	stream := &http.Client{Transport: c.http.Transport, CheckRedirect: c.http.CheckRedirect}
	resp, err := stream.Do(req)
	if err != nil {
		if errors.Is(err, errCleartext) {
			return nil, command.NoResultf("%v", err)
		}
		return nil, command.NoResultf("%s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
		pe := &ProblemError{Status: resp.StatusCode}
		if json.Unmarshal(b, pe) != nil || pe.Code == "" {
			return nil, command.NoResultf("%s %s: HTTP %d", method, path, resp.StatusCode)
		}
		return nil, command.NoResult(pe)
	}
	idle := c.clk.AfterFunc(DefaultTimeout, func() { cancel(errSilent) })
	defer idle.Stop()
	if _, err := io.Copy(w, &idleReader{r: resp.Body, idle: idle}); err != nil {
		if cause := context.Cause(ctx); cause != nil {
			err = cause
		}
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

// terminalPrompt reads a line from a terminal standard input, after
// writing the prompt to stderr; anything else refuses.
func terminalPrompt(stderr io.Writer) func(context.Context, string) (string, error) {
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
