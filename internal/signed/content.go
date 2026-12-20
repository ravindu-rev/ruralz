// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package signed

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"
)

// Time is an instant in signed content: RFC 3339 in UTC, with the
// fractional seconds it needs. The Control Store orders anchor set
// versions and storeEpochs as Unix nanoseconds (Nanos).
type Time struct{ time.Time }

// MarshalJSON writes t in UTC; a zero time is invalid content.
func (t Time) MarshalJSON() ([]byte, error) {
	if t.IsZero() {
		return nil, fmt.Errorf("%w: a zero time", ErrContent)
	}
	return json.Marshal(t.UTC().Format(time.RFC3339Nano))
}

// UnmarshalJSON reads an RFC 3339 time in UTC, its offset written Z.
func (t *Time) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("%w: a time is an RFC 3339 string: %w", ErrContent, err)
	}
	if !strings.HasSuffix(s, "Z") {
		return fmt.Errorf("%w: time %q is not in UTC", ErrContent, s)
	}
	v, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrContent, err)
	}
	t.Time = v.UTC()
	return nil
}

// Nanos returns t as Unix nanoseconds, the order of anchor set versions
// and storeEpochs in the Control Store; a time at or before 1970 fails.
func (t Time) Nanos() (uint64, error) {
	n := t.UnixNano()
	if n <= 0 {
		return 0, fmt.Errorf("%w: time %s is not after 1970", ErrContent, t.UTC().Format(time.RFC3339Nano))
	}
	return uint64(n), nil
}

// TimeOf returns the Time of Unix nanoseconds n, the inverse of Nanos.
func TimeOf(n uint64) Time {
	if n > math.MaxInt64 {
		n = math.MaxInt64
	}
	return Time{time.Unix(0, int64(n)).UTC()}
}

// OnlineKey is one online key an anchor set trusts: its ID and DER
// SubjectPublicKeyInfo.
type OnlineKey struct {
	KeyID     string `json:"keyId"`
	PublicKey []byte `json:"publicKey"`
}

// NewOnlineKey returns the OnlineKey of a P-256 key.
func NewOnlineKey(pub *ecdsa.PublicKey) (OnlineKey, error) {
	der, err := PublicKeyDER(pub)
	if err != nil {
		return OnlineKey{}, err
	}
	return OnlineKey{KeyID: keyIDOf(der), PublicKey: der}, nil
}

// Key returns the key, checked against its ID.
func (k OnlineKey) Key() (*ecdsa.PublicKey, error) {
	pub, err := ParsePublicKey(k.PublicKey)
	if err != nil {
		return nil, err
	}
	if keyIDOf(k.PublicKey) != k.KeyID {
		return nil, fmt.Errorf("%w: key ID %s does not name its key", ErrKey, k.KeyID)
	}
	return pub, nil
}

// AnchorSet is the content of an anchor set, which only the trust root
// signs: Version, the root signing time; StoreEpoch, the Version of the
// anchor set that opened the epoch, this set's own when it opens one; the
// online keys; the SHA-256 fingerprint of the 8091 server CA; the
// Control-mode Plugin trust policy; and, after an emergency removal,
// CompromisedSince.
type AnchorSet struct {
	Version             Time            `json:"version"`
	StoreEpoch          Time            `json:"storeEpoch"`
	OnlineKeys          []OnlineKey     `json:"onlineKeys"`
	ServerCAFingerprint string          `json:"serverCaFingerprint"`
	PluginTrustPolicy   json.RawMessage `json:"pluginTrustPolicy,omitempty"`
	CompromisedSince    *Time           `json:"compromisedSince,omitempty"`
}

// OpensEpoch reports whether the set opens a new storeEpoch.
func (a AnchorSet) OpensEpoch() bool { return a.StoreEpoch.Equal(a.Version.Time) }

// Validate checks the content: version and storeEpoch set and after
// 1970, storeEpoch at or before version, at least one online key, each a
// P-256 key matching its ID and listed once, the server CA fingerprint a
// SHA-256 digest, the Plugin trust policy a JSON object when set, and
// compromisedSince at or before version.
func (a AnchorSet) Validate() error {
	v, err := a.Version.Nanos()
	if err != nil {
		return fmt.Errorf("version: %w", err)
	}
	e, err := a.StoreEpoch.Nanos()
	if err != nil {
		return fmt.Errorf("storeEpoch: %w", err)
	}
	if e > v {
		return fmt.Errorf("%w: storeEpoch is after version", ErrContent)
	}
	if _, err := a.Keys(); err != nil {
		return err
	}
	if !IsDigest(a.ServerCAFingerprint) {
		return fmt.Errorf("%w: serverCaFingerprint %q is not sha256: and 64 lower-case hex digits", ErrContent, a.ServerCAFingerprint)
	}
	if len(a.PluginTrustPolicy) > 0 {
		if b := bytes.TrimSpace(a.PluginTrustPolicy); len(b) == 0 || b[0] != '{' {
			return fmt.Errorf("%w: pluginTrustPolicy is not a JSON object", ErrContent)
		}
	}
	if a.CompromisedSince != nil && a.CompromisedSince.After(a.Version.Time) {
		return fmt.Errorf("%w: compromisedSince is after version", ErrContent)
	}
	return nil
}

