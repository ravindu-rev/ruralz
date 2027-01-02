// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package apiserver

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// startLimit bounds the start of a server, far above the few seconds it takes.
const startLimit = 2 * time.Minute

// each runs f on every selected release, and skips t when there is none.
func each(t *testing.T, f func(t *testing.T, r Release)) {
	t.Helper()
	releases := Selected(t)
	if len(releases) == 0 {
		t.Skipf("%s=%s selects the official API servers", EnvKubernetes, official)
	}
	for _, r := range releases {
		t.Run("v"+r.Version, func(t *testing.T) { f(t, r) })
	}
}

// start starts a server that ends with the test.
func start(t *testing.T, r Release, o Options) *Server {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), startLimit)
	defer cancel()
	s, err := r.Start(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

// TestServer: the server is of the release it was started from, the
// administrator may do everything and nobody without a certificate anything,
// and a service account has the token and the rights that the API gives it.
func TestServer(t *testing.T) {
	each(t, func(t *testing.T, r Release) {
		s := start(t, r, Options{})
		var version struct{ GitVersion string }
		if b, err := s.Get(t.Context(), "/version"); err != nil || json.Unmarshal(b, &version) != nil || version.GitVersion != "v"+r.Version {
			t.Errorf("the server is of %q, %v, want v%s", b, err, r.Version)
		}
		kubectl := func(stdin string, args ...string) string {
			t.Helper()
			out, _, err := s.Kubectl(t.Context(), stdin, args...)
			if err != nil {
				t.Error(err)
			}
			return strings.TrimSpace(out)
		}
		if out := kubectl("", "version", "--output=json"); strings.Count(out, `"gitVersion": "v`+r.Version+`"`) != 2 {
			t.Errorf("kubectl version = %s, want both of v%s", out, r.Version)
		}
		if out := kubectl("", "auth", "can-i", "*", "*", "--all-namespaces"); out != "yes" {
			t.Errorf("the administrator may do everything: %s", out)
		}

		trust, err := pki.ClientTLS(s.ca, nil)
		if err != nil {
			t.Fatal(err)
		}
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: trust, DisableKeepAlives: true}}
		secrets := func(token string) int {
			t.Helper()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, s.URL()+"/api/v1/namespaces/default/secrets", nil)
			if err != nil {
				t.Fatal(err)
			}
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			return resp.StatusCode
		}
		kubectl(`{"apiVersion":"v1","kind":"ServiceAccount","metadata":{"name":"reader"}}`, "create", "-f", "-")
		token := kubectl("", "create", "token", "reader")
		if got := secrets(""); got != http.StatusForbidden {
			t.Errorf("a client without a certificate lists Secrets: status %d, want 403", got)
		}
		if got := secrets(token); got != http.StatusForbidden {
			t.Errorf("an account without rights lists Secrets: status %d, want 403", got)
		}
		kubectl("", "create", "role", "reader", "--verb=list", "--resource=secrets")
		kubectl("", "create", "rolebinding", "reader", "--role=reader", "--serviceaccount=default:reader")
		for end := time.Now().Add(startLimit); secrets(token) != http.StatusOK; {
			if time.Now().After(end) {
				t.Fatal("the rights of a Role do not reach its account")
			}
			time.Sleep(20 * time.Millisecond)
		}

		kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
		if err := s.Kubeconfig(kubeconfig, "kube-system"); err != nil {
			t.Fatal(err)
		}
		if out := kubectl("", "config", "view", "--minify", "--output=jsonpath={..namespace}", "--kubeconfig="+kubeconfig); out != "kube-system" {
			t.Errorf("the kubeconfig is about namespace %q, want kube-system", out)
		}
		if _, _, err := s.Kubectl(t.Context(), "", "get", "configmap", "none"); err == nil || !strings.Contains(err.Error(), `configmaps "none" not found`) {
			t.Errorf("a kubectl that fails = %v, want what it says", err)
		}
		if _, errs, err := s.Kubectl(t.Context(), "", "get", "componentstatuses"); err != nil || errs != "Warning: v1 ComponentStatus is deprecated in v1.19+\n" {
			t.Errorf("a kubectl that the API server warns says %q, %v, want the warning", errs, err)
		}
	})
}

