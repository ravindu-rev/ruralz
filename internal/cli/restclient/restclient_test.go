// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package restclient

import (
	"context"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
)

// token is the API token of the tests.
const token = "rzapi1.01JTOKEN0000000000000000AA.AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" //nolint:gosec // G101: a test token.

// server answers finalize: step-up first, then the version; /conflict is
// RZ-CP-021.
func server(t *testing.T, tlsOn bool) (*httptest.Server, string) {
	t.Helper()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"status":401,"code":"RZ-CP-026","detail":"no credential"}`))
			return
		}
		switch r.URL.Path {
		case "/api/v1/control-store/finalize":
			if r.Header.Get(headerTOTP) != "123456" {
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"status":403,"code":"RZ-CP-007","detail":"step-up","stepUp":true}`))
				return
			}
			_, _ = w.Write([]byte(`{"version":"0.3"}`))
		default:
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"status":409,"code":"RZ-CP-021","detail":"replica r2 reports 0.2"}`))
		}
	})
	var srv *httptest.Server
	if tlsOn {
		srv = httptest.NewTLSServer(h)
	} else {
		srv = httptest.NewServer(h)
	}
	t.Cleanup(srv.Close)
	ca := ""
	if tlsOn {
		ca = filepath.Join(t.TempDir(), "ca.pem")
		if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return srv, ca
}

// tokenFile writes the token.
func tokenFile(t *testing.T, tok string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte(tok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestCall sends the token, answers step-up with the prompt's code and
// decodes the answer.
func TestCall(t *testing.T) {
	srv, ca := server(t, true)
	prompts := 0
	c, err := New(Config{URL: srv.URL, TokenFile: tokenFile(t, token), CAFile: ca}, Options{
		Prompt: func(context.Context, string) (string, error) { prompts++; return "123456\n", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Version string `json:"version"`
	}
	if err := c.Call(t.Context(), http.MethodPost, "/api/v1/control-store/finalize", nil, &out); err != nil || out.Version != "0.3" || prompts != 1 {
		t.Errorf("Call = %v, %+v, %d prompts", err, out, prompts)
	}
	err = c.Call(t.Context(), http.MethodPost, "/conflict", nil, nil)
	var pe *ProblemError
	if !errors.As(err, &pe) || pe.Code != "RZ-CP-021" || command.Code(t.Context(), err) != command.ExitNoResult || !strings.Contains(err.Error(), "r2") {
		t.Errorf("a problem = %v", err)
	}
}

// TestStepUpWithoutATerminal exits 2.
func TestStepUpWithoutATerminal(t *testing.T) {
	srv, ca := server(t, true)
	c, err := New(Config{URL: srv.URL, TokenFile: tokenFile(t, token), CAFile: ca}, Options{
		Prompt: func(context.Context, string) (string, error) {
			return "", errors.New("standard input is not a terminal")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	err = c.Call(t.Context(), http.MethodPost, "/api/v1/control-store/finalize", nil, nil)
	if command.Code(t.Context(), err) != command.ExitNoResult || !strings.Contains(err.Error(), "step-up") {
		t.Errorf("Call = %v", err)
	}
}

// TestCleartextLoopback sends the token over http only to a loopback
// peer, and an https Control unknown to the roots fails.
func TestCleartextLoopback(t *testing.T) {
	srv, _ := server(t, false)
	c, err := New(Config{URL: srv.URL, TokenFile: tokenFile(t, token)}, Options{Prompt: func(context.Context, string) (string, error) { return "123456", nil }})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Call(t.Context(), http.MethodPost, "/api/v1/control-store/finalize", nil, nil); err != nil {
		t.Errorf("a loopback http call = %v", err)
	}
	tlsSrv, _ := server(t, true)
	c, _ = New(Config{URL: tlsSrv.URL, TokenFile: tokenFile(t, token)}, Options{})
	if err := c.Call(t.Context(), http.MethodPost, "/conflict", nil, nil); err == nil || errors.As(err, new(*ProblemError)) {
		t.Errorf("an unverified https Control = %v", err)
	}
}

// TestNewRefuses a missing or bad URL, token file and CA file.
func TestNewRefuses(t *testing.T) {
	good := tokenFile(t, token)
	for name, cfg := range map[string]Config{
		"no URL":        {TokenFile: good},
		"a bad scheme":  {URL: "ftp://x", TokenFile: good},
		"a query":       {URL: "https://x?a=1", TokenFile: good},
		"no token file": {URL: "https://x"},
		"a short token": {URL: "https://x", TokenFile: tokenFile(t, "short")},
		"a missing CA":  {URL: "https://x", TokenFile: good, CAFile: filepath.Join(t.TempDir(), "absent")},
	} {
		if _, err := New(cfg, Options{}); command.Code(t.Context(), err) != command.ExitNoResult {
			t.Errorf("%s: New = %v, want exit 2", name, err)
		}
	}
}
