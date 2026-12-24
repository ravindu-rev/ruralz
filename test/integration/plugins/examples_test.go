// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package plugins

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/pluginbuild"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// TestExamples runs every example Plugin, in each language, on ruralzd.
func TestExamples(t *testing.T) {
	for _, lang := range languages() {
		t.Run(lang, func(t *testing.T) {
			b := builds[lang]
			pluginbuild.Check(t, b.err)
			t.Run("header-rewrite and hmac-auth", func(t *testing.T) { testRewriteAndHMAC(t, b.modules) })
			t.Run("consumer-counter", func(t *testing.T) { testCounter(t, b.modules) })
		})
	}
}

// refHMACKey is the secret the hmac-auth README's Policy names.
const refHMACKey = "file:/etc/ruralz/secrets/hmac-key"

// testRewriteAndHMAC runs header-rewrite and hmac-auth on one Node.
func testRewriteAndHMAC(t *testing.T, modules map[string][]byte) {
	w := newWorld(t, modules, "header-rewrite", "hmac-auth")
	key := []byte(w.top.Canary())
	n := w.node(t, bundle(
		gatewayDoc(""),
		upstreamDoc(w.mock.Addr()),
		readmeYAML(t, "header-rewrite", w.images["header-rewrite"]),
		// A value with JSON escapes and a non-ASCII rune: the guest reads
		// rz_configure's canonical JSON, not a raw copy of the YAML.
		pluginPolicyDoc("escaped-header", "header-rewrite", "    name: x-escaped\n    value: \"va\\\"l\\\\u\u00e9\"\n"),
		readmeYAML(t, "hmac-auth", w.images["hmac-auth"]),
		routeDoc("rewrite", "/rewrite", "tenant-header"),
		routeDoc("escaped", "/escaped", "escaped-header"),
		routeDoc("signed", "/signed", "signed-requests"),
	), topology.NodeOptions{Secrets: map[string][]byte{refHMACKey: key}})
	c := w.top.HTTPClient()
	web := n.URL("web")

	t.Run("header-rewrite replaces the client's value", func(t *testing.T) {
		if a := send(t, c, http.MethodGet, web+"/rewrite", http.Header{"X-Tenant": {"evil"}}, ""); a.status != http.StatusOK {
			t.Fatalf("GET /rewrite = %d %q, want 200", a.status, a.body)
		}
		if got := lastRequest(t, w.mock, "/rewrite").Header.Values("X-Tenant"); len(got) != 1 || got[0] != "acme" {
			t.Errorf("the Upstream got x-tenant %q, want only the configured acme", got)
		}
	})
	t.Run("header-rewrite reads escaped config strings", func(t *testing.T) {
		if a := send(t, c, http.MethodGet, web+"/escaped", nil, ""); a.status != http.StatusOK {
			t.Fatalf("GET /escaped = %d %q, want 200", a.status, a.body)
		}
		if got := lastRequest(t, w.mock, "/escaped").Header.Get("X-Escaped"); got != "va\"l\\u\u00e9" {
			t.Errorf("the Upstream got x-escaped %q, want %q", got, "va\"l\\u\u00e9")
		}
	})

	// The Node reads the controllable clock, which stays put while the
	// cases run.
	now := w.top.Now().Unix()
	sign := func(ts, body string) string {
		m := hmac.New(sha256.New, key)
		m.Write([]byte(ts + "." + body))
		return hex.EncodeToString(m.Sum(nil))
	}
	signed := func(ts int64, body string) http.Header {
		s := strconv.FormatInt(ts, 10)
		return http.Header{"X-Signature-Timestamp": {s}, "X-Signature": {sign(s, body)}}
	}
	const body = `{"order":1}`
	for _, tc := range []struct {
		name   string
		header http.Header
		body   string
		want   int
	}{
		{name: "a valid signature", header: signed(now, body), body: body, want: http.StatusOK},
		{name: "a signature at the tolerance in the past", header: signed(now-300, body), body: body, want: http.StatusOK},
		{name: "a signature at the tolerance in the future", header: signed(now+300, body), body: body, want: http.StatusOK},
		{name: "a stale timestamp", header: signed(now-301, body), body: body, want: http.StatusUnauthorized},
		{name: "a timestamp too far ahead", header: signed(now+301, body), body: body, want: http.StatusUnauthorized},
		{name: "no signature", body: body, want: http.StatusUnauthorized},
		{name: "a signature of another body", header: signed(now, `{"order":2}`), body: body, want: http.StatusUnauthorized},
		{name: "a signature that is no hexadecimal", header: http.Header{"X-Signature-Timestamp": {strconv.FormatInt(now, 10)}, "X-Signature": {"zz"}}, body: body, want: http.StatusUnauthorized},
		{name: "a timestamp that is no integer", header: http.Header{"X-Signature-Timestamp": {"soon"}, "X-Signature": {sign("soon", body)}}, body: body, want: http.StatusUnauthorized},
	} {
		t.Run("hmac-auth: "+tc.name, func(t *testing.T) {
			before := len(w.mock.Requests())
			a := send(t, c, http.MethodPost, web+"/signed", tc.header, tc.body)
			if a.status != tc.want {
				t.Fatalf("POST /signed = %d %q, want %d", a.status, a.body, tc.want)
			}
			reached := len(w.mock.Requests()) > before
			switch {
			case tc.want == http.StatusOK && (!reached || string(lastRequest(t, w.mock, "/signed").Body) != tc.body):
				t.Error("a verified request did not reach the Upstream with its body")
			case tc.want != http.StatusOK && (reached || a.body != "invalid request signature\n"):
				t.Errorf("a refused request reached the Upstream %v, answer %q", reached, a.body)
			}
		})
	}
}

