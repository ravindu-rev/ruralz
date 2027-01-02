// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/netaddr"
)

// secretFile writes a webhook secret.
func secretFile(t *testing.T, secret string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(path, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// sumOf returns the HMAC-SHA256 of body under key.
func sumOf(key, body string) []byte {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(body))
	return mac.Sum(nil)
}

// header returns a request's fields from pairs.
func header(pairs ...string) http.Header {
	h := http.Header{}
	for pair := range slices.Chunk(pairs, 2) {
		h.Set(pair[0], pair[1])
	}
	return h
}

// TestWebhookSignatures accepts each form of HMAC-SHA256 a forge sends, on
// the examples GitHub and Standard Webhooks publish, and nothing else.
func TestWebhookSignatures(t *testing.T) {
	const (
		hub       = "757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17"
		hubSecret = "It's a Secret to Everybody"
		hubBody   = "Hello, World!"
		std       = "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE="
		stdSecret = "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw" //nolint:gosec // G101: the published example of Standard Webhooks.
		stdBody   = `{"test": 2432232314}`
		stdID     = "msg_p5jXN8AQM9LWM0D4loKWxJek"
		stdAt     = "1614265330"
	)
	standard := func(signature string) http.Header {
		return header("webhook-id", stdID, "webhook-timestamp", stdAt, "webhook-signature", signature)
	}
	for _, tt := range []struct {
		name, secret, body string
		h                  http.Header
		ok                 bool
	}{
		{"X-Hub-Signature-256", hubSecret, hubBody, header("X-Hub-Signature-256", "sha256="+hub), true},
		{"X-Hub-Signature", hubSecret, hubBody, header("X-Hub-Signature", "sha256="+hub), true},
		{"X-Gitea-Signature", hubSecret, hubBody, header("X-Gitea-Signature", hub), true},
		{"beside a SHA-1 signature", hubSecret, hubBody, header("X-Hub-Signature", "sha1=01dc10d0c83e72ed246219cdd91669667fe2ca59", "X-Hub-Signature-256", "sha256="+hub), true},
		{"a secret that ends in a newline", hubSecret + "\n", hubBody, header("X-Hub-Signature-256", "sha256="+hub), true},
		{"Standard Webhooks", stdSecret, stdBody, standard(std), true},
		{"Standard Webhooks while a key rotates", stdSecret, stdBody, standard("v1a,AAAA v1,AAAA " + "v1," + base64.StdEncoding.EncodeToString(make([]byte, 32)) + " " + std), true},
		{"a signing token as the text of a secret", stdSecret, hubBody, header("X-Hub-Signature-256", "sha256="+hex.EncodeToString(sumOf(stdSecret, hubBody))), true},
		{"another body", hubSecret, hubBody + "!", header("X-Hub-Signature-256", "sha256="+hub), false},
		{"another secret", "It's a secret to nobody", hubBody, header("X-Hub-Signature-256", "sha256="+hub), false},
		{"another id", stdSecret, stdBody, header("webhook-id", "msg_1", "webhook-timestamp", stdAt, "webhook-signature", std), false},
		{"no timestamp", stdSecret, stdBody, header("webhook-id", stdID, "webhook-signature", std), false},
		{"a plain secret for a signing token", "MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw", stdBody, standard(std), false},
		{"a signing token that is not base64", "whsec_*", stdBody, standard(std), false},
		{"an empty signing token", "whsec_", stdBody, standard("v1," + base64.StdEncoding.EncodeToString(sumOf("", stdID+"."+stdAt+"."+stdBody))), false},
		{"an empty secret", "\n", hubBody, header("X-Hub-Signature-256", "sha256="+hex.EncodeToString(sumOf("", hubBody))), false},
		{"SHA-1 alone", hubSecret, hubBody, header("X-Hub-Signature", "sha1=01dc10d0c83e72ed246219cdd91669667fe2ca59"), false},
		{"a cut signature", hubSecret, hubBody, header("X-Hub-Signature-256", "sha256="+hub[:32]), false},
		{"GitLab's secret token", hubSecret, hubBody, header("X-Gitlab-Token", hubSecret), false},
		{"nothing", hubSecret, hubBody, http.Header{}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := &Controller{hooks: newHookLimit(clocktest.New(time.Unix(0, 0))), log: slog.New(slog.DiscardHandler)}
			c.o.Config = func() *config.Config {
				return &config.Config{Webhooks: []config.Webhook{{Source: "https://git.example/shop", SecretFile: secretFile(t, tt.secret)}}}
			}
			err := c.Webhook(t.Context(), tt.h, strings.NewReader(tt.body), "192.0.2.1")
			if (err == nil) != tt.ok || !tt.ok && codeOf(err) != CodeWebhook {
				t.Errorf("Webhook = %v, want it accepted: %t", err, tt.ok)
			}
		})
	}
}

// TestWebhookBody passes on the error of a body that ends early or passes
// the limit of the request.
func TestWebhookBody(t *testing.T) {
	c := &Controller{hooks: newHookLimit(clocktest.New(time.Unix(0, 0))), log: slog.New(slog.DiscardHandler)}
	path := secretFile(t, "s")
	c.o.Config = func() *config.Config { return &config.Config{Webhooks: []config.Webhook{{SecretFile: path}}} }
	cut := errors.New("cut off")
	h := header("X-Hub-Signature-256", "sha256="+strings.Repeat("0", 64))
	if err := c.Webhook(t.Context(), h, iotest.ErrReader(cut), "192.0.2.1"); !errors.Is(err, cut) {
		t.Errorf("Webhook = %v, want the body's error", err)
	}
	// Without a secret that could make the signature the body is not read.
	path += "x"
	if err := c.Webhook(t.Context(), h, iotest.ErrReader(cut), "192.0.2.1"); codeOf(err) != CodeWebhook {
		t.Errorf("Webhook without a readable secret = %v, want RZ-CP-018", err)
	}
}