// Keys returns the online keys by ID.
func (a AnchorSet) Keys() (map[string]*ecdsa.PublicKey, error) {
	if len(a.OnlineKeys) == 0 {
		return nil, fmt.Errorf("%w: an anchor set lists at least one online key", ErrContent)
	}
	keys := make(map[string]*ecdsa.PublicKey, len(a.OnlineKeys))
	for _, k := range a.OnlineKeys {
		pub, err := k.Key()
		if err != nil {
			return nil, err
		}
		if _, dup := keys[k.KeyID]; dup {
			return nil, fmt.Errorf("%w: online key %s is listed twice", ErrContent, k.KeyID)
		}
		keys[k.KeyID] = pub
	}
	return keys, nil
}

// RootLink is the content of a root link, which the root before it signs:
// Version, its signing time; PreviousKeyID, the ID of that root; and
// RootKey, the next root's DER SubjectPublicKeyInfo.
type RootLink struct {
	Version       Time   `json:"version"`
	PreviousKeyID string `json:"previousKeyId"`
	RootKey       []byte `json:"rootKey"`
}

// Revision is the signed content of a Revision: its digest, Environment,
// the signing key's ID and the signing time.
type Revision struct {
	Digest      string `json:"digest"`
	Environment string `json:"environment"`
	KeyID       string `json:"keyId"`
	Time        Time   `json:"time"`
}

// Validate checks the content.
func (r Revision) Validate() error {
	if !IsDigest(r.Digest) || r.Environment == "" || r.KeyID == "" || r.Time.IsZero() {
		return fmt.Errorf("%w: a Revision signs a digest, an Environment, a key ID and a time", ErrContent)
	}
	return nil
}

// Assignment is the signed content of an assignment.
type Assignment struct {
	Cluster       string `json:"cluster"`
	Environment   string `json:"environment"`
	Digest        string `json:"digest"`
	RolloutID     string `json:"rolloutId"`
	StoreEpoch    Time   `json:"storeEpoch"`
	AssignmentSeq uint64 `json:"assignmentSeq"`
}

// Validate checks the content.
func (a Assignment) Validate() error {
	if a.Cluster == "" || a.Environment == "" || !IsDigest(a.Digest) || a.StoreEpoch.IsZero() || a.AssignmentSeq == 0 {
		return fmt.Errorf("%w: an assignment signs a Cluster, an Environment, a digest, a storeEpoch and an assignmentSeq above 0", ErrContent)
	}
	return nil
}

// Promotion is the signed content of a promotion.
type Promotion struct {
	Cluster        string `json:"cluster"`
	PromotedDigest string `json:"promotedDigest"`
	StoreEpoch     Time   `json:"storeEpoch"`
	PromotionSeq   uint64 `json:"promotionSeq"`
}

// Validate checks the content.
func (p Promotion) Validate() error {
	if p.Cluster == "" || !IsDigest(p.PromotedDigest) || p.StoreEpoch.IsZero() || p.PromotionSeq == 0 {
		return fmt.Errorf("%w: a promotion signs a Cluster, a promoted digest, a storeEpoch and a promotionSeq above 0", ErrContent)
	}
	return nil
}

// RevocationEntry is the signed content of a revocation entry: its
// sequence and the revoked item in the REST API's form.
type RevocationEntry struct {
	Sequence uint64          `json:"sequence"`
	Item     json.RawMessage `json:"item"`
}

// Validate checks the content.
func (r RevocationEntry) Validate() error {
	if b := bytes.TrimSpace(r.Item); r.Sequence == 0 || len(b) == 0 || b[0] != '{' {
		return fmt.Errorf("%w: a revocation entry signs a sequence above 0 and an item object", ErrContent)
	}
	return nil
}

// HighWaterMark is the signed content of a revocation high-water mark.
type HighWaterMark struct {
	Sequence  uint64 `json:"sequence"`
	Cluster   string `json:"cluster"`
	IssueTime Time   `json:"issueTime"`
}

// Validate checks the content.
func (h HighWaterMark) Validate() error {
	if h.Cluster == "" || h.IssueTime.IsZero() {
		return fmt.Errorf("%w: a high-water mark signs a Cluster and an issue time", ErrContent)
	}
	return nil
}

// IsDigest reports whether s is sha256: and 64 lower-case hex digits.
func IsDigest(s string) bool {
	h, ok := strings.CutPrefix(s, "sha256:")
	if !ok || len(h) != 64 {
		return false
	}
	for i := range len(h) {
		if c := h[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
