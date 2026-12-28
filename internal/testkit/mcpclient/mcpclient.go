// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package mcpclient is a client of the Model Context Protocol over net/http for
// tests (docs/engineering/03-testing-and-quality-strategy.md "Conformance
// suites"). It speaks Streamable HTTP in the versions 2026-07-28, 2025-11-25 and
// 2025-06-18, sends what the specification of its version asks a client to send
// (https://modelcontextprotocol.io/specification/2026-07-28/basic/transports/streamable-http,
// https://modelcontextprotocol.io/specification/2025-11-25/basic/transports), and
// refuses an answer that the specification lets no server give. It reads the
// protocol with no code of the gateway, so that a test compares two readings of
// it.
//
// A client of 2026-07-28 keeps no session: every request says its version, its
// method and its tool in header fields and again in the body. One of an earlier
// version begins with the handshake and sends the Mcp-Session-Id it gets with
// every message.
package mcpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// The protocol versions a Client speaks.
const (
	// Stateless has neither a handshake nor sessions.
	Stateless = "2026-07-28"
	// November and June begin with initialize.
	November = "2025-11-25"
	June     = "2025-06-18"
)

// The members of _meta that a request of Stateless carries, and the one that
// names the server in its results.
const (
	MetaVersion      = "io.modelcontextprotocol/protocolVersion"
	MetaClientInfo   = "io.modelcontextprotocol/clientInfo"
	MetaCapabilities = "io.modelcontextprotocol/clientCapabilities"
	MetaServerInfo   = "io.modelcontextprotocol/serverInfo"
)

const (
	headerVersion = "Mcp-Protocol-Version"
	headerSession = "Mcp-Session-Id"
	headerLastID  = "Last-Event-ID"
	typeJSON      = "application/json"
	typeEvents    = "text/event-stream"
	// maxBody bounds what the client reads of one answer.
	maxBody = 16 << 20
	// maxPages bounds the pages of one tools/list.
	maxPages = 100
)

// ErrProtocol is an answer that the specification forbids.
var ErrProtocol = errors.New("mcpclient: the server breaks the protocol")

// Options say which server a Client talks to, and how.
type Options struct {
	// HTTP sends the requests.
	HTTP *http.Client
	// URL is the endpoint of the server.
	URL string
	// Host is the authority the requests name, that of URL when it is "".
	Host string
	// Version is the protocol version the client speaks.
	Version string
	// Header holds further fields of every request, such as a credential.
	Header http.Header
}

// Client is a client of one server. After Connect its methods are safe for
// concurrent use.
type Client struct {
	o   Options
	ids atomic.Int64

	mu sync.Mutex
	// version is the version both sides speak, "" before the handshake.
	version string
	session string
	// params are the annotated parameters of each tool of the last Tools.
	params map[string][]param
}

// New returns a Client, which sends nothing before its first method.
func New(o Options) *Client {
	c := &Client{o: o}
	if o.Version == Stateless {
		c.version = Stateless
	}
	return c
}

// Server is what a server says of itself.
type Server struct {
	// Name and Version are serverInfo.
	Name, Version string
	Instructions  string
	// Protocol is the version of the conversation, and Supported the versions
	// that a server of Stateless lists.
	Protocol     string
	Supported    []string
	Capabilities map[string]json.RawMessage
}

// Tool is a tool of the server.
type Tool struct {
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	InputSchema  json.RawMessage `json:"inputSchema"`
	OutputSchema json.RawMessage `json:"outputSchema"`
	Annotations  json.RawMessage `json:"annotations"`
}

// Content is one part of the result of a call.
type Content struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// CallResult is the result of a call.
type CallResult struct {
	Content    []Content       `json:"content"`
	Structured json.RawMessage `json:"structuredContent"`
	IsError    bool            `json:"isError"`
}

// Text returns the text parts of r, one after the other.
func (r *CallResult) Text() string {
	var b strings.Builder
	for _, c := range r.Content {
		b.WriteString(c.Text)
	}
	return b.String()
}

// Message is a JSON-RPC message of the server.
type Message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	} `json:"error"`
}

// Answer is what the server answered to one request.
type Answer struct {
	Status int
	Header http.Header
	// Result is the result of the request.
	Result json.RawMessage
	// Events reports an answer that came as an event stream, and Before the
	// messages that came before the response in it.
	Events bool
	Before []Message
}

