// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitserver

import (
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"os"
	"runtime"
	"testing"
)

// TestAddress: both servers listen on Options.Address, the HTTPS certificate
// names it, and an address alone asks for no credentials.
func TestAddress(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only Linux has every 127.0.0.0/8 address on its loopback interface")
	}
	s := Start(t, Options{Address: "127.0.0.7"})
	if host, _, err := net.SplitHostPort(s.SSHAddress()); err != nil || host != "127.0.0.7" {
		t.Errorf("SSHAddress() = %q, want the address", s.SSHAddress())
	}
	s.Create("shop")
	for _, tc := range []struct {
		repository string
		want       int
	}{
		{"shop", http.StatusOK},
		{"none", http.StatusNotFound},
	} {
		if got := advertisement(t, s, tc.repository, ""); got != tc.want {
			t.Errorf("GET of %s = %d, want %d", tc.repository, got, tc.want)
		}
	}
}

// TestCredentials: a server with credentials refuses a request without them,
// wherever it listens.
func TestCredentials(t *testing.T) {
	s := Start(t, Options{User: "ruralz", Token: "t", Address: "127.0.0.1"})
	s.Create("shop")
	if got := advertisement(t, s, "shop", ""); got != http.StatusUnauthorized {
		t.Errorf("a request without credentials = %d, want 401", got)
	}
	if got := advertisement(t, s, "shop", "t"); got != http.StatusOK {
		t.Errorf("a request with the token = %d, want 200", got)
	}
}

// advertisement asks for the references of a repository and returns the
// status.
func advertisement(t *testing.T, s *Server, repository, token string) int {
	t.Helper()
	pem, err := os.ReadFile(s.CAFile(t))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		t.Fatal("CAFile holds no certificate")
	}
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	defer tr.CloseIdleConnections()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, s.URL(repository)+"/info/refs?service=git-upload-pack", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.SetBasicAuth("ruralz", token)
	}
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}