// testCounter runs consumer-counter behind auth.api-key on a Node with a
// State Store.
func testCounter(t *testing.T, modules map[string][]byte) {
	w := newWorld(t, modules, "consumer-counter")
	w.top.StartStateStore("main", topology.StateStoreOptions{})
	keys := map[string]string{"alice": w.top.Canary(), "bob": w.top.Canary()}
	consumer := func(name string) string {
		return fmt.Sprintf("apiVersion: ruralz/v1alpha1\nkind: Consumer\nmetadata:\n  name: %s\nspec:\n  credentials:\n    apiKeys:\n      - name: main\n        secretRef: {provider: file, name: \"/etc/ruralz/keys/%s\"}\n", name, name)
	}
	n := w.node(t, bundle(
		gatewayDoc("  stateStore:\n    driver: redis\n    url: "+fileRef("/etc/ruralz/state-store-url")+"\n"),
		upstreamDoc(w.mock.Addr()),
		readmeYAML(t, "consumer-counter", w.images["consumer-counter"]),
		consumer("alice"),
		consumer("bob"),
		"apiVersion: ruralz/v1alpha1\nkind: Policy\nmetadata:\n  name: api-key\nspec:\n  type: auth.api-key\n  config:\n    header: x-api-key\n",
		routeDoc("counted", "/counted", "api-key", "count-requests"),
		routeDoc("anonymous", "/anonymous", "count-requests"),
	), topology.NodeOptions{
		Secrets: map[string][]byte{
			"file:/etc/ruralz/keys/alice": []byte(keys["alice"]),
			"file:/etc/ruralz/keys/bob":   []byte(keys["bob"]),
		},
		StateStoreURLs: map[string]string{"file:/etc/ruralz/state-store-url": "main"},
	})
	c := w.top.HTTPClient()
	web := n.URL("web")

	for i, step := range []struct{ consumer, want string }{
		{"alice", "1"}, {"alice", "2"}, {"bob", "1"}, {"alice", "3"}, {"bob", "2"},
	} {
		a := send(t, c, http.MethodGet, web+"/counted", http.Header{"X-Api-Key": {keys[step.consumer]}}, "")
		if a.status != http.StatusOK || a.header.Get("X-Consumer-Count") != step.want {
			t.Fatalf("request %d of %s = %d with x-consumer-count %q, want 200 with %s", i, step.consumer, a.status, a.header.Get("X-Consumer-Count"), step.want)
		}
	}
	a := send(t, c, http.MethodGet, web+"/anonymous", nil, "")
	if a.status != http.StatusOK || a.header.Values("X-Consumer-Count") != nil {
		t.Errorf("a request without a Consumer = %d with x-consumer-count %q, want 200 without the header", a.status, a.header.Values("X-Consumer-Count"))
	}
}