// RPCError is a JSON-RPC error of the server.
type RPCError struct {
	// Status is the HTTP status it came with.
	Status  int
	Code    int
	Message string
	Data    json.RawMessage
}

// Error implements error.
func (e *RPCError) Error() string {
	return fmt.Sprintf("mcpclient: JSON-RPC error %d %q, data %q, with status %d", e.Code, e.Message, string(e.Data), e.Status)
}

// StatusError is an answer without a JSON-RPC message, as an HTTP server or a
// proxy before the MCP server gives it.
type StatusError struct {
	Status int
	Header http.Header
	Body   []byte
}

// Error implements error.
func (e *StatusError) Error() string {
	return fmt.Sprintf("mcpclient: status %d with body %q", e.Status, e.Body[:min(len(e.Body), 300)])
}

// Protocol returns the version of the conversation, "" before the handshake.
func (c *Client) Protocol() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.version
}

// Session returns the session the server opened, "" for none.
func (c *Client) Session() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.session
}

// Connect asks the server who it is: with server/discover in Stateless, else
// with the handshake, whose notifications/initialized it sends as well.
func (c *Client) Connect(ctx context.Context) (*Server, error) {
	if c.o.Version == Stateless {
		return c.discover(ctx)
	}
	return c.initialize(ctx)
}

// serverInfo is who a server is.
type serverInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

func (c *Client) discover(ctx context.Context) (*Server, error) {
	a, err := c.Request(ctx, "server/discover", nil)
	if err != nil {
		return nil, err
	}
	var r struct {
		Supported    []string                   `json:"supportedVersions"`
		Capabilities map[string]json.RawMessage `json:"capabilities"`
		Instructions string                     `json:"instructions"`
		Meta         map[string]json.RawMessage `json:"_meta"`
	}
	if err := json.Unmarshal(a.Result, &r); err != nil {
		return nil, breach("the result of server/discover is %s: %v", a.Result, err)
	}
	var info serverInfo
	if raw, ok := r.Meta[MetaServerInfo]; ok {
		if err := json.Unmarshal(raw, &info); err != nil {
			return nil, breach("serverInfo is %s: %v", raw, err)
		}
	}
	if !slices.Contains(r.Supported, Stateless) || r.Capabilities == nil {
		return nil, breach("server/discover answers in %s without naming it or without capabilities: %s", Stateless, a.Result)
	}
	return &Server{
		Name: info.Name, Version: info.Version, Instructions: r.Instructions,
		Protocol: Stateless, Supported: r.Supported, Capabilities: r.Capabilities,
	}, nil
}

func (c *Client) initialize(ctx context.Context) (*Server, error) {
	a, err := c.Request(ctx, "initialize", map[string]any{
		"protocolVersion": c.o.Version, "capabilities": map[string]any{}, "clientInfo": clientInfo(),
	})
	if err != nil {
		return nil, err
	}
	var r struct {
		Protocol     string                     `json:"protocolVersion"`
		Capabilities map[string]json.RawMessage `json:"capabilities"`
		Info         serverInfo                 `json:"serverInfo"`
		Instructions string                     `json:"instructions"`
	}
	if err := json.Unmarshal(a.Result, &r); err != nil {
		return nil, breach("the result of initialize is %s: %v", a.Result, err)
	}
	if r.Protocol != November && r.Protocol != June {
		return nil, fmt.Errorf("mcpclient: the server speaks %q, which this client does not", r.Protocol)
	}
	if r.Info.Name == "" || r.Capabilities == nil {
		return nil, breach("initialize answers without serverInfo or capabilities: %s", a.Result)
	}
	c.mu.Lock()
	c.version, c.session = r.Protocol, a.Header.Get(headerSession)
	c.mu.Unlock()
	if err := c.Notify(ctx, "notifications/initialized", nil); err != nil {
		return nil, err
	}
	return &Server{Name: r.Info.Name, Version: r.Info.Version, Instructions: r.Instructions, Protocol: r.Protocol, Capabilities: r.Capabilities}, nil
}

// clientInfo is who the client is.
func clientInfo() map[string]any { return map[string]any{"name": "mcpclient", "version": "1.0.0"} }

// Ping sends ping, which the versions with sessions have.
func (c *Client) Ping(ctx context.Context) error {
	_, err := c.Request(ctx, "ping", nil)
	return err
}

