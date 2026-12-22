// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package satoken

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/config"
)

// status answers with code and an optional Retry-After.
func status(code int, retryAfter string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.WriteHeader(code)
	}
}

// document answers with v as JSON.
func document(v any) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, v) }
}

// TestKeyRotation fetches the key set again as soon as a token names a key
// it lacks, at most once every RefreshInterval.
func TestKeyRotation(t *testing.T) {
	o := newOIDC(t, "rs256")
	v, clk := verifier(o.entry())
	old, next := mint(t, "rs256", claims(o.srv.URL, nil)), mint(t, "rs256-next", claims(o.srv.URL, nil))
	if _, err := v.Verify(t.Context(), old); err != nil {
		t.Fatalf("Verify = %v", err)
	}
	for range 3 {
		if _, err := v.Verify(t.Context(), next); !errors.Is(err, ErrRefused) {
			t.Fatalf("Verify with a key not published = %v, want ErrRefused", err)
		}
	}
	if n := o.asked(keysPath); n != 1 {
		t.Fatalf("the key set was asked for %d times within the refresh interval, want once", n)
	}
	o.publish("rs256-next", "rs256")
	clk.Advance(RefreshInterval)
	for name, token := range map[string]string{"the new key": next, "the old key": old} {
		if _, err := v.Verify(t.Context(), token); err != nil {
			t.Errorf("Verify with %s after the rotation = %v", name, err)
		}
	}
	if n := o.asked(keysPath); n != 2 {
		t.Errorf("the key set was asked for %d times, want one more for the new key", n)
	}
}

// TestKeyLifetime fetches the key set again once half its life has passed,
// serves the old one until it expires, and then answers that the token
// cannot be verified.
func TestKeyLifetime(t *testing.T) {
	o := newOIDC(t, "es256")
	o.header.Set("Cache-Control", "public, max-age=1200")
	v, clk := verifier(o.entry())
	verify := func() error {
		at := clk.Now().Unix()
		_, err := v.Verify(t.Context(), mint(t, "es256", claims(o.srv.URL, map[string]any{"exp": at + 600, "nbf": at})))
		return err
	}
	steps := []struct {
		name    string
		advance time.Duration
		answer  http.HandlerFunc
		fetches int
		err     error
	}{
		{name: "the first token", fetches: 1},
		{name: "before half its life", advance: 10*time.Minute - time.Second, fetches: 1},
		{name: "after half its life", advance: time.Second, fetches: 2},
		{name: "a refresh that fails", advance: 10 * time.Minute, answer: status(http.StatusBadGateway, ""), fetches: 3},
		{name: "within the retry interval", advance: RetryInterval - time.Second, answer: status(http.StatusBadGateway, ""), fetches: 3},
		{name: "after the retry interval", advance: time.Second, answer: status(http.StatusBadGateway, ""), fetches: 4},
		{name: "once it expired", advance: 10 * time.Minute, answer: status(http.StatusBadGateway, ""), fetches: 5, err: ErrUnavailable},
		{name: "when the issuer is back", advance: RetryInterval, fetches: 6},
	}
	for _, s := range steps {
		clk.Advance(s.advance)
		o.answer(keysPath, s.answer)
		if err := verify(); !errors.Is(err, s.err) {
			t.Errorf("%s: Verify = %v, want %v", s.name, err, s.err)
		}
		if n := o.asked(keysPath); n != s.fetches {
			t.Errorf("%s: the key set was asked for %d times, want %d", s.name, n, s.fetches)
		}
	}
}

