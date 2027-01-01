// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package satoken verifies the Kubernetes service account tokens that
// enroll Nodes (docs/architecture/04-control-plane-and-gitops.md
// "Enrollment and mTLS"). A Node's pod presents the token the kubelet
// projects for it instead of one that ruralz node token minted, and an
// enrollment.serviceAccounts[] entry of the process configuration admits it
// into its Cluster: the entry's issuer signed it, for the entry's audience
// and one of the entry's subjects.
//
// # A token
//
// A token is a JWS compact token of at most MaxTokenBytes, signed with an
// algorithm Kubernetes signs with: RS256, ES256, ES384 or ES512. It names
// its key by kid, no critical header, and expires within MaxExpiry, so that
// only a short-lived token enrolls; exp and nbf hold with ClockSkew. What
// its unverified claims say decides which entry's issuer is asked for keys,
// so a token no entry could admit costs no request.
//
// # Keys
//
// An issuer's keys come from it by OpenID Connect discovery: the document
// at .well-known/openid-configuration below the issuer URL, which must name
// that issuer, and the key set at its jwks_uri, both over verified TLS,
// without credentials and without following a redirect. The API server of
// the cluster Ruralz Control itself runs in answers only service accounts
// by default, so that one issuer's key set is asked of the API server with
// the replica's own service account (Local), and no other server ever sees
// that credential.
//
// A key set is fetched when a token needs it, lives as long as its response
// allows within MinLifetime and MaxLifetime, and is fetched again once half
// of that has passed, the old one serving until it expires. A token that
// names an unknown key has the set fetched again, at most once every
// RefreshInterval, so a rotated key works at once and forged key names do
// not reach the issuer. A failed fetch is tried again after RetryInterval,
// or later when the issuer asks for it. Tokens that wait for one issuer
// share one fetch.
package satoken

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/control/config"
)

// Rules of a token, each a target
// (docs/architecture/04-control-plane-and-gitops.md "Enrollment and mTLS").
const (
	// MaxTokenBytes bounds a token.
	MaxTokenBytes = 16 << 10
	// ClockSkew is the leeway on exp and nbf.
	ClockSkew = 60 * time.Second
	// MaxExpiry bounds how far ahead exp may lie.
	MaxExpiry = 24 * time.Hour
)

// Why Verify returns no Admission. The text of an error that wraps one of
// them gives the reason, for the log and the audit entry; the Node learns
// only the code.
var (
	// ErrRefused is a token that enrolls no Node, RZ-CP-001: it counts as
	// a failure of its source address and Cluster.
	ErrRefused = errors.New("the service account token is refused")
	// ErrUnavailable is a token nobody could judge, because its issuer's
	// keys cannot be read, RZ-CP-010: the Node tries again, and it counts
	// as no failure.
	ErrUnavailable = errors.New("the service account token cannot be verified now")
)

// Local is the API server of the cluster the replica runs in, as the issuer
// of its service accounts' tokens.
type Local interface {
	// Issuer returns the issuer of the replica's own service account
	// token.
	Issuer() (string, error)
	// Keys asks the API server for the key set of its issuer, as the
	// replica's service account and without following a redirect. The
	// caller closes the body.
	Keys(ctx context.Context) (*http.Response, error)
}

// Options configure a Verifier.
type Options struct {
	// Entries returns the enrollment.serviceAccounts[] entries in force; it
	// is read for every token, so a reload applies to the next one.
	Entries func() []config.ServiceAccount
	// Local is the replica's own cluster; nil outside a Kubernetes Pod.
	Local Local
	// Clock times the tokens, the key sets and the fetches; nil selects
	// clock.Real().
	Clock clock.Clock
	// Logger receives the fetches that fail; nil discards them.
	Logger *slog.Logger
}

// Verifier verifies service account tokens, the Enrollment tokens that
// enrollcred.IsServiceAccountToken tells from the minted ones. It is safe
// for concurrent use.
type Verifier struct {
	entries func() []config.ServiceAccount
	local   Local
	clock   clock.Clock
	log     *slog.Logger

	mu      sync.Mutex
	issuers map[source]*issuer // of the entries in force
}

// New returns a Verifier. It makes no request.
func New(o Options) *Verifier {
	v := &Verifier{entries: o.Entries, local: o.Local, clock: o.Clock, log: o.Logger, issuers: map[source]*issuer{}}
	if v.clock == nil {
		v.clock = clock.Real()
	}
	if v.log == nil {
		v.log = slog.New(slog.DiscardHandler)
	}
	return v
}