// TestWebhookFetches fetches the repositories whose secret signed the
// request, soon after a fetch and at most every kickGap, and no other.
func TestWebhookFetches(t *testing.T) {
	r := newRig(t)
	payments := r.server.Create("payments")
	other := commitText(t, payments, "payments", map[string]string{"bundle/ruralz.yaml": gatewayDoc})
	r.cfg.Git.Bundles = []config.GitBundle{{Repository: r.repository(t, "payments"), Directory: "bundle", Environments: []string{"payments"}}}
	r.cfg.Webhooks = []config.Webhook{
		{Source: r.server.URL("shop"), SecretFile: secretFile(t, "one")}, {Source: r.server.URL("payments"), SecretFile: secretFile(t, "two")},
	}
	first := r.commit(t, "first", shop(map[string]string{"control/payments.yaml": paymentsDoc}))
	r.lead(t)
	r.built(t, "payments", other)
	r.built(t, "prod", first)
	r.due(t, PollInterval)
	hook := func(secret string) {
		t.Helper()
		if err := r.Webhook(t.Context(), header("X-Hub-Signature-256", "sha256="+hex.EncodeToString(sumOf(secret, "push"))), strings.NewReader("push"), "192.0.2.1"); err != nil {
			t.Fatal(err)
		}
	}
	second := r.commit(t, "second", map[string]string{"bundle/routes.yaml": strings.Replace(routeDoc, "/orders", "/v2", 1)})
	commitText(t, payments, "second", map[string]string{"bundle/more.yaml": upstreamDoc})
	// Many requests at once are one fetch, when the last one is kickGap old.
	for range 5 {
		hook("one")
	}
	r.advance(t, kickGap)
	r.built(t, "prod", second)
	r.due(t, PollInterval)
	r.halt()
	if n := len(r.origin.Requests()); n != 2 {
		t.Errorf("shop was fetched %d times, want twice", n)
	}
	if n := len(payments.Requests()); n != 1 {
		t.Errorf("payments was fetched %d times, want once", n)
	}
}

// TestWebhookLimitsPerSource: the limit of an address counts all addresses of
// one /64 of IPv6 as one, an IPv4 address and its IPv6 notation too, and each
// link-local address by itself.
func TestWebhookLimitsPerSource(t *testing.T) {
	for _, tt := range []struct {
		name, a, b string
		one        bool
	}{
		{"two addresses of one /64", "[2001:db8:1:2::1]:50001", "[2001:db8:1:2:a:b:c:d]:50002", true},
		{"two /64s", "[2001:db8:1:2::1]:50001", "[2001:db8:1:3::1]:50001", false},
		{"an IPv4 address in both notations", "192.0.2.7:50001", "[::ffff:192.0.2.7]:50002", true},
		{"two hosts of one link", "[fe80::1%eth0]:50001", "[fe80::2%eth0]:50001", false},
	} {
		c := &Controller{hooks: newHookLimit(clocktest.New(time.Unix(0, 0)))}
		limited := func(address string) bool {
			// No request is signed, so the limit alone tells them apart.
			return strings.Contains(c.Webhook(t.Context(), http.Header{}, http.NoBody, address).Error(), "too many webhook requests")
		}
		for range hookBurst {
			if limited(tt.a) {
				t.Fatalf("%s: the first address is refused within its burst", tt.name)
			}
		}
		if got := limited(tt.b); got != tt.one {
			t.Errorf("%s: the second address is over the limit after the burst of the first: %v", tt.name, got)
		}
	}
}

// TestWebhookLimits refuses an address that sends too much, and everyone
// once all addresses do, and lets each back in as time passes.
func TestWebhookLimits(t *testing.T) {
	clk := clocktest.New(time.Unix(0, 0))
	l := newHookLimit(clk)
	admitted := func(from netaddr.Source, n int) int {
		out := 0
		for range n {
			if l.admit(from) {
				out++
			}
		}
		return out
	}
	if n := admitted("a", 100); n != hookBurst {
		t.Errorf("one address sent %d at once, want %d", n, hookBurst)
	}
	if n := admitted("b", 1); n != 1 {
		t.Error("another address was refused with the first")
	}
	clk.Advance(10 * time.Second)
	if n := admitted("a", 100); n != 10*hookRate {
		t.Errorf("one address sent %d after 10 s, want %d", n, 10*hookRate)
	}
	clk.Advance(time.Hour)
	total := 0
	for i := range 2 * hookBurst * hookAll {
		total += admitted(netaddr.Source(fmt.Sprint(i)), 1)
	}
	if total != hookBurst*hookAll {
		t.Errorf("all addresses sent %d at once, want %d", total, hookBurst*hookAll)
	}
	if n := len(l.from); n > hookBurst*hookAll+2 {
		t.Errorf("%d addresses are remembered, want those admitted", n)
	}
	for i := range 20 {
		clk.Advance(time.Minute)
		for j := range hookBurst * hookAll {
			l.admit(netaddr.Source(fmt.Sprint(i, "-", j)))
		}
	}
	if n := len(l.from); n > 3*hookBurst*hookAll {
		t.Errorf("%d addresses are remembered, want the recent ones", n)
	}
}
