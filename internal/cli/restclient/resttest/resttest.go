// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package resttest is a Ruralz Control for the tests of the CLI: an HTTP
// server on loopback that answers the REST API operations a test scripts
// and keeps the requests it got.
package resttest

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
)

// Token is the API token of every request the Control answers.
const Token = "rzapi1.01JTOKEN0000000000000000AA.AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" //nolint:gosec // G101: a test token.

// TOTP is the code that satisfies StepUp.
const TOTP = "123456"

// Request is one request the Control got.
type Request struct {
	// Line is the method, the escaped path and the query, such as
	// "GET /api/v1/rollouts?cluster=eu".
	Line string
	// Body is the request's body.
	Body string
}

// Control is a running server.
type Control struct {
	// URL is its --control and TokenFile its --token-file.
	URL, TokenFile string

	mu  sync.Mutex
	got []Request
}

// New starts a Control that answers the operations of answers, whose keys
// are http.ServeMux patterns such as "GET /api/v1/nodes/{nodeId}". A
// request to anything else fails the test, and one without the token is
// refused.
func New(t testing.TB, answers map[string]http.HandlerFunc) *Control {
	t.Helper()
	c := &Control{TokenFile: filepath.Join(t.TempDir(), "api-token")}
	if err := os.WriteFile(c.TokenFile, []byte(Token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	for pattern, h := range answers {
		mux.HandleFunc(pattern, h)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("resttest: the body of %s %s: %v", r.Method, r.URL, err)
		}
		c.mu.Lock()
		c.got = append(c.got, Request{Line: r.Method + " " + r.URL.RequestURI(), Body: string(body)})
		c.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+Token {
			Problem(http.StatusUnauthorized, "RZ-CP-026", "no valid credential")(w, r)
			return
		}
		if _, pattern := mux.Handler(r); pattern == "" {
			t.Errorf("resttest: unexpected request %s %s", r.Method, r.URL)
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	c.URL = srv.URL
	return c
}

// Args are the flags that name the Control.
func (c *Control) Args() []string {
	return []string{"--control", c.URL, "--token-file", c.TokenFile}
}

// Requests returns the requests so far, in the order they came.
func (c *Control) Requests() []Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Request(nil), c.got...)
}

// Lines returns the Line of every request so far.
func (c *Control) Lines() []string {
	var out []string
	for _, r := range c.Requests() {
		out = append(out, r.Line)
	}
	return out
}

// JSON answers status with body.
func JSON(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// Problem answers a problem document.
func Problem(status int, code, detail string) http.HandlerFunc {
	return ProblemWith(status, code, detail, "")
}

// ProblemWith answers a problem document with more members, such as
// `"rollout":"01J…"`.
func ProblemWith(status int, code, detail, members string) http.HandlerFunc {
	doc := `{"title":"` + http.StatusText(status) + `","status":` + strconv.Itoa(status) + `,"code":"` + code + `","requestId":"r1","detail":"` + detail + `"`
	if members != "" {
		doc += "," + members
	}
	doc += "}"
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, doc)
	}
}

// StepUp answers with h once the request carries TOTP, else asks for it.
func StepUp(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Ruralz-TOTP") != TOTP {
			ProblemWith(http.StatusForbidden, "RZ-CP-007", "the operation needs a TOTP code", `"stepUp":true`)(w, r)
			return
		}
		h(w, r)
	}
}

// InTurn answers the first request with the first handler, the next with
// the next, and every later one with the last.
func InTurn(hs ...http.HandlerFunc) http.HandlerFunc {
	var mu sync.Mutex
	n := 0
	return func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		h := hs[min(n, len(hs)-1)]
		n++
		mu.Unlock()
		h(w, r)
	}
}
