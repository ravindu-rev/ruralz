// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package conversion

import (
	"context"
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/internal/testkit/versions"
)

// The Service of the webhook follows from the address that the Helm chart
// gives a replica; no other address has one.
func TestServiceOf(t *testing.T) {
	for address, want := range map[string]Service{
		"ruralz-control-0.ruralz-control-peers.gateways.svc:8092":               {Namespace: "gateways", Name: "ruralz-control-webhook"},
		"edge-control-2.edge-control-peers.gw.svc:8092":                         {Namespace: "gw", Name: "edge-control-webhook"},
		"a.b-control-peers.c.svc:1":                                             {Namespace: "c", Name: "b-control-webhook"},
		"control-1.example.com:8092":                                            {},
		"192.0.2.7:8092":                                                        {},
		"[2001:db8::7]:8092":                                                    {},
		"ruralz-control-0.ruralz-control-peers.gateways.svc":                    {},
		"ruralz-control-0.ruralz-control-peers.gateways.svc.cluster.local:8092": {},
		"ruralz-control-0.ruralz-control-api.gateways.svc:8092":                 {},
		"ruralz-control-0.-control-peers.gateways.svc:8092":                     {},
		"ruralz-control-0.ruralz-control-peers..svc:8092":                       {},
		".ruralz-control-peers.gateways.svc:8092":                               {},
		"ruralz-control-peers.gateways.svc:8092":                                {},
		"":                                                                      {},
	} {
		if got, ok := ServiceOf(address); got != want || ok != (want != Service{}) {
			t.Errorf("ServiceOf(%q) = %v, %t, want %v", address, got, ok, want)
		}
	}
	s := Service{Namespace: "gateways", Name: "ruralz-control-webhook"}
	if s.Host() != "ruralz-control-webhook.gateways.svc" || s.String() != "gateways/ruralz-control-webhook" {
		t.Errorf("Host = %s and String = %s", s.Host(), s)
	}
}