// TestLifetime reads how long a key set lives from its response.
func TestLifetime(t *testing.T) {
	for _, tc := range []struct {
		in   []string
		want time.Duration
	}{
		{nil, time.Hour},
		{[]string{"public, max-age=3600"}, time.Hour},
		{[]string{`max-age="7200"`}, 2 * time.Hour},
		{[]string{"public", "Max-Age=7200"}, 2 * time.Hour},
		{[]string{"max-age=1"}, 5 * time.Minute},
		{[]string{"max-age=4294967295"}, 6 * time.Hour},
		{[]string{"max-age=99999999999999999999"}, 6 * time.Hour},
		{[]string{"max-age=-5"}, time.Hour},
		{[]string{"max-age=soon"}, time.Hour},
		{[]string{"max-age"}, time.Hour},
		{[]string{"max-age=7200, no-cache"}, time.Hour},
		{[]string{"no-store"}, time.Hour},
	} {
		if got := lifetime(http.Header{"Cache-Control": tc.in}); got != tc.want {
			t.Errorf("lifetime(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// TestIssuerUnavailable answers that a token cannot be verified, never that
// it is refused, when its issuer's keys cannot be had, and says why.
func TestIssuerUnavailable(t *testing.T) {
	big := func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte(" "), MaxDocumentBytes+1))
	}
	many := make([]any, MaxKeys+1)
	for name, tc := range map[string]struct {
		path   string
		answer func(o *oidc) http.HandlerFunc
		want   string
	}{
		"no discovery document":   {discovery, func(*oidc) http.HandlerFunc { return status(http.StatusForbidden, "") }, "discovery document: the server answered 403 Forbidden"},
		"no key set":              {keysPath, func(*oidc) http.HandlerFunc { return status(http.StatusServiceUnavailable, "") }, "key set: the server answered 503"},
		"a document too large":    {discovery, func(*oidc) http.HandlerFunc { return big }, "over 1048576 bytes"},
		"a key set too large":     {keysPath, func(*oidc) http.HandlerFunc { return big }, "over 1048576 bytes"},
		"a document of no object": {discovery, func(*oidc) http.HandlerFunc { return document([]int{1}) }, "not a JSON object"},
		"a document not of JSON":  {discovery, func(*oidc) http.HandlerFunc { return document(json.RawMessage(`{"issuer":"a"`)) }, "discovery document"},
		"another issuer": {discovery, func(o *oidc) http.HandlerFunc {
			return document(map[string]any{"issuer": "https://other.example", "jwks_uri": o.srv.URL + keysPath})
		}, `of the issuer "https://other.example"`},
		"no jwks_uri": {discovery, func(o *oidc) http.HandlerFunc { return document(map[string]any{"issuer": o.srv.URL}) }, `jwks_uri "" is not an https URL`},
		"a jwks_uri without TLS": {discovery, func(o *oidc) http.HandlerFunc {
			return document(map[string]any{"issuer": o.srv.URL, "jwks_uri": "http://issuer.example/keys"})
		}, "not an https URL"},
		"a jwks_uri with userinfo": {discovery, func(o *oidc) http.HandlerFunc {
			return document(map[string]any{"issuer": o.srv.URL, "jwks_uri": "https://a:b@issuer.example/keys"}) //nolint:gosec // G101: a made-up password.
		}, "not an https URL"},
		"a key set of no keys":   {keysPath, func(*oidc) http.HandlerFunc { return document(map[string]any{"keys": []any{}}) }, "none of the key set's 0 keys"},
		"a key set without keys": {keysPath, func(*oidc) http.HandlerFunc { return document(map[string]any{"k": 1}) }, "no keys array"},
		"too many keys":          {keysPath, func(*oidc) http.HandlerFunc { return document(map[string]any{"keys": many}) }, "over 256 keys"},
	} {
		t.Run(name, func(t *testing.T) {
			o := newOIDC(t, "es256")
			o.answer(tc.path, tc.answer(o))
			v, _ := verifier(o.entry())
			_, err := v.Verify(t.Context(), mint(t, "es256", claims(o.srv.URL, nil)))
			if !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "the issuer "+o.srv.URL) {
				t.Errorf("Verify = %v, want ErrUnavailable naming the issuer and %q", err, tc.want)
			}
		})
	}
}

// TestIssuerTrust verifies the issuer against the entry's caFile, read
// again for every fetch, and against the system roots without one.
func TestIssuerTrust(t *testing.T) {
	o := newOIDC(t, "es256")
	token := mint(t, "es256", claims(o.srv.URL, nil))
	untrusted := o.entry()
	untrusted.CAFile = ""
	v, _ := verifier(untrusted)
	if _, err := v.Verify(t.Context(), token); !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "certificate") {
		t.Errorf("Verify without the issuer's CA = %v, want ErrUnavailable for its certificate", err)
	}
	e := o.entry()
	ca, err := os.ReadFile(e.CAFile)
	if err != nil {
		t.Fatal(err)
	}
	e.CAFile = filepath.Join(t.TempDir(), "ca.pem")
	v, clk := verifier(e)
	for _, s := range []struct {
		write []byte
		want  string
	}{{want: "the caFile"}, {write: []byte("not PEM"), want: "holds no PEM certificate"}, {write: ca}} {
		if s.write != nil {
			if err := os.WriteFile(e.CAFile, s.write, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		_, err := v.Verify(t.Context(), token)
		if s.want == "" && err != nil || s.want != "" && (!errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), s.want)) {
			t.Errorf("Verify with the caFile %q = %v, want %q", s.write, err, s.want)
		}
		clk.Advance(RetryInterval)
	}
}

