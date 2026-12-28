// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/clock"
)

// RequestTimeout bounds each run of a case: its request and response, or its
// whole gRPC call, event stream or WebSocket session: 30 s (target).
const RequestTimeout = 30 * time.Second

// maxHeld is how much of what a target sends a case holds at a time: one
// response body, one event of a stream, the expected messages of one gRPC
// call, or the messages of a WebSocket session that no step has awaited yet.
// A file that a case names is no larger. It is 64 MiB (target).
const maxHeld = 64 << 20

// Errors of what a target sends.
var (
	// errTimeout ends the context of a run after RequestTimeout.
	errTimeout = errors.New("the case ran out of time")
	// errTooLarge reports more bytes than a case holds.
	errTooLarge = errors.New("larger than a case holds")
)

// target is where cases are sent, and how.
type target struct {
	// plain takes the cases without tls and secure those with it: both the
	// URL of --target, or two listeners of the ruralzd launched on --bundle,
	// each nil when no case needs it. The path of a case joins the target's
	// own.
	plain, secure *url.URL
	// proxy returns the proxy of a request, nil for none; a nil proxy uses
	// none.
	proxy proxyFunc
	clock clock.Clock
	// pinned holds the descriptor sets that the Bundle's Upstreams pin, for
	// the gRPC cases that name none.
	pinned []pinnedSet
	// held is maxHeld, which tests lower.
	held int64
	// clients are those of the cases without tls, by protocol.
	clients map[protocol]*client
}

// newTarget returns the target of the cases without tls and of those with it,
// reached without a proxy.
func newTarget(plain, secure *url.URL, clk clock.Clock) *target {
	return &target{plain: plain, secure: secure, clock: clk, held: maxHeld, clients: map[protocol]*client{}}
}

// close ends the connections of the target's clients, which send nothing
// after it.
func (t *target) close() {
	for _, c := range t.clients {
		c.close()
	}
}

// result is one case's outcome.
type result struct {
	File     string   `json:"file"`
	Name     string   `json:"name"`
	Case     string   `json:"case"`
	Passed   bool     `json:"passed"`
	Failures []string `json:"failures"`
	// Revision and TestDigest are set with --bundle.
	Revision   string `json:"revision,omitempty"`
	TestDigest string `json:"testDigest,omitempty"`
}

// run sends the cases of files one at a time, in file and case order,
// and reports each; it returns the number of failed cases.
func (t *target) run(ctx context.Context, files []*caseFile, report func(result) error) (int, error) {
	defer t.close()
	failed := 0
	for _, f := range files {
		for _, c := range f.cases {
			if err := ctx.Err(); err != nil {
				return failed, err
			}
			fails := t.runCase(ctx, c)
			if ctx.Err() != nil {
				return failed, ctx.Err()
			}
			if len(fails) > 0 {
				failed++
			}
			if err := report(result{File: f.path, Name: f.name, Case: c.name, Passed: len(fails) == 0, Failures: fails}); err != nil {
				return failed, err
			}
		}
	}
	return failed, nil
}

// runCase runs c as often as it repeats, and returns the failures of the
// first run that does not meet its expectations, each naming the run of a
// case with repeat; none when every run met them. What the case reads from
// files is read once, before its first run.
func (t *target) runCase(ctx context.Context, c *testCase) []string {
	p, err := t.prepare(ctx, c)
	if err != nil {
		return []string{err.Error()}
	}
	defer p.close()
	for run := 1; run <= c.repeat; run++ {
		fails := p.once(ctx)
		if len(fails) == 0 && ctx.Err() == nil {
			continue
		}
		if c.repeat > 1 {
			for i, f := range fails {
				fails[i] = fmt.Sprintf("run %d of %d: %s", run, c.repeat, f)
			}
		}
		return fails
	}
	return nil
}

// prepared is a case ready to run: its files read, its messages encoded and
// its client chosen. Every run of it sends the same.
type prepared struct {
	*testCase
	clock clock.Clock
	held  int64
	// client sends the case's requests, and own reports that no other case
	// uses it.
	client *client
	own    bool
	url    *url.URL
	// host is the host header's value; "" sends the URL's host.
	host   string
	header http.Header
	body   []byte
	// method is the method of a gRPC case that sends or expects messages, and
	// expected are the messages it expects, in the form in which method returns
	// those that come back.
	method   *method
	expected []any
	// secrets are the values that the case reads from files.
	secrets secrets
}

// prepare reads the files of c, encodes its request and chooses its client.
// The request URL is the case path joined with the target's path, and a json
// body sets Content-Type: application/json unless a header sets it.
func (t *target) prepare(ctx context.Context, c *testCase) (*prepared, error) {
	base := t.plain
	if c.tls != nil {
		base = t.secure
	}
	u, err := url.Parse(strings.TrimSuffix(base.String(), "/") + c.req.path)
	if err != nil {
		// The error's own text repeats the URL, and with it a password of
		// the target's.
		if ue, ok := errors.AsType[*url.Error](err); ok {
			err = ue.Err
		}
		return nil, fmt.Errorf("path %q does not form a URL: %w", c.req.path, err)
	}
	p := &prepared{testCase: c, clock: t.clock, held: t.held, url: u, header: http.Header{}}
	if err := p.fields(); err != nil {
		return nil, err
	}
	switch {
	case c.protocol == protocolGRPC:
		if err := p.encode(ctx, t.pinned); err != nil {
			return nil, err
		}
	case c.req.body != nil:
		p.body = []byte(*c.req.body)
	case c.req.hasJSON:
		if p.body, err = encodeJSON(c.req.json); err != nil {
			return nil, fmt.Errorf("request json: %w", err)
		}
		if p.header.Get("Content-Type") == "" {
			p.header.Set("Content-Type", "application/json")
		}
	}
	if err := p.connect(t, base); err != nil {
		return nil, err
	}
	return p, nil
}

