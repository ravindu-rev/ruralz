// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package mockai is the AI provider mock
// (docs/engineering/03-testing-and-quality-strategy.md "AI provider mock"):
// an HTTP server on loopback that speaks the wire format of one AIProvider
// dialect as its provider documents it, over TLS from testkit/pki or, for
// unit tests, in cleartext. It serves, streamed and whole, every API that
// docs/architecture/06-ai-llm-gateway.md "Native APIs, caps and events"
// lists for the dialect, and the endpoints that Ruralz calls on its own
// account: embeddings, moderation, token counts and the model list.
//
// The test drives it. An Answer programs what a call gets: its content piece
// by piece, why it ends, its usage and where that stands, an error status,
// one fault in the middle, and gates that hold it at a Position until the
// test opens them. Enqueue, SetModel and SetAnswer hand answers to calls;
// a call without one gets a short text. Nothing reads a clock and nothing is
// random: timestamps and latencies are constants, IDs are numbered,
// embeddings are made from their text.
//
// The mock is strict where a mistake of the Node would otherwise pass. A
// call needs exactly the credential of its account and may carry no other
// credential, wherever a client put it; it needs the fields its provider
// requires, and with mistral no field that provider does not know, nor with
// bedrock a header field of InvokeModel that the operation does not have; it
// names only models and stored state the account has, and under
// Config.Account brings back only reasoning that the account has signed, by
// the rules of its provider. Every refusal has the form of the dialect, and
// Call.Problem gives its reason. The mock does not hold
// an answer to the output cap of its call, since an overlong answer is one a
// Node has to cut.
//
// Every call is logged with its header and body as received, how it
// authenticated and how its answer ended, in a bounded log. WaitCalls,
// WaitEnded and Gate.Wait let a test wait for the mock without a clock.
//
// Goroutines: the http.Server's serve loop and its per-connection
// goroutines, owned by the Server; Close, or the end of the Start context,
// closes the listener and every connection, ends the answers held at gates,
// and waits for the serve loop and every handler.
package mockai

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Defaults and bounds.
const (
	// DefaultLogSize is the capacity of the call log.
	DefaultLogSize = 1024
	// DefaultMaxLoggedBody bounds the body bytes kept per logged call.
	DefaultMaxLoggedBody = 1 << 20
	// maxBody bounds the body of a call.
	maxBody = 64 << 20
	// readHeaderTimeout bounds reading request headers.
	readHeaderTimeout = 10 * time.Second
)

// ErrClosed is returned by WaitCalls and WaitEnded when the Server closed
// before enough calls arrived or ended.
var ErrClosed = errors.New("mockai: closed")

// Config configures a Server.
type Config struct {
	// Dialect is the wire format the mock speaks.
	Dialect v1alpha1.AIDialect
	// Listen is the listen address; default "127.0.0.1:0".
	Listen string
	// TLS, when set, serves HTTPS with this configuration (ALPN h2 and
	// http/1.1), which a Node needs of a baseUrl. nil serves cleartext
	// HTTP/1.1.
	TLS *tls.Config
	// Prefix is a base path below which every endpoint lies and which URL
	// ends in, such as the project and location of Vertex AI. It starts with
	// a slash and ends without one. With a Prefix, gemini needs no version
	// segment.
	Prefix string
	// Credentials are what the account takes. Only ollama does without.
	Credentials Credentials
	// Account names the account in what signs its reasoning. One that has a name
	// takes back only reasoning that it has signed itself; one without gives the
	// same signature to all of it, and checks none.
	Account string
	// Models are the provider models of the account, which its model list
	// names; a call of another one fails as UnknownModel. Without any, every
	// model exists and the list names mock-model.
	Models []string
	// Count counts the tokens of one text of a prompt, for the usage of an
	// Answer without one and for the count endpoint; default the number of its
	// words. It is called concurrently.
	Count func(text string) int64
	// LogSize is the capacity of the call log (a ring that keeps the newest);
	// 0 means DefaultLogSize, a negative value keeps no call.
	LogSize int
	// MaxLoggedBody bounds the body bytes kept per logged call; 0 means
	// DefaultMaxLoggedBody, negative keeps none.
	MaxLoggedBody int
}