// TestNoRedirect follows no redirect of an issuer.
func TestNoRedirect(t *testing.T) {
	o := newOIDC(t, "es256")
	o.answer("/elsewhere", document(map[string]any{"issuer": o.srv.URL, "jwks_uri": o.srv.URL + keysPath}))
	o.answer(discovery, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/elsewhere", http.StatusFound) })
	v, _ := verifier(o.entry())
	_, err := v.Verify(t.Context(), mint(t, "es256", claims(o.srv.URL, nil)))
	if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "answered 302 Found") || o.asked("/elsewhere") != 0 {
		t.Errorf("Verify = %v after %d requests to the redirect's target, want ErrUnavailable and none", err, o.asked("/elsewhere"))
	}
}

// TestRetryAfter waits as long as an issuer asks before the next fetch, but
// never longer than MaxRetryAfter.
func TestRetryAfter(t *testing.T) {
	for name, tc := range map[string]struct {
		value string
		wait  time.Duration
	}{
		"none":               {"", RetryInterval},
		"shorter":            {"1", RetryInterval},
		"seconds":            {"60", time.Minute},
		"a date":             {start().Add(2 * time.Minute).Format(http.TimeFormat), 2 * time.Minute},
		"a date in the past": {start().Add(-time.Hour).Format(http.TimeFormat), RetryInterval},
		"hours":              {"7200", MaxRetryAfter},
		"not a delay":        {"soon", RetryInterval},
	} {
		t.Run(name, func(t *testing.T) {
			o := newOIDC(t, "es256")
			o.answer(discovery, status(http.StatusTooManyRequests, tc.value))
			v, clk := verifier(o.entry())
			token := mint(t, "es256", claims(o.srv.URL, nil))
			for _, s := range []struct {
				advance time.Duration
				asked   int
			}{{0, 1}, {tc.wait - time.Second, 1}, {time.Second, 2}} {
				clk.Advance(s.advance)
				if _, err := v.Verify(t.Context(), token); !errors.Is(err, ErrUnavailable) {
					t.Fatalf("Verify = %v, want ErrUnavailable", err)
				}
				if n := o.asked(discovery); n != s.asked {
					t.Fatalf("%v after the first answer the issuer was asked %d times, want %d", clk.Since(start()), n, s.asked)
				}
			}
		})
	}
}

// TestSharedFetch makes one fetch for all the tokens that wait for an
// issuer, which goes on when the Node that asked for it hangs up.
func TestSharedFetch(t *testing.T) {
	o := newOIDC(t, "es256")
	reached, release := make(chan struct{}), make(chan struct{})
	o.answer(keysPath, func(w http.ResponseWriter, _ *http.Request) {
		close(reached)
		<-release
		writeJSON(w, map[string]any{"keys": []any{jwk(t, "es256", signingKeys()["es256"])}})
	})
	v, _ := verifier(o.entry())
	token := mint(t, "es256", claims(o.srv.URL, nil))
	first, hangUp := context.WithCancel(t.Context())
	errs := make(chan error, 9)
	var wg sync.WaitGroup
	defer wg.Wait()
	verify := func(ctx context.Context) {
		wg.Go(func() {
			_, err := v.Verify(ctx, token)
			errs <- err
		})
	}
	verify(first)
	<-reached
	hangUp()
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := v.Verify(gone, token); !errors.Is(err, ErrUnavailable) || !errors.Is(err, context.Canceled) {
		t.Errorf("Verify of a waiting Node that hung up = %v, want ErrUnavailable", err)
	}
	for range 8 {
		verify(t.Context())
	}
	close(release)
	for range 9 {
		if err := <-errs; err != nil {
			t.Errorf("Verify = %v, want an Admission from the shared fetch", err)
		}
	}
	if n := o.asked(keysPath); n != 1 {
		t.Errorf("the key set was asked for %d times, want once", n)
	}
}

