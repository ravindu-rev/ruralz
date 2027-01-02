// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package signed

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ulid"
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
	return OnlineKey{KeyID: digestOf(der), PublicKey: der}, nil
}

// Key returns the key, checked against its ID.
func (k OnlineKey) Key() (*ecdsa.PublicKey, error) {
	pub, err := ParsePublicKey(k.PublicKey)
	if err != nil {
		return nil, err
	}
	if digestOf(k.PublicKey) != k.KeyID {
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
// Cluster and storeEpoch, its sequence in that Cluster's feed and the
// revoked item in the REST API's form. The Cluster and the epoch keep a
// relay from passing off an entry of another Cluster, or of a deployment
// a restore retired, as the one of its sequence.
type RevocationEntry struct {
	Cluster    string          `json:"cluster"`
	StoreEpoch Time            `json:"storeEpoch"`
	Sequence   uint64          `json:"sequence"`
	Item       json.RawMessage `json:"item"`
}

// Validate checks the content.
func (r RevocationEntry) Validate() error {
	if b := bytes.TrimSpace(r.Item); r.Cluster == "" || r.StoreEpoch.IsZero() || r.Sequence == 0 || len(b) == 0 || b[0] != '{' {
		return fmt.Errorf("%w: a revocation entry signs a Cluster, a storeEpoch, a sequence above 0 and an item object", ErrContent)
	}
	return nil
}

// HighWaterMark is the signed content of a revocation high-water mark: the
// last sequence of the Cluster's feed at the issue time, in a storeEpoch.
type HighWaterMark struct {
	Sequence   uint64 `json:"sequence"`
	Cluster    string `json:"cluster"`
	StoreEpoch Time   `json:"storeEpoch"`
	IssueTime  Time   `json:"issueTime"`
}

// Validate checks the content.
func (h HighWaterMark) Validate() error {
	if h.Cluster == "" || h.StoreEpoch.IsZero() || h.IssueTime.IsZero() {
		return fmt.Errorf("%w: a high-water mark signs a Cluster, a storeEpoch and an issue time", ErrContent)
	}
	return nil
}

// RevocationAck is the signed content of a Node's answer to a
// RevocationUpdate, which the Node signs with its enrollment key: the
// update's nonce and the sequence of its high-water mark, so nobody on the
// way to the leader can forge the answer.
type RevocationAck struct {
	Nonce    []byte `json:"nonce"`
	Sequence uint64 `json:"sequence"`
}

// Validate checks the content.
func (a RevocationAck) Validate() error {
	if len(a.Nonce) != 16 {
		return fmt.Errorf("%w: a revocation acknowledgment signs a nonce of 16 bytes", ErrContent)
	}
	return nil
}

// RenewalProof is the signed content with which a Node shows that it asks
// for its next certificate, signed with the key of the one that it has: the
// digest of the certificate request, which proves the next key alone, and
// the time of asking, which puts the requests of one Node in order.
type RenewalProof struct {
	CSRDigest string `json:"csrDigest"`
	Time      Time   `json:"time"`
}

// RenewalProofOf returns the content for a certificate request, DER, that a
// Node makes at a time.
func RenewalProofOf(csr []byte, at time.Time) RenewalProof {
	return RenewalProof{CSRDigest: digestOf(csr), Time: Time{Time: at}}
}

// Validate checks the content.
func (p RenewalProof) Validate() error {
	if !IsDigest(p.CSRDigest) || p.Time.IsZero() {
		return fmt.Errorf("%w: the proof of a renewal signs the digest of a certificate request and a time", ErrContent)
	}
	return nil
}

// BackupManifest is the signed content of a backup's trailer, which the
// leader's online key signs: the SHA-256 digests of the backup's header
// and of its plaintext stream, its index and its storeEpoch
// (docs/architecture/04-control-plane-and-gitops.md "Backup, restore and
// postgres").
type BackupManifest struct {
	HeaderDigest    string `json:"headerDigest"`
	PlaintextDigest string `json:"plaintextDigest"`
	Index           uint64 `json:"index"`
	StoreEpoch      Time   `json:"storeEpoch"`
}

// Validate checks the content.
func (m BackupManifest) Validate() error {
	if !IsDigest(m.HeaderDigest) || !IsDigest(m.PlaintextDigest) || m.Index == 0 {
		return fmt.Errorf("%w: a backup manifest signs two digests and an index above 0", ErrContent)
	}
	if _, err := m.StoreEpoch.Nanos(); err != nil {
		return fmt.Errorf("storeEpoch: %w", err)
	}
	return nil
}

// RevocationList is the signed content of the Node revocation list that
// ruralz control backup writes beside a backup, which the online key
// signs: the index and storeEpoch it was taken at, the revoked node.ids
// and the revoked Node certificate serials, lower-case hexadecimal, each
// sorted and present though empty.
type RevocationList struct {
	Index      uint64   `json:"index"`
	StoreEpoch Time     `json:"storeEpoch"`
	NodeIDs    []string `json:"nodeIds"`
	Serials    []string `json:"serials"`
}

// Validate checks the content.
func (l RevocationList) Validate() error {
	if l.Index == 0 {
		return fmt.Errorf("%w: a revocation list signs an index above 0", ErrContent)
	}
	if _, err := l.StoreEpoch.Nanos(); err != nil {
		return fmt.Errorf("storeEpoch: %w", err)
	}
	// The same key signs the backup's manifest, which holds an index and a
	// storeEpoch too, so content without the lists is not one that revokes
	// nothing.
	if l.NodeIDs == nil || l.Serials == nil {
		return fmt.Errorf("%w: a revocation list holds nodeIds and serials, empty when nothing is revoked", ErrContent)
	}
	if !slices.IsSorted(l.NodeIDs) || !slices.IsSorted(l.Serials) {
		return fmt.Errorf("%w: a revocation list's node.ids and serials are sorted", ErrContent)
	}
	for _, id := range l.NodeIDs {
		if _, err := ulid.Parse(id); err != nil {
			return fmt.Errorf("%w: node.id %q: %w", ErrContent, id, err)
		}
	}
	for _, sn := range l.Serials {
		if !isSerial(sn) {
			return fmt.Errorf("%w: serial %q is not lower-case hexadecimal without leading zeros", ErrContent, sn)
		}
	}
	return nil
}

// isSerial reports whether s is a certificate serial in lower-case
// hexadecimal without leading zeros.
func isSerial(s string) bool {
	if s == "" || len(s) > 40 || (s[0] == '0' && len(s) > 1) {
		return false
	}
	for i := range len(s) {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// RetirementRecord is the content of a retirement record, which only the
// trust root signs: Version, its signing time, and the deployment it
// retires, named by that deployment's storeEpoch and the SHA-256
// fingerprint of its 8091 server CA. A restored deployment sends it to
// every Node with its anchor set, and Nodes refuse the named deployment.
type RetirementRecord struct {
	Version             Time   `json:"version"`
	RetiredStoreEpoch   Time   `json:"retiredStoreEpoch"`
	ServerCAFingerprint string `json:"serverCaFingerprint"`
}

// Validate checks the content: version and retiredStoreEpoch after 1970,
// the retired epoch at or before version, and the fingerprint a SHA-256
// digest.
func (r RetirementRecord) Validate() error {
	v, err := r.Version.Nanos()
	if err != nil {
		return fmt.Errorf("version: %w", err)
	}
	e, err := r.RetiredStoreEpoch.Nanos()
	if err != nil {
		return fmt.Errorf("retiredStoreEpoch: %w", err)
	}
	if e > v {
		return fmt.Errorf("%w: retiredStoreEpoch is after version", ErrContent)
	}
	if !IsDigest(r.ServerCAFingerprint) {
		return fmt.Errorf("%w: serverCaFingerprint %q is not sha256: and 64 lower-case hex digits", ErrContent, r.ServerCAFingerprint)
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