// Server is a running AI provider mock.
type Server struct {
	cfg     Config
	addr    string
	srv     *http.Server
	script  *script
	log     *callLog
	closing chan struct{} // closed when Close starts
	drained chan struct{} // closed when Close has ended every handler

	mu        sync.Mutex // guards closed, stopAfter and handler admission
	closed    bool
	stopAfter func() bool
	handlers  sync.WaitGroup
	serveDone chan struct{}
	closeOnce sync.Once
}

// Start listens on c.Listen and serves until Close is called or ctx ends.
func Start(ctx context.Context, c Config) (*Server, error) {
	if generating(c.Dialect) == nil {
		return nil, fmt.Errorf("mockai: unknown dialect %q", c.Dialect)
	}
	if err := c.Credentials.validate(c.Dialect); err != nil {
		return nil, fmt.Errorf("mockai: %w", err)
	}
	if c.Prefix != "" && (!strings.HasPrefix(c.Prefix, "/") || strings.HasSuffix(c.Prefix, "/")) {
		return nil, fmt.Errorf("mockai: the Prefix %q does not start with a slash, or ends in one", c.Prefix)
	}
	if c.Listen == "" {
		c.Listen = "127.0.0.1:0"
	}
	if c.LogSize == 0 {
		c.LogSize = DefaultLogSize
	}
	if c.MaxLoggedBody == 0 {
		c.MaxLoggedBody = DefaultMaxLoggedBody
	}
	if c.Count == nil {
		c.Count = func(text string) int64 { return int64(len(strings.Fields(text))) }
	}
	c.Models = slices.Clone(c.Models)
	if c.TLS != nil {
		c.TLS = c.TLS.Clone()
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", c.Listen)
	if err != nil {
		return nil, fmt.Errorf("mockai: listen %s: %w", c.Listen, err)
	}
	s := &Server{
		cfg: c, addr: ln.Addr().String(), script: newScript(c.Credentials), log: newCallLog(c.LogSize),
		closing: make(chan struct{}), drained: make(chan struct{}), serveDone: make(chan struct{}),
	}
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(c.TLS != nil)
	s.srv = &http.Server{
		Handler:           s,
		TLSConfig:         c.TLS,
		ReadHeaderTimeout: readHeaderTimeout,
		Protocols:         protocols,
		ErrorLog:          slog.NewLogLogger(slog.DiscardHandler, slog.LevelError),
		// Handlers outlive neither Close nor ctx (the AfterFunc below closes
		// the Server), so they carry ctx's values, not its end.
		BaseContext: func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
	}
	go func() {
		defer close(s.serveDone)
		if c.TLS != nil {
			_ = s.srv.ServeTLS(ln, "", "")
			return
		}
		_ = s.srv.Serve(ln)
	}()
	// The callback may run at once (ctx already done); Close then waits for
	// s.mu, so stopAfter is assigned before it is read.
	s.mu.Lock()
	s.stopAfter = context.AfterFunc(ctx, func() { _ = s.Close() })
	s.mu.Unlock()
	return s, nil
}

// Addr returns the listen address (host:port).
func (s *Server) Addr() string { return s.addr }

// URL returns what an AIProvider's baseUrl is: the scheme, the address and
// Config.Prefix.
func (s *Server) URL() string {
	scheme := "http://"
	if s.cfg.TLS != nil {
		scheme = "https://"
	}
	return scheme + s.addr + s.cfg.Prefix
}

// Close closes the listener and every connection, ends the answers held at
// gates, and waits for the serve loop and every handler. It is idempotent;
// the log stays readable.
func (s *Server) Close() error {
	var err error
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		stopAfter := s.stopAfter
		s.mu.Unlock()
		close(s.closing)
		err = s.srv.Close()
		<-s.serveDone
		s.handlers.Wait()
		close(s.drained)
		if stopAfter != nil {
			stopAfter()
		}
	})
	return err
}

// enter admits a handler unless the Server is closing; the admission and
// Close's closed flag share s.mu, so handlers.Add never races
// handlers.Wait.
func (s *Server) enter() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.handlers.Add(1)
	return true
}

// count returns the tokens of texts.
func (s *Server) count(texts []string) int64 {
	n := int64(0)
	for _, t := range texts {
		n += s.cfg.Count(t)
	}
	return n
}

