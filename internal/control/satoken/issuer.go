// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package satoken

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
)

// Fetches of an issuer's keys, each number a target
// (docs/architecture/04-control-plane-and-gitops.md "Enrollment and mTLS").
const (
	// FetchTimeout bounds one fetch, both its requests included.
	FetchTimeout = 5 * time.Second
	// RefreshInterval spaces the fetches that unknown keys ask for.
	RefreshInterval = 30 * time.Second
	// RetryInterval is how long after a failed fetch the next one may
	// start.
	RetryInterval = 5 * time.Second
	// MaxRetryAfter bounds how long an issuer's Retry-After defers it.
	MaxRetryAfter = 5 * time.Minute
	// MinLifetime and MaxLifetime bound what a response's max-age makes of
	// a key set's life, and DefaultLifetime stands in for a missing one.
	MinLifetime     = 5 * time.Minute
	MaxLifetime     = 6 * time.Hour
	DefaultLifetime = time.Hour
)

// discoveryPath is where an issuer publishes its discovery document
// (OpenID Connect Discovery 1.0 section 4).
const discoveryPath = "/.well-known/openid-configuration"

// userAgent names Ruralz Control to an issuer.
const userAgent = "ruralz-control"

// maxHeaderBytes caps the header of an issuer's response.
const maxHeaderBytes = 64 << 10

// errTimeout ends a fetch that takes longer than FetchTimeout.
var errTimeout = fmt.Errorf("no answer within %v", FetchTimeout)

// source is where an entry's keys come from: its issuer, reached with its
// CA bundle.
type source struct{ issuer, caFile string }

// sourceOf returns the source of an entry.
func sourceOf(e config.ServiceAccount) source { return source{issuer: e.Issuer, caFile: e.CAFile} }

// issuer holds the keys of one source.
type issuer struct {
	source source

	mu   sync.Mutex
	keys *keySet // of the last good fetch
	// next is when a fetch may start again.
	next time.Time
	// err is why the last fetch failed; nil after a good one.
	err error
	// flight is closed when the fetch in flight ends; nil without one.
	flight chan struct{}
}

// issuer returns the state of s, one of the sources of entries, and forgets
// the sources no entry has any more.
func (v *Verifier) issuer(entries []config.ServiceAccount, s source) *issuer {
	v.mu.Lock()
	defer v.mu.Unlock()
	for known := range v.issuers {
		if !slices.ContainsFunc(entries, func(e config.ServiceAccount) bool { return sourceOf(e) == known }) {
			delete(v.issuers, known)
		}
	}
	i := v.issuers[s]
	if i == nil {
		i = &issuer{source: s}
		v.issuers[s] = i
	}
	return i
}