// TestFetchTimeout gives up on an issuer that does not answer.
func TestFetchTimeout(t *testing.T) {
	o := newOIDC(t, "es256")
	o.answer(discovery, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	var logged bytes.Buffer
	clk := clocktest.New(start())
	v := New(Options{
		Entries: func() []config.ServiceAccount { return []config.ServiceAccount{o.entry()} },
		Clock:   clk, Logger: slog.New(slog.NewJSONHandler(&logged, nil)),
	})
	token := mint(t, "es256", claims(o.srv.URL, nil))
	for range 2 {
		errs := make(chan error, 1)
		go func() {
			_, err := v.Verify(t.Context(), token)
			errs <- err
		}()
		if err := clk.BlockUntil(t.Context(), 1); err != nil {
			t.Fatal(err)
		}
		clk.Advance(FetchTimeout)
		if err := <-errs; !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "no answer within 5s") {
			t.Errorf("Verify = %v, want ErrUnavailable after 5 s", err)
		}
		clk.Advance(RetryInterval)
	}
	if n := strings.Count(logged.String(), "not fetched"); n != 1 || !strings.Contains(logged.String(), `"level":"WARN"`) {
		t.Errorf("an outage logged %d warnings, want one:\n%s", n, logged.String())
	}
}

// local is a fake of the replica's own API server.
type local struct {
	issuer string
	err    error
	url    string
}

func (l local) Issuer() (string, error) { return l.issuer, l.err }

func (l local) Keys(ctx context.Context) (*http.Response, error) {
	if l.url == "" {
		return nil, errors.New("connection refused")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, l.url, http.NoBody)
	if err != nil {
		return nil, err
	}
	return http.DefaultClient.Do(req)
}

// TestLocalIssuer asks the replica's own API server for the keys of its own
// cluster, and only for those.
func TestLocalIssuer(t *testing.T) {
	const own = "https://kubernetes.default.svc.cluster.local"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/forbidden" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		writeJSON(w, map[string]any{"keys": []any{jwk(t, "rs256", signingKeys()["rs256"])}})
	}))
	t.Cleanup(api.Close)
	o := newOIDC(t, "rs256")
	entry := o.entry()
	entry.Issuer, entry.CAFile = own, ""
	for name, tc := range map[string]struct {
		local  local
		entry  config.ServiceAccount
		err    error
		reason string
		asked  int
	}{
		"its own cluster":               {local: local{issuer: own, url: api.URL}, entry: entry},
		"its own cluster refuses":       {local: local{issuer: own, url: api.URL + "/forbidden"}, entry: entry, err: ErrUnavailable, reason: "answered 403 Forbidden"},
		"its own cluster is down":       {local: local{issuer: own}, entry: entry, err: ErrUnavailable, reason: "connection refused"},
		"another cluster":               {local: local{issuer: own}, entry: o.entry(), asked: 1},
		"no token of its own":           {local: local{err: errors.New("no token file")}, entry: o.entry(), asked: 1},
		"no token of its own and no CA": {local: local{err: errors.New("no token file")}, entry: func() config.ServiceAccount { e := o.entry(); e.CAFile = ""; return e }(), err: ErrUnavailable, reason: "no token file"},
	} {
		t.Run(name, func(t *testing.T) {
			before := o.asked(discovery)
			v := New(Options{Entries: func() []config.ServiceAccount { return []config.ServiceAccount{tc.entry} }, Local: tc.local, Clock: clocktest.New(start())})
			got, err := v.Verify(t.Context(), mint(t, "rs256", claims(tc.entry.Issuer, nil)))
			if !errors.Is(err, tc.err) || err == nil && got.Cluster != "prod-eu" || err != nil && !strings.Contains(err.Error(), tc.reason) {
				t.Errorf("Verify = %+v, %v; want %v naming %q", got, err, tc.err, tc.reason)
			}
			if n := o.asked(discovery) - before; n != tc.asked {
				t.Errorf("the other issuer was asked %d times, want %d", n, tc.asked)
			}
		})
	}
}

// TestIssuerWithPath asks for the discovery document below the issuer's
// path, whose trailing slash is dropped.
func TestIssuerWithPath(t *testing.T) {
	o := newOIDC(t, "es256")
	issuer := o.srv.URL + "/tenant/1/"
	o.answer("/tenant/1"+discovery, document(map[string]any{"issuer": issuer, "jwks_uri": o.srv.URL + keysPath}))
	e := o.entry()
	e.Issuer = issuer
	v, _ := verifier(e)
	if _, err := v.Verify(t.Context(), mint(t, "es256", claims(issuer, nil))); err != nil {
		t.Errorf("Verify = %v", err)
	}
}