// Admission is what a verified token admits.
type Admission struct {
	// Cluster is the Ruralz Cluster the Node enrolls into: the entry's.
	Cluster string
	// Issuer signed the token.
	Issuer string
	// ServiceAccount is the token's service account, NAMESPACE/NAME.
	ServiceAccount string
	// Pod is the name of the Pod the token is bound to, in the service
	// account's namespace; "" for a token bound to none.
	Pod string
	// Expires is when the token expires.
	Expires time.Time
}

// Cluster returns the Cluster an entry would admit token into if its
// signature held, or "" when none would. Nothing is verified: the answer
// serves only to key the rate limit and lockout of Enroll, which come
// before the verification.
func (v *Verifier) Cluster(token string) string {
	t, err := parse(token)
	if err != nil {
		return ""
	}
	e, err := admit(v.entries(), t)
	if err != nil {
		return ""
	}
	return e.Cluster
}

// Verify checks token and returns what it admits. An error is ErrRefused,
// ErrUnavailable or, once ctx ends while the token waits for its issuer's
// keys, ErrUnavailable with ctx's error.
func (v *Verifier) Verify(ctx context.Context, token string) (Admission, error) {
	t, err := parse(token)
	if err != nil {
		return Admission{}, fmt.Errorf("%w: %w", ErrRefused, err)
	}
	entries := v.entries()
	e, err := admit(entries, t)
	if err != nil {
		return Admission{}, fmt.Errorf("%w: %w", ErrRefused, err)
	}
	if err := t.timely(v.clock.Now()); err != nil {
		return Admission{}, fmt.Errorf("%w: %w", ErrRefused, err)
	}
	k, err := v.key(ctx, v.issuer(entries, sourceOf(e)), t.kid)
	if err != nil {
		return Admission{}, err
	}
	if k.alg != t.alg {
		return Admission{}, fmt.Errorf("%w: it names %s, but its key %s signs with %s", ErrRefused, t.alg, clip(t.kid), k.alg)
	}
	if !k.verify(t.input, t.signature) {
		return Admission{}, fmt.Errorf("%w: its signature is not of its issuer's key %s", ErrRefused, clip(t.kid))
	}
	return Admission{Cluster: e.Cluster, Issuer: t.issuer, ServiceAccount: t.subject, Pod: t.pod, Expires: t.expires}, nil
}

// Admits reports whether an entry in force admits what a regional relay says that
// a token proved to it: an entry of that Cluster and issuer has the service account.
// The relay verified the token by its own entries, and the leader, which never saw
// it, goes by these (docs/architecture/04-control-plane-and-gitops.md "The regional
// relay").
func (v *Verifier) Admits(a Admission) bool {
	return slices.ContainsFunc(v.entries(), func(e config.ServiceAccount) bool {
		return e.Cluster == a.Cluster && e.Issuer == a.Issuer && slices.Contains(e.Subjects, a.ServiceAccount)
	})
}

// admit returns the entry whose issuer, audience and subject t's claims
// name. A token for several audiences that entries of different Clusters
// admit is ambiguous, so none does.
func admit(entries []config.ServiceAccount, t *token) (config.ServiceAccount, error) {
	var issuer, audience bool
	found := -1
	for i, e := range entries {
		if e.Issuer != t.issuer {
			continue
		}
		issuer = true
		if !slices.Contains(t.audiences, e.Audience) {
			continue
		}
		audience = true
		if !slices.Contains(e.Subjects, t.subject) {
			continue
		}
		if found >= 0 && entries[found].Cluster != e.Cluster {
			return config.ServiceAccount{}, fmt.Errorf("entries of the Clusters %s and %s both admit it", entries[found].Cluster, e.Cluster)
		}
		if found < 0 {
			found = i
		}
	}
	switch {
	case found >= 0:
		return entries[found], nil
	case !issuer:
		return config.ServiceAccount{}, fmt.Errorf("no entry of enrollment.serviceAccounts has its issuer %s", clip(t.issuer))
	case !audience:
		return config.ServiceAccount{}, fmt.Errorf("no entry of its issuer has its audience %s", clip(strings.Join(t.audiences, ", ")))
	default:
		return config.ServiceAccount{}, fmt.Errorf("no entry of its issuer and audience has its subject %s", clip(t.subject))
	}
}

// maxClip bounds a value of a token that an error repeats.
const maxClip = 256

// clip quotes a value a token's sender chose, shortened to maxClip bytes.
func clip(s string) string {
	if len(s) > maxClip {
		return fmt.Sprintf("%q...", s[:maxClip])
	}
	return fmt.Sprintf("%q", s)
}