// close ends the connections of a client that the case has for itself.
func (p *prepared) close() {
	if p.own {
		p.client.close()
	}
}

// fields sets the request's headers: a host header sets the Host field, and
// a {file: PATH} value is read without one final newline.
func (p *prepared) fields() error {
	for _, h := range p.req.headers {
		v := h.value
		if h.file != nil {
			b, err := h.file.read()
			if err != nil {
				return fmt.Errorf("header %s: %w", h.name, err)
			}
			v = string(bytes.TrimSuffix(bytes.TrimSuffix(b, []byte("\n")), []byte("\r")))
			p.secrets = p.secrets.with(h.name, v, h.file)
		}
		if strings.EqualFold(h.name, "host") {
			p.host = v
			continue
		}
		p.header.Add(canonical(h), v)
	}
	return nil
}

// read returns the content of f, a regular file no larger than maxHeld. It
// goes through an os.Root, so neither .. nor a symbolic link reaches a file
// outside the case file's directory.
func (f *localFile) read() ([]byte, error) {
	root, err := os.OpenRoot(f.dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return readRegular(root, f.name, f.text, maxHeld)
}

// readRegular returns the content of name, a regular file of at most limit
// bytes under root, which messages call shown. Nothing else is opened: a
// named pipe would hold the command until something writes to it.
func readRegular(root *os.Root, name, shown string, limit int64) ([]byte, error) {
	fi, err := root.Stat(name)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is no regular file", shown)
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := readAll(f, limit)
	if errors.Is(err, errTooLarge) {
		return nil, fmt.Errorf("%s is larger than %s", shown, formatSize(limit))
	}
	return b, err
}

// readAll reads r to its end; more than limit bytes are errTooLarge.
func readAll(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, errTooLarge
	}
	return b, nil
}

// formatSize returns n bytes as messages show them: 64 MiB.
func formatSize(n int64) string {
	if n >= 1<<20 && n%(1<<20) == 0 {
		return strconv.FormatInt(n>>20, 10) + " MiB"
	}
	return strconv.FormatInt(n, 10) + " bytes"
}

// once runs the case one time within RequestTimeout, and returns how it
// failed; nothing when it met every expectation. What comes once the time is
// up never meets one: a server that sees its client leave may answer with an
// empty 200, or end a body as if it were whole.
func (p *prepared) once(ctx context.Context) []string {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	limit := p.clock.AfterFunc(RequestTimeout, func() { cancel(errTimeout) })
	defer limit.Stop()
	switch p.protocol {
	case protocolSSE:
		return p.stream(ctx)
	case protocolGRPC:
		return p.call(ctx)
	case protocolWebSocket:
		return p.session(ctx)
	default:
		return p.exchange(ctx)
	}
}

// ended returns why ctx ended, or nil while it lasts: a client that has read
// something checks it before it takes what it read.
func ended(ctx context.Context) error {
	if ctx.Err() == nil {
		return nil
	}
	return context.Cause(ctx)
}

// timedOut reports a run that RequestTimeout ended.
func timedOut(ctx context.Context) bool { return errors.Is(context.Cause(ctx), errTimeout) }

// bound is RequestTimeout as messages show it.
func bound() string { return command.FormatDuration(RequestTimeout) }

// exchange runs an http case: it sends the request and checks the status,
// the headers and the body of its response. Redirects are never followed.
func (p *prepared) exchange(ctx context.Context) []string {
	resp, fails := p.send(ctx, p.req.method)
	if resp == nil {
		return fails
	}
	defer func() { _ = resp.Body.Close() }()
	fails = p.checkHead(resp)
	if !p.exp.hasJSON && p.exp.bodyContains == nil {
		return fails
	}
	body, err := readAll(resp.Body, p.held)
	if err == nil {
		err = ended(ctx)
	}
	switch {
	case err == nil:
		return append(fails, p.checkBody(body)...)
	case errors.Is(err, errTooLarge):
		return append(fails, "the response body is larger than "+formatSize(p.held))
	case timedOut(ctx):
		return append(fails, "the response body did not end within "+bound())
	default:
		return append(fails, "reading the response body failed: "+p.secrets.hide(err.Error()))
	}
}

// send sends the case's request with method, and returns its response or why
// there is none.
func (p *prepared) send(ctx context.Context, method string) (*http.Response, []string) {
	req, err := http.NewRequestWithContext(ctx, method, p.url.String(), bytes.NewReader(p.body))
	if err != nil {
		return nil, []string{"request failed: " + p.secrets.hide(err.Error())}
	}
	if p.host != "" {
		req.Host = p.host
	}
	req.Header = p.header.Clone()
	if p.protocol == protocolGRPC {
		// A call is a stream of messages: it declares no length, and one
		// without a message still ends with a DATA frame of its own.
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(p.body)), nil }
		req.Body, _ = req.GetBody()
		req.ContentLength = -1
	}
	resp, err := p.client.Do(req)
	if err == nil {
		if err = ended(ctx); err != nil {
			_ = resp.Body.Close()
		}
	}
	if err != nil {
		return nil, []string{p.unanswered(ctx, err)}
	}
	return resp, nil
}

// unanswered is the failure of a request without a response.
func (p *prepared) unanswered(ctx context.Context, err error) string {
	switch {
	case timedOut(ctx):
		return "no response within " + bound()
	case p.client.conns.http1.Swap(false):
		return withoutHTTP2("HTTP/1.1")
	default:
		return "request failed: " + p.secrets.hide(err.Error())
	}
}