// TestUsableKeys keeps the keys of a key set that verify tokens and drops
// the others.
func TestUsableKeys(t *testing.T) {
	weak, err := rsa.GenerateKey(rand.Reader, 1024) //nolint:gosec // G403: a key under the floor, which must not be used
	if err != nil {
		t.Fatal(err)
	}
	p224, err := ecdsa.GenerateKey(elliptic.P224(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	with := func(kid string, k crypto.Signer, edits map[string]any) map[string]any {
		out := jwk(t, kid, k)
		for name, v := range edits {
			if v == nil {
				delete(out, name)
				continue
			}
			out[name] = v
		}
		return out
	}
	rs, es := signingKeys()["rs256"], signingKeys()["es256"]
	for name, tc := range map[string]struct {
		key  any
		want string
	}{
		"RSA":                     {with("a", rs, nil), algRS256},
		"RSA without alg and use": {with("a", rs, map[string]any{"alg": nil, "use": nil}), algRS256},
		"ECDSA":                   {with("a", es, map[string]any{"key_ops": []string{"verify"}}), algES256},
		"P-384":                   {with("a", signingKeys()["es384"], nil), algES384},
		"P-521":                   {with("a", signingKeys()["es512"], nil), algES512},
		"no kid":                  {with("", rs, map[string]any{"kid": nil}), ""},
		"for encryption":          {with("a", rs, map[string]any{"use": "enc"}), ""},
		"to sign with":            {with("a", rs, map[string]any{"key_ops": []string{"sign"}}), ""},
		"a private key":           {with("a", es, map[string]any{"d": "AQ"}), ""},
		"another algorithm":       {with("a", rs, map[string]any{"alg": "PS256"}), ""},
		"another curve's alg":     {with("a", es, map[string]any{"alg": algES384}), ""},
		"a short RSA key":         {with("a", weak, nil), ""},
		"an even exponent":        {with("a", rs, map[string]any{"e": "AAI"}), ""},
		"an exponent of one":      {with("a", rs, map[string]any{"e": "AQ"}), ""},
		"a huge exponent":         {with("a", rs, map[string]any{"e": "AQAAAAAB"}), ""},
		"a modulus not base64url": {with("a", rs, map[string]any{"n": "+/"}), ""},
		"another curve":           {with("a", p224, map[string]any{"alg": nil}), ""},
		"a point off the curve":   {with("a", es, map[string]any{"y": jwk(t, "a", es)["x"]}), ""},
		"a short coordinate":      {with("a", es, map[string]any{"x": "AQ"}), ""},
		"a symmetric key":         {map[string]any{"kty": "oct", "kid": "a", "k": "c2VjcmV0"}, ""},
		"not an object":           {"a", ""},
	} {
		t.Run(name, func(t *testing.T) {
			doc, err := json.Marshal(map[string]any{"keys": []any{tc.key, with("a", signingKeys()["rs256-next"], nil)}})
			if err != nil {
				t.Fatal(err)
			}
			keys, err := parseKeys(doc)
			if err != nil || len(keys) != 1 {
				t.Fatalf("parseKeys = %d keys, %v; want one", len(keys), err)
			}
			kept := keys["a"].pub
			if tc.want == "" {
				if !signingKeys()["rs256-next"].Public().(*rsa.PublicKey).Equal(kept) {
					t.Errorf("parseKeys kept %v, want the usable key that follows", tc.key)
				}
				return
			}
			if keys["a"].alg != tc.want || signingKeys()["rs256-next"].Public().(*rsa.PublicKey).Equal(kept) {
				t.Errorf("parseKeys kept a key for %q, want the first one, for %s", keys["a"].alg, tc.want)
			}
		})
	}
}

// TestSignatureLength refuses an ECDSA signature that is not two
// coordinates long, such as one in ASN.1.
func TestSignatureLength(t *testing.T) {
	k := signingKeys()["es256"].(*ecdsa.PrivateKey)
	usable, ok := parseKey(jwk(t, "a", k))
	if !ok {
		t.Fatal("the key is not usable")
	}
	for _, n := range []int{0, 63, 65, 70, 128} {
		if usable.verify([]byte("input"), make([]byte, n)) {
			t.Errorf("a signature of %s bytes verifies", strconv.Itoa(n))
		}
	}
	if (key{}).verify([]byte("input"), []byte("signature")) {
		t.Error("the zero key verifies")
	}
}