// newCA returns a CA whose certificates are valid from an hour before start.
func newCA(t *testing.T) *pki.CA {
	t.Helper()
	ca, err := pki.NewCA(pki.CAOptions{CommonName: "Server CA", NotBefore: start().Add(-time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

// leafOf returns a certificate of ca for host.
func leafOf(t *testing.T, ca *pki.CA, host string) *tls.Certificate {
	t.Helper()
	leaf, err := ca.Issue(pki.LeafOptions{CommonName: host, DNSNames: []string{host}, Server: true, NotBefore: start().Add(-time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	cert, err := leaf.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	return &cert
}

// The leader takes a webhook for one that the API server can use only when it
// shows a certificate that verifies as the definition says, and converts an
// object from each version to each other one as the contract has it.
func TestAsk(t *testing.T) {
	ca, other := newCA(t), newCA(t)
	own := Service{Namespace: "gateways", Name: "ruralz-control-webhook"}
	wanted := []string{"v1alpha1", "v1beta1"}
	const host = "ruralz-control-webhook.gateways.svc:8093: "
	answer := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			text, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			_, uid, _ := strings.Cut(string(text), `"metadata":{"name":"conversion-check","uid":"`)
			uid, _, _ = strings.Cut(uid, `"`)
			w.Header().Set("Location", "https://elsewhere.test/")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, strings.ReplaceAll(body, "UID", uid))
		}
	}
	review := func(response string) string {
		return `{"apiVersion":"apiextensions.k8s.io/v1","kind":"ConversionReview","response":` + response + `}`
	}
	for name, tc := range map[string]struct {
		h    http.Handler
		cert *tls.Certificate
		cas  []byte
		at   time.Time
		want string
	}{
		"a webhook of this release":  {h: NewWebhook(WebhookOptions{Converters: versions.All()})},
		"one of two certificates":    {h: NewWebhook(WebhookOptions{Converters: versions.All()}), cas: append(append([]byte{}, other.CertPEM...), ca.CertPEM...)},
		"another CA":                 {h: NewWebhook(WebhookOptions{Converters: versions.All()}), cas: other.CertPEM, want: "tls: failed to verify certificate: x509: certificate signed by unknown authority"},
		"no CA":                      {h: NewWebhook(WebhookOptions{Converters: versions.All()}), cas: []byte{}, want: "tls: failed to verify certificate: x509: certificate signed by unknown authority"},
		"a certificate that expired": {h: NewWebhook(WebhookOptions{Converters: versions.All()}), at: start().AddDate(1, 0, 0), want: "tls: failed to verify certificate: x509: certificate has expired or is not yet valid"},
		"a certificate of a replica": {
			h: NewWebhook(WebhookOptions{Converters: versions.All()}), cert: leafOf(t, ca, "ruralz-control-0.ruralz-control-peers.gateways.svc"),
			want: "tls: failed to verify certificate: x509: certificate is valid for ruralz-control-0.ruralz-control-peers.gateways.svc, not ruralz-control-webhook.gateways.svc",
		},
		"a webhook of an earlier release": {
			h:    NewWebhook(WebhookOptions{Converters: earlier(t), Version: "0.3.0"}),
			want: `it does not convert to v1alpha1: Gateway conversion-check is in "ruralz.io/v1beta1", which this release of Ruralz Control (0.3.0) does not serve`,
		},
		"another path":         {h: http.NotFoundHandler(), want: "it answers 404 Not Found"},
		"a redirect":           {h: answer(http.StatusFound, ""), want: "it answers 302 Found"},
		"no JSON":              {h: answer(http.StatusOK, "<html>"), want: "its answer is no ConversionReview: "},
		"another kind":         {h: answer(http.StatusOK, `{"apiVersion":"apiextensions.k8s.io/v1","kind":"Status"}`), want: "its answer is no ConversionReview of the request"},
		"another version":      {h: answer(http.StatusOK, `{"apiVersion":"apiextensions.k8s.io/v1beta1","kind":"ConversionReview","response":{"uid":"UID"}}`), want: "its answer is no ConversionReview of the request"},
		"another request":      {h: answer(http.StatusOK, review(`{"uid":"x","result":{"status":"Success"}}`)), want: "its answer is no ConversionReview of the request"},
		"a failure":            {h: answer(http.StatusOK, review(`{"uid":"UID","result":{"status":"Failed","message":"no"}}`)), want: "it does not convert to v1alpha1: no"},
		"fewer objects":        {h: answer(http.StatusOK, review(`{"uid":"UID","result":{"status":"Success"}}`)), want: "it answers with other objects than those asked for in v1alpha1"},
		"objects as they were": {h: answer(http.StatusOK, review(`{"uid":"UID","result":{"status":"Success"},"convertedObjects":[{"apiVersion":"ruralz.io/v1beta1","kind":"Gateway","metadata":{"name":"conversion-check","uid":"UID"},"spec":{}}]}`)), want: "it answers with other objects than those asked for in v1alpha1"},
	} {
		t.Run(name, func(t *testing.T) {
			cert := tc.cert
			if cert == nil {
				cert = leafOf(t, ca, own.Host())
			}
			ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			srv := &http.Server{Handler: tc.h, ReadHeaderTimeout: time.Minute, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{*cert}}, ErrorLog: slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)}
			done := make(chan error, 1)
			go func() { done <- srv.ServeTLS(ln, "", "") }()
			t.Cleanup(func() {
				_ = srv.Close()
				<-done //nolint:errcheck // the end of ServeTLS, which Close brings about.
			})
			var asked string
			cas, at := tc.cas, tc.at
			if cas == nil {
				cas = ca.CertPEM
			}
			if at.IsZero() {
				at = start()
			}
			c := caller{now: func() time.Time { return at }, dial: func(ctx context.Context, network, address string) (net.Conn, error) {
				asked = address
				return (&net.Dialer{}).DialContext(ctx, network, ln.Addr().String())
			}}
			err = c.ask(t.Context(), own.webhook(cas), wanted)
			switch {
			case asked != strings.TrimSuffix(host, ": "):
				t.Errorf("the leader asks at %s", asked)
			case tc.want == "" && err != nil:
				t.Errorf("ask = %v", err)
			case tc.want != "" && (err == nil || !strings.HasPrefix(err.Error(), host+tc.want)):
				t.Errorf("ask = %v\nwant %s", err, host+tc.want)
			}
		})
	}
	c := caller{now: start, dial: func(context.Context, string, string) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: io.ErrUnexpectedEOF}
	}}
	if err := c.ask(t.Context(), own.webhook(ca.CertPEM), wanted); err == nil || err.Error() != host+"dial tcp: unexpected EOF" {
		t.Errorf("ask of a Service that is not reached = %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	hung := caller{now: start, dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		cancel()
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	if err := hung.ask(ctx, &kube.ConversionWebhook{Namespace: "a", Service: "b", Port: Port}, wanted); err == nil {
		t.Error("ask of a Service that hangs succeeds")
	}
}
