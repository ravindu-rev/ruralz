// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/netaddr"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// CodeWebhook is RZ-CP-018: a webhook whose signature no configured secret
// makes, or one too many.
const CodeWebhook = "RZ-CP-018"

// MaxWebhookBytes bounds a webhook's body: 25 MiB, the most GitHub sends.
const MaxWebhookBytes = 25 << 20

// The rates of webhook requests (target)
// (docs/architecture/04-control-plane-and-gitops.md "Change detection and
// pull request validation"): one source may send hookBurst at once and
// hookRate a second in the long run, and all together ten times as many.
const (
	hookBurst = 30
	hookRate  = 1
	hookAll   = 10
)

// maxSignatures bounds the signatures one webhook-signature field lists.
const maxSignatures = 16

// signingToken starts a signing token of Standard Webhooks, which GitLab
// makes: the rest is the key in base64.
const signingToken = "whsec_"

// Webhook checks a forge's request from address and fetches the
// repositories of every webhooks[] entry whose secret signed it. It is only
// a trigger: nothing of the body is read but its bytes, so a request sent
// twice costs a fetch and tells nothing. A refused request is RZ-CP-018.
func (c *Controller) Webhook(ctx context.Context, h http.Header, body io.Reader, address string) error {
	if !c.hooks.admit(netaddr.SourceOf(address)) {
		return errcode.Errorf(CodeWebhook, "too many webhook requests")
	}
	forms := signatures(h)
	if len(forms) == 0 {
		return errcode.Errorf(CodeWebhook, "the request carries no HMAC-SHA256 signature: X-Hub-Signature-256, X-Hub-Signature with sha256=, X-Gitea-Signature, "+
			"or webhook-signature with webhook-id and webhook-timestamp")
	}
	type check struct {
		source string
		mac    hash.Hash
		form   signature
	}
	var checks []check
	var sinks []io.Writer
	for _, w := range c.o.Config().Webhooks {
		secret, err := hookSecret(w)
		if err != nil {
			c.log.WarnContext(ctx, "a webhook secret cannot be read", slog.String(catalog.KeyRepository, w.Source), slog.String(catalog.KeyError, err.Error()))
			continue
		}
		for _, f := range forms {
			key, ok := f.key(secret)
			if !ok {
				continue
			}
			mac := hmac.New(sha256.New, key)
			_, _ = io.WriteString(mac, f.head)
			checks, sinks = append(checks, check{w.Source, mac, f}), append(sinks, mac)
		}
	}
	refused := errcode.Errorf(CodeWebhook, "no webhooks[] secret made the request's signature")
	if len(checks) == 0 {
		return refused
	}
	if _, err := io.Copy(io.MultiWriter(sinks...), body); err != nil {
		return err
	}
	signed := map[string]bool{}
	for _, k := range checks {
		sum := k.mac.Sum(nil)
		if slices.ContainsFunc(k.form.sums, func(s []byte) bool { return hmac.Equal(s, sum) }) {
			signed[k.source] = true
		}
	}
	if len(signed) == 0 {
		return refused
	}
	for url := range signed {
		c.kick(url)
	}
	return nil
}

// kick fetches the tracked branches of the repository at url at once.
func (c *Controller) kick(url string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, b := range c.branches {
		if b.settings.URL == url {
			wake(b.kick)
		}
	}
}

// hookSecret reads the secret of a webhooks[] entry, for each request, so a
// rotated one applies at once. An empty one would let anybody sign.
func hookSecret(w config.Webhook) (string, error) {
	b, err := readSecret(w.SecretFile)
	if err != nil {
		return "", err
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return "", errors.New("secretFile " + w.SecretFile + " is empty")
	}
	return s, nil
}

// signature is one form of signature a request carries: what it signs
// before the body, and the sums it claims.
type signature struct {
	head string
	sums [][]byte
	// token reports the form of Standard Webhooks, whose key is in a
	// signing token; the others' key is the secret's text.
	token bool
}

// key returns the key a secret signs this form with, false when it signs
// none.
func (s signature) key(secret string) ([]byte, bool) {
	if !s.token {
		return []byte(secret), true
	}
	text, ok := strings.CutPrefix(secret, signingToken)
	if !ok {
		return nil, false
	}
	key, err := base64.StdEncoding.DecodeString(text)
	return key, err == nil && len(key) > 0
}

// signatures returns the HMAC-SHA256 signatures of a request in the forms
// forges send: GitHub's and Gitea's X-Hub-Signature-256, Bitbucket's
// X-Hub-Signature, both sha256= and hexadecimal, Gitea's X-Gitea-Signature
// in hexadecimal, and the fields of Standard Webhooks, which GitLab sends
// for a signing token. A shared token sent as it is, such as X-Gitlab-Token,
// is no signature.
func signatures(h http.Header) []signature {
	var out []signature
	add := func(text string, ok bool) {
		if sum, err := hex.DecodeString(text); ok && err == nil && len(sum) == sha256.Size {
			out = append(out, signature{sums: [][]byte{sum}})
		}
	}
	add(strings.CutPrefix(h.Get("X-Hub-Signature-256"), "sha256="))
	add(strings.CutPrefix(h.Get("X-Hub-Signature"), "sha256="))
	add(h.Get("X-Gitea-Signature"), true)
	id, at := h.Get("Webhook-Id"), h.Get("Webhook-Timestamp")
	if id == "" || at == "" {
		return out
	}
	s := signature{head: id + "." + at + ".", token: true}
	for _, f := range strings.Fields(h.Get("Webhook-Signature")) {
		text, ok := strings.CutPrefix(f, "v1,")
		if sum, err := base64.StdEncoding.DecodeString(text); ok && err == nil && len(sum) == sha256.Size && len(s.sums) < maxSignatures {
			s.sums = append(s.sums, sum)
		}
	}
	if len(s.sums) > 0 {
		out = append(out, s)
	}
	return out
}

// hookLimit limits the webhook requests of each source and of all.
type hookLimit struct {
	clk clock.Clock

	mu   sync.Mutex
	all  bucket
	from map[netaddr.Source]*bucket
}

// bucket is a token bucket: what it spent of its burst at a time.
type bucket struct {
	spent float64
	at    time.Time
}

// newHookLimit returns limits nothing has used.
func newHookLimit(clk clock.Clock) *hookLimit {
	return &hookLimit{clk: clk, from: map[netaddr.Source]*bucket{}}
}

// refill returns b as it is at now, given back rate a second.
func (b bucket) refill(now time.Time, rate float64) bucket {
	return bucket{spent: max(0, b.spent-now.Sub(b.at).Seconds()*rate), at: now}
}

// admit counts a request from a source and reports whether it is within the
// limits. A source over its own limit uses nothing of the shared one, and a
// new source is remembered only within it, which bounds how many are.
func (l *hookLimit) admit(from netaddr.Source) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clk.Now()
	mine := bucket{at: now}
	if b := l.from[from]; b != nil {
		if mine = b.refill(now, hookRate); mine.spent+1 > hookBurst {
			return false
		}
	}
	all := l.all.refill(now, hookRate*hookAll)
	if all.spent+1 > hookBurst*hookAll {
		return false
	}
	all.spent++
	mine.spent++
	l.all, l.from[from] = all, &mine
	if len(l.from) > 2*hookBurst*hookAll {
		for a, b := range l.from {
			if b.refill(now, hookRate).spent == 0 {
				delete(l.from, a)
			}
		}
	}
	return true
}
