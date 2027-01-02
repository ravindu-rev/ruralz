// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/brokermsg"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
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

// addresses are where the cases go: to the URL of --target, or to the listeners of the
// ruralzd launched on --bundle, each nil when no case needs it.
type addresses struct {
	// plain takes the cases without tls and secure those with it. The path of a
	// case joins the target's own.
	plain, secure *url.URL
	// mqtt and mqtts take the mqtt cases in the same way, which go through no
	// proxy.
	mqtt, mqtts *url.URL
}

// deliverer hands m to its event source in the launched ruralzd and calls tell for each line
// of the answer. It returns nil only after a line that says what became of m. Once ctx ends
// the event source gets the message back.
type deliverer func(ctx context.Context, m *adminapi.TestMessage, tell func(adminapi.TestOutcome)) error

// target is where cases are sent, and how.
type target struct {
	addresses
	// deliver takes the messages of the message cases.
	deliver deliverer
	// proxy returns the proxy of a request, nil for none; a nil proxy uses
	// none.
	proxy proxyFunc
	clock clock.Clock
	// rand names the devices of the mqtt cases.
	rand io.Reader
	// pinned holds the descriptor sets that the Bundle's Upstreams pin, for
	// the gRPC cases that name none.
	pinned []pinnedSet
	// held is maxHeld, which tests lower.
	held int64
	// clients are those of the cases without tls, by protocol.
	clients map[protocol]*client
}

// newTarget returns the target at a, reached without a proxy. A nil random is
// crypto/rand.Reader.
func newTarget(a addresses, clk clock.Clock, random io.Reader) *target {
	if random == nil {
		random = rand.Reader
	}
	return &target{addresses: a, clock: clk, rand: random, held: maxHeld, clients: map[protocol]*client{}}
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
	// device is what an mqtt case sends, and where to.
	device *deviceSession
	// message is what a message case sends, and deliver takes it.
	message *adminapi.TestMessage
	deliver deliverer
	// secrets are the values that the case reads from files, and a password.
	secrets secrets
}

// prepare reads the files of c, encodes its request and chooses its client.
// The request URL is the case path joined with the target's path, and a json
// body sets Content-Type: application/json unless a header sets it.
func (t *target) prepare(ctx context.Context, c *testCase) (*prepared, error) {
	switch c.protocol {
	case protocolMQTT:
		return t.prepareDevice(c)
	case protocolMessage:
		return t.prepareMessage(c)
	case protocolHTTP, protocolSSE, protocolGRPC, protocolWebSocket:
	}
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
	if c.protocol == protocolGRPC {
		if err := p.encode(ctx, t.pinned); err != nil {
			return nil, err
		}
	} else if p.body, err = p.payload(); err != nil {
		return nil, err
	}
	if c.req.hasJSON && p.header.Get("Content-Type") == "" {
		p.header.Set("Content-Type", "application/json")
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

// fields sets the request's headers; a host header sets the Host field.
func (p *prepared) fields() error {
	headers, err := p.values()
	if err != nil {
		return err
	}
	for _, h := range headers {
		if strings.EqualFold(h.name, "host") {
			p.host = h.value
			continue
		}
		p.header.Add(canonical(h), h.value)
	}
	return nil
}

// values returns the headers of the request, those from files with their content.
func (p *prepared) values() ([]header, error) {
	out := make([]header, 0, len(p.req.headers))
	for _, h := range p.req.headers {
		v, err := p.content(&h, "header "+h.name)
		if err != nil {
			return nil, err
		}
		out = append(out, header{name: h.name, value: v})
	}
	return out, nil
}

// messageFields returns the headers of the request as those of a message of protocol, and its
// property Content Type where the protocol has one, empty for none. A json value sets the
// content type unless a header does.
func (p *prepared) messageFields(protocol v1alpha1.UpstreamProtocol) (headers []header, typ string, err error) {
	values, err := p.values()
	if err != nil {
		return nil, "", err
	}
	if p.req.hasJSON && !slices.ContainsFunc(values, func(h header) bool { return strings.EqualFold(h.name, contentType) }) {
		values = append(values, header{name: contentType, value: "application/json"})
	}
	for _, h := range values {
		if err := brokermsg.CheckHeader(protocol, h.name, h.value); err != nil {
			return nil, "", fmt.Errorf("header %s: %w", h.name, err)
		}
		if protocol == v1alpha1.UpstreamProtocolMQTT && strings.EqualFold(h.name, contentType) {
			typ = h.value
			continue
		}
		headers = append(headers, h)
	}
	return headers, typ, nil
}

// content returns the value of h, which messages call what. One from a file is read
// without one final newline, and is a secret from then on.
func (p *prepared) content(h *header, what string) (string, error) {
	if h.file == nil {
		return h.value, nil
	}
	b, err := h.file.read()
	if err != nil {
		return "", fmt.Errorf("%s: %w", what, err)
	}
	v := string(bytes.TrimSuffix(bytes.TrimSuffix(b, []byte("\n")), []byte("\r")))
	p.secrets = p.secrets.with(h.name, v, h.file)
	return v, nil
}

// payload returns the body of the request, in JSON for one that json gives.
func (p *prepared) payload() ([]byte, error) {
	switch {
	case p.req.body != nil:
		return []byte(*p.req.body), nil
	case p.req.hasJSON:
		b, err := encodeJSON(p.req.json)
		if err != nil {
			return nil, fmt.Errorf("request json: %w", err)
		}
		return b, nil
	default:
		return nil, nil
	}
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
	case protocolMQTT:
		return p.exchangeMQTT(ctx)
	case protocolMessage:
		return p.hand(ctx)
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