// key returns i's key kid. It fetches the key set, or waits for the fetch
// in flight, when there is none, when it lacks the key and when it has
// lived half its life, which a known key outlasts if the fetch fails.
func (v *Verifier) key(ctx context.Context, i *issuer, kid string) (key, error) {
	for {
		i.mu.Lock()
		now := v.clock.Now()
		set := i.keys
		if set != nil && !now.Before(set.expires) {
			set = nil
		}
		k, known := set.lookup(kid)
		if known && now.Before(set.refresh) {
			i.mu.Unlock()
			return k, nil
		}
		if i.flight == nil && !now.Before(i.next) {
			i.flight = make(chan struct{})
			i.mu.Unlock()
			v.refresh(ctx, i)
			continue
		}
		flight, err := i.flight, i.err
		i.mu.Unlock()
		switch {
		case known:
			return k, nil
		case flight != nil:
			select {
			case <-flight:
			case <-ctx.Done():
				return key{}, fmt.Errorf("%w: %w", ErrUnavailable, ctx.Err())
			}
		case err != nil:
			return key{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
		default:
			return key{}, fmt.Errorf("%w: its issuer has no key %s", ErrRefused, clip(kid))
		}
	}
}

// refresh fetches i's key set and ends the flight its caller announced. It
// goes on when the Node whose token asked for it hangs up, since the tokens
// of others may wait for it, and ends within FetchTimeout.
func (v *Verifier) refresh(ctx context.Context, i *issuer) {
	err := errors.New("the fetch did not finish")
	var set *keySet
	var after time.Duration
	ctx = context.WithoutCancel(ctx)
	defer func() {
		i.mu.Lock()
		defer i.mu.Unlock()
		now := v.clock.Now()
		if err != nil {
			err = fmt.Errorf("the keys of the issuer %s: %w", i.source.issuer, err)
			// An outage is one warning, however long it lasts.
			level := slog.LevelWarn
			if i.err != nil {
				level = slog.LevelDebug
			}
			v.log.Log(ctx, level, "service account issuer keys not fetched", slog.String(catalog.KeyError, err.Error()))
			i.next = now.Add(max(RetryInterval, after))
		} else {
			i.keys, i.next = set, now.Add(RefreshInterval)
		}
		i.err = err
		close(i.flight)
		i.flight = nil
	}()
	set, after, err = v.fetch(ctx, i.source)
}

// fetch reads the key set of s. After a failure, after is how long the
// server asked to wait.
func (v *Verifier) fetch(ctx context.Context, s source) (set *keySet, after time.Duration, err error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	timer := v.clock.AfterFunc(FetchTimeout, func() { cancel(errTimeout) })
	defer timer.Stop()
	defer func() {
		if err != nil && errors.Is(context.Cause(ctx), errTimeout) {
			err = errTimeout
		}
	}()
	began := v.clock.Now()
	body, header, err := v.document(ctx, s)
	if err != nil {
		return nil, retryAfter(header, began), err
	}
	keys, err := parseKeys(body)
	if err != nil {
		return nil, 0, err
	}
	life := lifetime(header)
	return &keySet{keys: keys, refresh: began.Add(life / 2), expires: began.Add(life)}, 0, nil
}

// document returns the key set document of s and its response header: from
// the replica's own API server when s is that cluster's issuer, else by
// discovery.
func (v *Verifier) document(ctx context.Context, s source) ([]byte, http.Header, error) {
	var ownErr error
	if v.local != nil {
		own, err := v.local.Issuer()
		if err == nil && own == s.issuer {
			resp, err := v.local.Keys(ctx)
			if err != nil {
				return nil, nil, err
			}
			defer func() { _ = resp.Body.Close() }()
			return read(resp)
		}
		ownErr = err
	}
	body, header, err := discover(ctx, s)
	if err != nil && ownErr != nil {
		// Without the replica's own token nobody knows whether s is its own
		// cluster, whose API server refuses a request without one.
		err = fmt.Errorf("%w (the replica's own service account token: %w)", err, ownErr)
	}
	return body, header, err
}

// discover returns the key set document of s by OpenID Connect discovery,
// without credentials.
func discover(ctx context.Context, s source) ([]byte, http.Header, error) {
	roots, err := caRoots(s.caFile)
	if err != nil {
		return nil, nil, err
	}
	transport := &http.Transport{
		Proxy:                  http.ProxyFromEnvironment,
		TLSClientConfig:        tlsconf.Client(roots),
		ForceAttemptHTTP2:      true,
		MaxResponseHeaderBytes: maxHeaderBytes,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	body, header, err := get(ctx, client, strings.TrimSuffix(s.issuer, "/")+discoveryPath)
	if err != nil {
		return nil, header, fmt.Errorf("the discovery document: %w", err)
	}
	doc, err := object(body, 4*MaxDocumentBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("the discovery document: %w", err)
	}
	if named, _ := doc["issuer"].(string); named != s.issuer {
		return nil, nil, fmt.Errorf("the discovery document is of the issuer %s", clip(named))
	}
	at, _ := doc["jwks_uri"].(string)
	u, err := url.Parse(at)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return nil, nil, fmt.Errorf("the discovery document's jwks_uri %s is not an https URL", clip(at))
	}
	body, header, err = get(ctx, client, u.String())
	if err != nil {
		return nil, header, fmt.Errorf("the key set: %w", err)
	}
	return body, header, nil
}

// caRoots returns the certificates of an entry's caFile, which is read for
// every fetch, so a renewed bundle needs no reload; nil, the system roots,
// without one.
func caRoots(caFile string) (*x509.CertPool, error) {
	if caFile == "" {
		return nil, nil
	}
	pem, err := os.ReadFile(caFile) //nolint:gosec // G304: a path of the process configuration
	if err != nil {
		return nil, fmt.Errorf("the caFile: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("the caFile %s holds no PEM certificate", caFile)
	}
	return roots, nil
}

// get reads the document at u with client.
func get(ctx context.Context, client *http.Client, u string) ([]byte, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	return read(resp)
}

// read returns the body of a 200 response, at most MaxDocumentBytes; any
// other status is an error. The header is returned either way.
func read(resp *http.Response) ([]byte, http.Header, error) {
	if resp.StatusCode != http.StatusOK {
		return nil, resp.Header, fmt.Errorf("the server answered %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxDocumentBytes+1))
	if err != nil {
		return nil, resp.Header, err
	}
	if len(body) > MaxDocumentBytes {
		return nil, resp.Header, fmt.Errorf("the response is over %d bytes", MaxDocumentBytes)
	}
	return body, resp.Header, nil
}

// lifetime returns how long a key set with the response header h lives: the
// max-age of its Cache-Control within MinLifetime and MaxLifetime, or
// DefaultLifetime without one or with no-cache or no-store.
func lifetime(h http.Header) time.Duration {
	life := DefaultLifetime
	for d := range strings.SplitSeq(strings.Join(h.Values("Cache-Control"), ","), ",") {
		name, arg, _ := strings.Cut(strings.TrimSpace(d), "=")
		switch strings.ToLower(name) {
		case "no-cache", "no-store":
			return DefaultLifetime
		case "max-age":
			if d, ok := deltaSeconds(strings.Trim(arg, `"`)); ok {
				life = min(max(d, MinLifetime), MaxLifetime)
			}
		}
	}
	return life
}

// retryAfter returns how long after now the response header h asks to wait
// (RFC 9110 section 10.2.3), at most MaxRetryAfter; 0 when it does not.
func retryAfter(h http.Header, now time.Time) time.Duration {
	v := h.Get("Retry-After")
	d, ok := deltaSeconds(v)
	if !ok {
		at, err := http.ParseTime(v)
		if err != nil {
			return 0
		}
		d = max(at.Sub(now), 0)
	}
	return min(d, MaxRetryAfter)
}

// deltaSeconds reads a number of seconds written in digits alone; one past
// 1<<31 reads as that (RFC 9111 section 1.2.2).
func deltaSeconds(s string) (time.Duration, bool) {
	if s == "" || strings.Trim(s, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		n = math.MaxInt64 // digits alone fail only by their range
	}
	return time.Duration(min(n, 1<<31)) * time.Second, true
}
