// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package secret is the contract for resolved secretRef values. Nodes resolve
// secrets, and so does ruralz ai calibrate, for the credentials of the
// providers it calls (docs/architecture/08-security-and-identity.md "Secrets",
// rule 1); the resolver lives in internal/secret/resolver, which
// ruralz-control and the other commands of ruralz never import (depguard). A
// Value never prints its bytes: every formatting, logging and encoding path
// yields "[REDACTED]".
package secret

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Redacted replaces every secret value in output.
const Redacted = "[REDACTED]"

// Ref identifies a secret: provider, name and optional key. It is part of
// the canonical form; the resolved value never is.
type Ref struct {
	// Provider is env, file, kubernetes or vault.
	Provider v1alpha1.SecretProvider
	// Name is the variable name, absolute file path, Kubernetes Secret
	// name or Vault API path.
	Name string
	// Key selects a JSON member of a file, a Secret data key or a Vault
	// field; unused for env.
	Key string
}

// RefOf converts a configuration reference.
func RefOf(r v1alpha1.SecretRef) Ref { return Ref{Provider: r.Provider, Name: r.Name, Key: r.Key} }

// String returns "<provider>:<name>" plus "#<key>" when set; never a value.
func (r Ref) String() string {
	s := string(r.Provider) + ":" + r.Name
	if r.Key != "" {
		s += "#" + r.Key
	}
	return s
}

// Value is a resolved secret. Its bytes are reachable only through Reveal.
type Value struct{ b []byte }

// NewValue copies b into a set Value; an empty b gives a set, empty value
// (IsZero false), a nil b the unset one.
func NewValue(b []byte) Value {
	if b == nil {
		return Value{}
	}
	c := make([]byte, len(b))
	copy(c, b)
	return Value{b: c}
}

// Reveal returns a copy of the bytes (nil when unset). Never log or wrap
// the result.
func (v Value) Reveal() []byte { return bytes.Clone(v.b) }

// Len returns the value length.
func (v Value) Len() int { return len(v.b) }

// IsZero reports an unset value; a resolved empty secret is not zero.
func (v Value) IsZero() bool { return v.b == nil }

// String returns "[REDACTED]".
func (Value) String() string { return Redacted }

// GoString returns "[REDACTED]".
func (Value) GoString() string { return Redacted }

// Format writes "[REDACTED]" for every verb.
func (Value) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(Redacted)) }

// MarshalJSON returns the JSON string "[REDACTED]".
func (Value) MarshalJSON() ([]byte, error) { return []byte(`"` + Redacted + `"`), nil }

// MarshalText returns "[REDACTED]".
func (Value) MarshalText() ([]byte, error) { return []byte(Redacted), nil }

// LogValue returns "[REDACTED]" for log/slog.
func (Value) LogValue() slog.Value { return slog.StringValue(Redacted) }

// Kind says what a value holds; it selects the check run at resolution
// and rotation, whose failure is RZ-CFG-026 (activation) or a rotation
// failure (running Node).
type Kind uint8

// Secret kinds.
const (
	// KindOpaque is checked only for size.
	KindOpaque Kind = iota
	// KindPEMCertificate is a PEM certificate chain.
	KindPEMCertificate
	// KindPEMPrivateKey is a PEM private key.
	KindPEMPrivateKey
	// KindPEMCertPool is a PEM CA bundle.
	KindPEMCertPool
	// KindPEMCRL is PEM certificate revocation lists (16 MiB cap).
	KindPEMCRL
	// KindAPIKey is an API key: trimmed, at least 22 bytes.
	KindAPIKey
	// KindStateStoreURL is a State Store URL that must fit its topology.
	KindStateStoreURL
	// KindServiceAccountKey is a Google Cloud service-account JSON key
	// (internal/serviceaccount).
	KindServiceAccountKey
)

// Use is one reference to resolve, with its location for diagnostics.
type Use struct {
	// Ref is the reference.
	Ref Ref
	// Resource and Path locate the x-ruralz-secret field.
	Resource diag.ResourceID
	// Path is the key-aware path of the field.
	Path diag.Path
	// Loc is the secretRef's source position; zero when unknown, such as
	// canonical re-entry.
	Loc diag.Location
	// Kind selects the default check and size cap.
	Kind Kind
	// Check is an extra consumer check (such as a State Store URL fitting
	// its topology); nil for none. Its error text must not contain the value.
	Check func([]byte) error
}