// TestServerAddress: the server listens on the address of its Options, by which
// its variables name it, and nothing of it is left after Close.
func TestServerAddress(t *testing.T) {
	each(t, func(t *testing.T, r Release) {
		ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.2:0")
		if err != nil {
			t.Skipf("this host has no second loopback address: %v", err)
		}
		addr := ln.Addr().(*net.TCPAddr).AddrPort()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		if s, err := r.Start(ctx, Options{Addr: addr}); err == nil {
			s.Close()
			t.Fatal("a server starts on an address that is taken")
		} else if !strings.Contains(err.Error(), "address already in use") {
			t.Errorf("the error of an address that is taken = %v, want what the program says", err)
		}
		_ = ln.Close()
		s := start(t, r, Options{Addr: addr})
		env := s.Env()
		if got, err := netip.ParseAddrPort(net.JoinHostPort(env["KUBERNETES_SERVICE_HOST"], env["KUBERNETES_SERVICE_PORT"])); err != nil || got != addr {
			t.Errorf("the variables name %v, %v, want %v", got, err, addr)
		}
		s.Close()
		if _, err := os.Stat(s.dir); !os.IsNotExist(err) {
			t.Errorf("the server's directory after Close: %v", err)
		}
		if ln, err = (&net.ListenConfig{}).Listen(t.Context(), "tcp", addr.String()); err != nil {
			t.Errorf("the server's address after Close: %v", err)
		} else {
			_ = ln.Close()
		}
	})
}

// TestServerCluster: the server gives its cluster the addresses of Services and the
// issuer that its Options name, or those that every cluster of a test has. Its own
// Service, which is there once Start returns, has the first address, and the server's
// certificate names it; a token of a service account and the discovery document
// name the issuer.
func TestServerCluster(t *testing.T) {
	each(t, func(t *testing.T, r Release) {
		for _, tt := range []struct {
			name          string
			o             Options
			first, issuer string
		}{
			{"by default", Options{}, "10.97.0.1", "https://kubernetes.default.svc"},
			{
				"as its Options say",
				Options{Services: netip.MustParsePrefix("10.99.0.0/16"), Issuer: "https://oidc.example.com/clusters/one"},
				"10.99.0.1", "https://oidc.example.com/clusters/one",
			},
		} {
			t.Run(tt.name, func(t *testing.T) {
				s := start(t, r, tt.o)
				kubectl := func(stdin string, args ...string) string {
					t.Helper()
					out, _, err := s.Kubectl(t.Context(), stdin, args...)
					if err != nil {
						t.Fatal(err)
					}
					return strings.TrimSpace(out)
				}
				if got := kubectl("", "get", "service", "kubernetes", "--output=jsonpath={.spec.clusterIP}"); got != tt.first {
					t.Errorf("the address of the server's Service = %s, want %s", got, tt.first)
				}
				trust, err := pki.ClientTLS(s.ca, nil)
				if err != nil {
					t.Fatal(err)
				}
				trust.ServerName = tt.first
				conn, err := (&tls.Dialer{Config: trust}).DialContext(t.Context(), "tcp", s.addr.String())
				if err != nil {
					t.Errorf("the server's certificate does not name %s: %v", tt.first, err)
				} else {
					_ = conn.Close()
				}

				kubectl(`{"apiVersion":"v1","kind":"ServiceAccount","metadata":{"name":"reader"}}`, "create", "-f", "-")
				token := kubectl("", "create", "token", "reader")
				var claims, document struct {
					Iss, Issuer string
				}
				payload, err := base64.RawURLEncoding.DecodeString(strings.Split(token+"..", ".")[1])
				if err != nil || json.Unmarshal(payload, &claims) != nil || claims.Iss != tt.issuer {
					t.Errorf("the issuer of a token = %q, %v, want %s", claims.Iss, err, tt.issuer)
				}
				b, err := s.Get(t.Context(), "/.well-known/openid-configuration")
				if err != nil || json.Unmarshal(b, &document) != nil || document.Issuer != tt.issuer {
					t.Errorf("the issuer of the discovery document = %q, %v, want %s", document.Issuer, err, tt.issuer)
				}
			})
		}
	})
}
