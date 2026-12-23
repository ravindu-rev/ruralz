// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package restclient

import (
	"context"
	"crypto/tls"
	"encoding/pem"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/buildinfo"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// token is the API token of the tests.
const token = "rzapi1.01JTOKEN0000000000000000AA.AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" //nolint:gosec // G101: a test token.

// server answers finalize: step-up first, then the version; /conflict is
// RZ-CP-021. Every request has to name the CLI and its version.
func server(t *testing.T, tlsOn bool) (*httptest.Server, string) {
	t.Helper()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ua, want := r.UserAgent(), "ruralz/"+buildinfo.Get().Version; ua != want {
			t.Errorf("%s %s came from %q, want %q", r.Method, r.URL.Path, ua, want)
		}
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

// TestProblemErrorNamesItsCodeOnce words a problem with its code once,
// whether or not the detail begins with it, and drops the control
// characters a detail holds.
func TestProblemErrorNamesItsCodeOnce(t *testing.T) {
	for _, tt := range []struct {
		name string
		e    ProblemError
		want string
	}{
		{"a detail without the code", ProblemError{Status: 409, Code: "RZ-CP-021", Detail: "replica r2 reports 0.2"}, "RZ-CP-021: replica r2 reports 0.2"},
		{"a detail that begins with it", ProblemError{Status: 500, Code: "RZ-CP-015", Detail: "RZ-CP-015: no recipient"}, "RZ-CP-015: no recipient"},
		{"no detail", ProblemError{Status: 503, Code: "RZ-CP-004"}, "RZ-CP-004 (HTTP 503)"},
	} {
		if got := tt.e.Error(); got != tt.want {
			t.Errorf("%s: Error = %q, want %q", tt.name, got, tt.want)
		}
	}
	if got := (&ProblemError{Code: "RZ-CP-015", Detail: "a\x1b[31mred"}).Error(); strings.Contains(got, "\x1b") {
		t.Errorf("Error = %q passes an escape sequence on", got)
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

// TestClockChecksTheCertificate verifies an https Control's certificate at
// the configured clock's time: one valid then is accepted, whatever the
// host's time, and one expired by then is refused before the token is
// sent.
func TestClockChecksTheCertificate(t *testing.T) {
	from, until := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	ca, err := pki.NewCA(pki.CAOptions{CommonName: "Ruralz Test Server CA", NotBefore: from, NotAfter: until})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Issue(pki.LeafOptions{CommonName: "control", IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, NotBefore: from, NotAfter: until})
	if err != nil {
		t.Fatal(err)
	}
	cert, err := leaf.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	if err := ca.WriteFile(caFile); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{}`))
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}
	srv.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	for _, tt := range []struct {
		name  string
		now   time.Time
		calls int32
	}{
		{"inside the certificate's validity", from.Add(time.Hour), 1},
		{"after its validity", until.Add(time.Hour), 0},
	} {
		calls.Store(0)
		c, err := New(Config{URL: srv.URL, TokenFile: tokenFile(t, token), CAFile: caFile}, Options{Clock: clocktest.New(tt.now)})
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Call(t.Context(), http.MethodGet, "/", nil, nil); (err == nil) != (tt.calls == 1) || calls.Load() != tt.calls {
			t.Errorf("Call %s = %v after %d requests, want %d", tt.name, err, calls.Load(), tt.calls)
		}
	}
}

// writes hands every write to a channel, so a test sees bytes arrive.
type writes chan string

func (w writes) Write(p []byte) (int, error) { w <- string(p); return len(p), nil }

// download starts a server answering h over loopback http and a client of
// it on clk.
func download(t *testing.T, clk clock.Clock, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := New(Config{URL: srv.URL + "/base/", TokenFile: tokenFile(t, token)}, Options{Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TestDownload streams an answer, with the token and no body, into the
// writer and returns its headers, however long it takes while bytes keep
// arriving; an answer silent for DefaultTimeout fails.
func TestDownload(t *testing.T) {
	clk := clocktest.New(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC))
	parts := make(chan string)
	c := download(t, clk, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/base/api/v1/backup" || r.Header.Get("Authorization") != "Bearer "+token || r.ContentLength != 0 {
			t.Errorf("the request is %s %s with %d bytes and headers %v", r.Method, r.URL.Path, r.ContentLength, r.Header)
		}
		w.Header().Set("X-Ruralz-Backup-Id", "b1")
		for {
			select {
			case p, more := <-parts:
				if !more {
					return
				}
				_, _ = w.Write([]byte(p))
				_ = http.NewResponseController(w).Flush()
			case <-r.Context().Done():
				return
			}
		}
	})
	type answer struct {
		header http.Header
		err    error
	}
	start := func() (writes, chan answer) {
		got, done := make(writes), make(chan answer, 1)
		go func() {
			h, err := c.Download(t.Context(), http.MethodPost, "/api/v1/backup", got)
			done <- answer{h, err}
		}()
		return got, done
	}

	got, done := start()
	for _, p := range []string{"one", "two", "three"} {
		parts <- p
		if arrived := <-got; arrived != p {
			t.Errorf("the writer got %q, want %q", arrived, p)
		}
		clk.Advance(DefaultTimeout - time.Second)
	}
	close(parts)
	if a := <-done; a.err != nil || a.header.Get("X-Ruralz-Backup-Id") != "b1" {
		t.Errorf("Download = %v, %v, want the answer's headers", a.header, a.err)
	}

	parts = make(chan string)
	got, done = start()
	parts <- "one"
	<-got
	clk.Advance(DefaultTimeout)
	if a := <-done; command.Code(t.Context(), a.err) != command.ExitNoResult || !strings.Contains(a.err.Error(), "POST /api/v1/backup: the answer broke off: no byte arrived for 5m0s") {
		t.Errorf("Download of an answer gone silent = %v, want exit 2 naming the silence", a.err)
	}
}

// TestDownloadRefusals writes nothing and exits 2 for a problem document,
// another failure status and a redirect, and fails an answer the server
// aborts, whose bytes are no whole answer.
func TestDownloadRefusals(t *testing.T) {
	for _, tt := range []struct {
		name string
		h    http.HandlerFunc
		want string
		code string
		body string
	}{
		{"a problem document", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":503,"code":"RZ-CP-014","detail":"no anchor set is accepted yet"}`))
		}, "RZ-CP-014: no anchor set is accepted yet", "RZ-CP-014", ""},
		{"a failure without a document", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("bad gateway"))
		}, "GET /x: HTTP 502", "", ""},
		{"a redirect", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		}, "GET /x: HTTP 302", "", ""},
		{"an aborted answer", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("half"))
			_ = http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		}, "GET /x: the answer broke off: unexpected EOF", "", "half"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := download(t, nil, tt.h)
			var out strings.Builder
			_, err := c.Download(t.Context(), http.MethodGet, "/x", &out)
			if err == nil || !strings.Contains(err.Error(), tt.want) || command.Code(t.Context(), err) != command.ExitNoResult {
				t.Errorf("Download = %v, want exit 2 with %q", err, tt.want)
			}
			if pe := new(ProblemError); errors.As(err, &pe) != (tt.code != "") || pe.Code != tt.code {
				t.Errorf("Download = %#v, want the problem %q", err, tt.code)
			}
			if out.String() != tt.body {
				t.Errorf("Download wrote %q, want %q", out.String(), tt.body)
			}
		})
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