// Store is the resolved secret table of one Revision, read lock-free on
// the request path. The set of references a Store holds never changes;
// their values follow rotations (copy-on-write in the resolver's
// Node-wide table), so a Store kept by a carried-over Filter or a retired
// snapshot keeps seeing current values.
type Store interface {
	// Get returns the latest resolved value of r, rotations included;
	// false when r is not one of the Store's uses. Get returns a new value
	// as soon as the resolver publishes it. Within one poll the resolver
	// publishes every changed reference of the active Store before it
	// calls any watcher, so a watcher can Get the other half of a pair
	// (a certificate and its key) and see this poll's value. A watcher's
	// error or panic never withdraws a published value: Get keeps
	// returning it, and only that watcher keeps its last value and counts
	// a failure. A file value that fails a use check of the active Store
	// is never published by a poll of that Store: Get keeps the last good
	// value and secret_rotation_failed is raised. A value published before
	// Activate, by a poll of the previously active Store, that the uses of
	// the newly active Store refuse stays served, as the only value the
	// reference has; it counts a rotation failure and raises
	// secret_rotation_failed until a value they accept is read
	// (Resolver.Activate).
	Get(r Ref) (Value, bool)
	// Watch registers fn for rotations of r. Registrations are Node-wide,
	// keyed by Ref and owned by the resolver: they survive Activate of a
	// later Store (a Filter carried over through BuildEnv.Previous keeps
	// its watch), fire whenever the active Store polls r, and stay silent
	// while no active Store references r. fn runs on the resolver's
	// goroutine with no resolver lock held and must not block; an fn error
	// keeps the watcher's last value and counts a rotation failure. fn may
	// call Watch and any stop function, its own included. A Watch
	// registered inside fn starts at the current version of its reference
	// and does not receive the value being delivered; after a stop of the
	// running watcher, fn's result is ignored. stop unregisters and is
	// called from the Filter's Close.
	Watch(r Ref, fn func(Value) error) (stop func())
}

// Entries are one state of a secret held behind an API, a Kubernetes
// Secret or a Vault secret: its values by key, and the provider's position
// in the secret's history, opaque to the resolver, from which Follow
// continues. Values hold secrets: never print them, and clear them once
// done (Clear).
type Entries struct {
	// Values maps each key the secret holds to its value.
	Values map[string][]byte
	// State is the provider's position: a Kubernetes resourceVersion or a
	// Vault lease; nil when unknown, and Follow then reads first.
	State any
}

// Clear zeroes every value, best effort: copies the provider's decoders
// made are left to the garbage collector.
func (e Entries) Clear() {
	for _, v := range e.Values {
		clear(v)
	}
}

// Remote is a secretRef provider reached over an API: kubernetes and vault
// (docs/architecture/08-security-and-identity.md "Secrets"). Its errors
// name the reference and a fixed reason, never a value.
type Remote interface {
	// Read returns the current entries of the secret name, waiting within
	// ctx; each request is bounded by the provider's own timeout.
	Read(ctx context.Context, name string) (Entries, error)
	// Follow observes the secret name from from, the state Read returned
	// (a zero State reads first), until ctx ends, calling observe with
	// each later state, a Kubernetes watch event or a Vault renewal or
	// re-read, and with each failure to observe it; a failure is retried
	// with backoff. observe runs on Follow's goroutine and must not block;
	// the entries it receives are the caller's to keep or clear.
	Follow(ctx context.Context, name string, from Entries, observe func(Entries, error))
}

// Resolver resolves every Use of a Revision before activation and keeps
// the active Revision's references current afterwards: it polls file
// references and follows remote ones.
type Resolver interface {
	// Resolve returns a Store holding every use, or RZ-CFG-026 diagnostics
	// for each failing use (all reported, values never included).
	Resolve(ctx context.Context, uses []Use) (Store, diag.List)
	// Activate makes s current: the polled and followed set becomes s's
	// file and remote references. Watch registrations are kept.
	Activate(s Store)
	// Current returns the active Store.
	Current() Store
	// Run polls file references and follows remote ones until ctx is
	// done; its owner waits for it.
	Run(ctx context.Context) error
}