// Tools returns the tools of the server, every page of them, and keeps what
// their annotations ask a client to repeat in header fields.
func (c *Client) Tools(ctx context.Context) ([]Tool, error) {
	var out []Tool
	var cursor any
	params, seen := map[string][]param{}, map[string]bool{}
	for range maxPages {
		var p map[string]any
		if cursor != nil {
			p = map[string]any{"cursor": cursor}
		}
		a, err := c.Request(ctx, "tools/list", p)
		if err != nil {
			return nil, err
		}
		var r struct {
			Tools []Tool  `json:"tools"`
			Next  *string `json:"nextCursor"`
		}
		if err := json.Unmarshal(a.Result, &r); err != nil {
			return nil, breach("the result of tools/list is %s: %v", a.Result, err)
		}
		for _, t := range r.Tools {
			ps, err := annotated(t.InputSchema)
			if err != nil || t.Name == "" || seen[t.Name] {
				return nil, breach("tools/list has a tool %q twice, without a name or with an input schema no client takes: %v", t.Name, err)
			}
			seen[t.Name], params[t.Name] = true, ps
		}
		out = append(out, r.Tools...)
		if r.Next == nil {
			c.mu.Lock()
			c.params = params
			c.mu.Unlock()
			return out, nil
		}
		cursor = *r.Next
	}
	return nil, breach("tools/list has more than %d pages", maxPages)
}

// Call calls a tool with arguments, the value of an object, nil for none.
func (c *Client) Call(ctx context.Context, tool string, arguments map[string]any) (*CallResult, error) {
	params := map[string]any{"name": tool}
	if arguments != nil {
		params["arguments"] = arguments
	}
	a, err := c.Request(ctx, "tools/call", params)
	if err != nil {
		return nil, err
	}
	var r CallResult
	if err := json.Unmarshal(a.Result, &r); err != nil || r.Content == nil {
		return nil, breach("the result of tools/call is %s: %v", a.Result, err)
	}
	return &r, nil
}

// Notify sends a notification, which the server accepts with 202 and no body.
func (c *Client) Notify(ctx context.Context, method string, params map[string]any) error {
	got, err := c.post(ctx, method, params, nil)
	if err != nil {
		return err
	}
	if got.status != http.StatusAccepted || len(got.body) != 0 {
		return got.refusal()
	}
	return nil
}

// Request sends a request and returns its result. A JSON-RPC error is an
// *RPCError, an answer without a JSON-RPC message a *StatusError, and one the
// specification forbids ErrProtocol.
func (c *Client) Request(ctx context.Context, method string, params map[string]any) (*Answer, error) {
	id := json.RawMessage(strconv.FormatInt(c.ids.Add(1), 10))
	got, err := c.post(ctx, method, params, id)
	if err != nil {
		return nil, err
	}
	a := &Answer{Status: got.status, Header: got.header}
	var m Message
	switch mt, _, _ := mime.ParseMediaType(got.header.Get("Content-Type")); mt {
	case typeJSON:
		if err := json.Unmarshal(got.body, &m); err != nil {
			return nil, breach("the answer to %s is %q: %v", method, got.body, err)
		}
	case typeEvents:
		a.Events = true
		if m, a.Before, err = response(got.body); err != nil {
			return nil, fmt.Errorf("%w, in answer to %s", err, method)
		}
	default:
		return nil, got.refusal()
	}
	if err := c.check(got.status, &m, id); err != nil {
		return nil, err
	}
	a.Result = m.Result
	return a, nil
}

// check refuses a message, which came with status, that is no response to the
// request id.
func (c *Client) check(status int, m *Message, id json.RawMessage) error {
	switch {
	case m.JSONRPC != "2.0" || m.Method != "" || (m.Result == nil) == (m.Error == nil):
		return breach("the answer is no JSON-RPC response: %+v", m)
	case m.Error != nil:
		// A server that could not read the id answers without one, or with null
		// as JSON-RPC does.
		if m.ID != nil && !bytes.Equal(m.ID, id) && string(m.ID) != "null" {
			return breach("the error is one of request %s, not of %s", m.ID, id)
		}
		return &RPCError{Status: status, Code: m.Error.Code, Message: m.Error.Message, Data: m.Error.Data}
	case !bytes.Equal(m.ID, id):
		return breach("the result is one of request %s, not of %s", m.ID, id)
	case status != http.StatusOK:
		return breach("a result has status %d", status)
	}
	if c.Protocol() == Stateless {
		var r struct {
			Type string `json:"resultType"`
		}
		if err := json.Unmarshal(m.Result, &r); err != nil || r.Type != "complete" {
			return breach("the result has resultType %q, want complete: %s", r.Type, m.Result)
		}
	}
	return nil
}