// ServeHTTP answers one call.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.enter() {
		panic(http.ErrAbortHandler)
	}
	defer s.handlers.Done()
	var buf bytes.Buffer
	size, err := io.Copy(&buf, io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		panic(http.ErrAbortHandler) // the client left before its call was whole
	}
	body := buf.Bytes()
	call := Call{
		Method: r.Method, Host: r.Host, URI: r.RequestURI, Proto: r.Proto, Header: r.Header.Clone(),
		Body: slices.Clone(body[:min(len(body), max(s.cfg.MaxLoggedBody, 0))]),
	}
	call.BodyTruncated = len(call.Body) < len(body)

	q, why := s.admit(r, body, size, &call)
	if why != nil {
		call.Problem = why.problem
	}
	if q != nil {
		call.Operation, call.Endpoint, call.Model, call.Stream = q.op, q.endpoint, q.model, q.stream
	}
	n := s.log.add(&call)

	var stored []string
	signed := ""
	store := func(prefix string) string {
		id := s.script.mint(prefix)
		stored = append(stored, id)
		return id
	}
	var resp *response
	if why == nil {
		a := s.script.next(q.op, q.model)
		if resp, err = s.respond(q, &a, s.script.mint, store); err != nil {
			why = refuse(Broken, "the scripted answer does not fit the call: %v", err)
			stored = nil
			s.log.update(n, func(c *Call) { c.Problem = why.problem })
		} else {
			signed = s.signed(q, &a)
		}
	}
	if why != nil {
		if resp, err = s.refused(q, why, s.script.mint); err != nil {
			panic(err) // every dialect has a form for Invalid
		}
	}
	s.script.store(stored...)
	s.log.update(n, func(c *Call) { c.Stored, c.Signed = stored, signed })

	outcome, drop := s.perform(w, r, n, resp)
	s.log.end(n, outcome)
	if drop {
		panic(http.ErrAbortHandler)
	}
}

// admit reads the call r and says why the provider would not take it. The
// request it returns is nil for a call of no endpoint.
func (s *Server) admit(r *http.Request, body []byte, size int64, call *Call) (*request, *refusal) {
	d := s.cfg.Dialect
	q := route(d, s.cfg.Prefix, r.Method, r.URL.EscapedPath())
	if size > maxBody {
		return q, refuse(TooLarge, "the body is longer than %d bytes", maxBody)
	}
	creds := s.script.credentials()
	how, signature, err := creds.authenticate(d, r, body)
	call.Auth, call.Signature = how, signature
	if err != nil {
		return q, refuse(Unauthenticated, "%v", err)
	}
	if q == nil {
		return nil, refuse(UnknownEndpoint, "%s has no endpoint %s %s", d, r.Method, r.URL.EscapedPath())
	}
	if s.cfg.Account != "" {
		q.signedBy = s.script.signedBy
	}
	if why := q.read(d, r, body, s.script.known); why != nil {
		return q, why
	}
	if len(s.cfg.Models) > 0 && q.model != "" && !slices.Contains(s.cfg.Models, q.model) {
		return q, refuse(UnknownModel, "the model %q does not exist", q.model)
	}
	return q, nil
}

// perform sends resp as the answer to the call n. It returns how the answer
// ended, and whether the connection is to be dropped.
func (s *Server) perform(w http.ResponseWriter, r *http.Request, n int, resp *response) (Outcome, bool) {
	if outcome, drop, ended := s.run(w, r, resp.before); ended {
		return outcome, drop
	}
	merge(w.Header(), resp.header)
	s.log.update(n, func(c *Call) { c.Status = resp.status })
	w.WriteHeader(resp.status)
	if http.NewResponseController(w).Flush() != nil {
		return Abandoned, true
	}
	if outcome, drop, ended := s.run(w, r, resp.after); ended {
		return outcome, drop
	}
	return Finished, false
}

// run takes steps. ended reports that the answer ended with them, by its
// fault or because the client left or the Server closes.
func (s *Server) run(w http.ResponseWriter, r *http.Request, steps []step) (outcome Outcome, drop, ended bool) {
	for _, x := range steps {
		switch {
		case x.gate != nil:
			x.gate.arrive()
			select {
			case <-x.gate.opened:
			case <-r.Context().Done():
				return Abandoned, true, true
			case <-s.closing:
				return Abandoned, true, true
			}
		case x.fault != "":
			return Faulted, x.fault == Cut, true
		default:
			if _, err := w.Write(x.data); err != nil {
				return Abandoned, true, true
			}
			if http.NewResponseController(w).Flush() != nil {
				return Abandoned, true, true
			}
		}
	}
	return "", false, false
}