// whole is an answer that was read to its end.
type whole struct {
	status int
	header http.Header
	body   []byte
}

// refusal is the error of an answer without a JSON-RPC message.
func (w whole) refusal() error {
	return &StatusError{Status: w.status, Header: w.header, Body: w.body}
}

// breach is an ErrProtocol that says why.
func breach(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrProtocol}, args...)...)
}

// post sends one message and reads the whole answer.
func (c *Client) post(ctx context.Context, method string, params map[string]any, id json.RawMessage) (whole, error) {
	version := c.Protocol()
	if version == Stateless {
		params = maps.Clone(params)
		if params == nil {
			params = map[string]any{}
		}
		params["_meta"] = map[string]any{MetaVersion: Stateless, MetaClientInfo: clientInfo(), MetaCapabilities: map[string]any{}}
	}
	m := map[string]any{"jsonrpc": "2.0", "method": method}
	if id != nil {
		m["id"] = id
	}
	if params != nil {
		m["params"] = params
	}
	body, err := json.Marshal(m)
	if err != nil {
		return whole{}, fmt.Errorf("mcpclient: %w", err)
	}
	h := http.Header{"Content-Type": {typeJSON}, "Accept": {typeJSON + ", " + typeEvents}}
	if version == Stateless && id != nil {
		if err := c.mirror(h, method, params); err != nil {
			return whole{}, err
		}
	}
	resp, err := c.send(ctx, http.MethodPost, h, bytes.NewReader(body))
	if err != nil {
		return whole{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return whole{}, fmt.Errorf("mcpclient: %s: %w", method, err)
	}
	if len(answer) > maxBody {
		return whole{}, fmt.Errorf("mcpclient: the answer to %s has more than %d bytes", method, maxBody)
	}
	return whole{resp.StatusCode, resp.Header, answer}, nil
}

// send sends a request with the fields that every message of the conversation
// has.
func (c *Client) send(ctx context.Context, method string, h http.Header, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.o.URL, body)
	if err != nil {
		return nil, fmt.Errorf("mcpclient: %w", err)
	}
	maps.Copy(req.Header, h)
	for name, lines := range c.o.Header {
		req.Header[http.CanonicalHeaderKey(name)] = slices.Clone(lines)
	}
	c.mu.Lock()
	if c.version != "" {
		req.Header.Set(headerVersion, c.version)
	}
	if c.session != "" {
		req.Header.Set(headerSession, c.session)
	}
	c.mu.Unlock()
	if c.o.Host != "" {
		req.Host = c.o.Host
	}
	resp, err := c.o.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("mcpclient: %w", err)
	}
	return resp, nil
}

// Listen opens the stream of the server's own messages, after the event lastID
// unless it is "". A server without one answers 405, a *StatusError.
func (c *Client) Listen(ctx context.Context, lastID string) (*Stream, error) {
	h := http.Header{"Accept": {typeEvents}}
	if lastID != "" {
		h.Set(headerLastID, lastID)
	}
	resp, err := c.send(ctx, http.MethodGet, h, nil)
	if err != nil {
		return nil, err
	}
	if mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); resp.StatusCode == http.StatusOK && mt == typeEvents {
		return newStream(resp), nil
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, fmt.Errorf("mcpclient: GET: %w", err)
	}
	return nil, whole{resp.StatusCode, resp.Header, body}.refusal()
}

// End ends the session. A server that ends none for its clients answers 405, a
// *StatusError.
func (c *Client) End(ctx context.Context) error {
	resp, err := c.send(ctx, http.MethodDelete, http.Header{}, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return fmt.Errorf("mcpclient: DELETE: %w", err)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return whole{resp.StatusCode, resp.Header, body}.refusal()
	}
	c.mu.Lock()
	c.session = ""
	c.mu.Unlock()
	return nil
}
