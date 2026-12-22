// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package signed

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// digest returns a SHA-256 digest's text of 64 times the digit c.
func digest(c string) string { return "sha256:" + strings.Repeat(c, 64) }

// validator is a signed content.
type validator interface{ Validate() error }

// manifest, revocations and retirement return a valid content each.
func manifest() BackupManifest {
	return BackupManifest{HeaderDigest: digest("a"), PlaintextDigest: digest("b"), Index: 7, StoreEpoch: at(100)}
}

func revocations() RevocationList {
	return RevocationList{Index: 7, StoreEpoch: at(100), NodeIDs: []string{"01KE5A3P0000000000000000N1", "01KE5A3P0000000000000000N2"}, Serials: []string{"0", "1a", "2b"}}
}

func retirement() RetirementRecord {
	return RetirementRecord{Version: at(200), RetiredStoreEpoch: at(100), ServerCAFingerprint: digest("c")}
}

// TestRecoveryContents refuses every malformed backup manifest, Node
// revocation list and retirement record.
func TestRecoveryContents(t *testing.T) {
	edited := func(edit func(*BackupManifest, *RevocationList, *RetirementRecord)) []validator {
		m, l, r := manifest(), revocations(), retirement()
		edit(&m, &l, &r)
		return []validator{m, l, r}
	}
	for i, c := range edited(func(*BackupManifest, *RevocationList, *RetirementRecord) {}) {
		if err := c.Validate(); err != nil {
			t.Errorf("content %d: Validate = %v, want nil", i, err)
		}
	}
	empty := revocations()
	empty.NodeIDs, empty.Serials = []string{}, []string{}
	if err := empty.Validate(); err != nil {
		t.Errorf("a list that revokes nothing: Validate = %v, want nil", err)
	}
	same := retirement()
	same.Version = same.RetiredStoreEpoch
	if err := same.Validate(); err != nil {
		t.Errorf("a record signed at the epoch it retires: Validate = %v, want nil", err)
	}
	const (
		inManifest = iota
		inList
		inRecord
	)
	for _, tt := range []struct {
		name    string
		content int
		edit    func(*BackupManifest, *RevocationList, *RetirementRecord)
	}{
		{"a manifest without a header digest", inManifest, func(m *BackupManifest, _ *RevocationList, _ *RetirementRecord) { m.HeaderDigest = "" }},
		{"a manifest with a malformed plaintext digest", inManifest, func(m *BackupManifest, _ *RevocationList, _ *RetirementRecord) { m.PlaintextDigest = "sha256:AA" }},
		{"a manifest at index 0", inManifest, func(m *BackupManifest, _ *RevocationList, _ *RetirementRecord) { m.Index = 0 }},
		{"a manifest of a storeEpoch in 1970", inManifest, func(m *BackupManifest, _ *RevocationList, _ *RetirementRecord) {
			m.StoreEpoch = Time{time.Unix(0, 0)}
		}},
		{"a list at index 0", inList, func(_ *BackupManifest, l *RevocationList, _ *RetirementRecord) { l.Index = 0 }},
		{"a list without a storeEpoch", inList, func(_ *BackupManifest, l *RevocationList, _ *RetirementRecord) { l.StoreEpoch = Time{} }},
		{"a list without node.ids", inList, func(_ *BackupManifest, l *RevocationList, _ *RetirementRecord) { l.NodeIDs = nil }},
		{"a list without serials", inList, func(_ *BackupManifest, l *RevocationList, _ *RetirementRecord) { l.Serials = nil }},
		{"a list with unsorted node.ids", inList, func(_ *BackupManifest, l *RevocationList, _ *RetirementRecord) {
			l.NodeIDs[0], l.NodeIDs[1] = l.NodeIDs[1], l.NodeIDs[0]
		}},
		{"a list with unsorted serials", inList, func(_ *BackupManifest, l *RevocationList, _ *RetirementRecord) { l.Serials = []string{"2b", "1a"} }},
		{"a list with a malformed node.id", inList, func(_ *BackupManifest, l *RevocationList, _ *RetirementRecord) { l.NodeIDs = []string{"node-1"} }},
		{"a list with an upper-case serial", inList, func(_ *BackupManifest, l *RevocationList, _ *RetirementRecord) { l.Serials = []string{"1A"} }},
		{"a list with a serial of leading zeros", inList, func(_ *BackupManifest, l *RevocationList, _ *RetirementRecord) { l.Serials = []string{"01a"} }},
		{"a list with an empty serial", inList, func(_ *BackupManifest, l *RevocationList, _ *RetirementRecord) { l.Serials = []string{""} }},
		{"a list with a serial over 20 bytes", inList, func(_ *BackupManifest, l *RevocationList, _ *RetirementRecord) {
			l.Serials = []string{strings.Repeat("a", 41)}
		}},
		{"a record without a version", inRecord, func(_ *BackupManifest, _ *RevocationList, r *RetirementRecord) { r.Version = Time{} }},
		{"a record that retires no storeEpoch", inRecord, func(_ *BackupManifest, _ *RevocationList, r *RetirementRecord) { r.RetiredStoreEpoch = Time{} }},
		{"a record that retires a later storeEpoch", inRecord, func(_ *BackupManifest, _ *RevocationList, r *RetirementRecord) { r.RetiredStoreEpoch = at(201) }},
		{"a record without a server CA", inRecord, func(_ *BackupManifest, _ *RevocationList, r *RetirementRecord) { r.ServerCAFingerprint = "" }},
	} {
		if err := edited(tt.edit)[tt.content].Validate(); !errors.Is(err, ErrContent) {
			t.Errorf("%s: Validate = %v, want ErrContent", tt.name, err)
		}
	}
}

// decodeAs decodes a payload as a content of type T, as Open does for a
// verified one, and validates it.
func decodeAs[T validator](payload []byte) error {
	var v T
	if err := decode(payload, &v); err != nil {
		return err
	}
	return v.Validate()
}

// TestContentsAreNotInterchangeable reads each content a key signs as
// every other content the same key signs: none validates, so a Signed
// object never passes for one of another kind, such as a backup's
// manifest, which every backup carries in the clear, for a Node
// revocation list that revokes nothing.
func TestContentsAreNotInterchangeable(t *testing.T) {
	k := newKey(t)
	online := map[string]validator{
		"Revision":        Revision{Digest: digest("a"), Environment: "prod", KeyID: digest("b"), Time: at(100)},
		"Assignment":      Assignment{Cluster: "eu", Environment: "prod", Digest: digest("a"), RolloutID: "r", StoreEpoch: at(100), AssignmentSeq: 1},
		"Promotion":       Promotion{Cluster: "eu", PromotedDigest: digest("a"), StoreEpoch: at(100), PromotionSeq: 1},
		"RevocationEntry": RevocationEntry{Cluster: "eu", StoreEpoch: at(100), Sequence: 1, Item: json.RawMessage(`{"type":"kid"}`)},
		"HighWaterMark":   HighWaterMark{Sequence: 1, Cluster: "eu", StoreEpoch: at(100), IssueTime: at(100)},
		"BackupManifest":  manifest(),
		"RevocationList":  revocations(),
	}
	root := map[string]validator{"AnchorSet": anchor(t, 200, 100, k), "RetirementRecord": retirement()}
	read := map[string]func([]byte) error{
		"Revision": decodeAs[Revision], "Assignment": decodeAs[Assignment], "Promotion": decodeAs[Promotion], "RevocationEntry": decodeAs[RevocationEntry],
		"HighWaterMark": decodeAs[HighWaterMark], "BackupManifest": decodeAs[BackupManifest], "RevocationList": decodeAs[RevocationList],
		"AnchorSet": decodeAs[AnchorSet], "RetirementRecord": decodeAs[RetirementRecord],
	}
	for key, contents := range map[string]map[string]validator{"the online key": online, "the trust root": root} {
		for name, c := range contents {
			payload, err := Canonical(c)
			if err != nil {
				t.Fatal(err)
			}
			for as := range contents {
				if err := read[as](payload); (err == nil) != (as == name) {
					t.Errorf("a %s that %s signed, read as a %s: %v", name, key, as, err)
				}
			}
		}
	}

	// A root link has no Validate: the chain it extends checks it.
	chain, err := NewRootChain(&k.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	next, err := PublicKeyDER(&newKey(t).PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	link, err := Canonical(RootLink{Version: at(100), PreviousKeyID: chain.Roots[0].KeyID, RootKey: next})
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range root {
		if err := read[name](link); err == nil {
			t.Errorf("a root link reads as a %s", name)
		}
		env, err := Sign(t.Context(), KeySigner{Key: k}, c)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := chain.Extend(env); err == nil {
			t.Errorf("a %s extends the root chain", name)
		}
	}
}

// TestOpenRetirementRecord accepts a record the newest root signed, and
// no other.
func TestOpenRetirementRecord(t *testing.T) {
	first, second := newKey(t), newKey(t)
	chain, err := NewRootChain(&first.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	signedBy := func(s Signer, c any) Envelope {
		t.Helper()
		env, err := Sign(t.Context(), s, c)
		if err != nil {
			t.Fatal(err)
		}
		return env
	}
	record := signedBy(KeySigner{Key: first}, retirement())
	if got, err := chain.OpenRetirementRecord(record); err != nil || got != retirement() {
		t.Errorf("OpenRetirementRecord = %+v, %v, want the record", got, err)
	}
	next, err := PublicKeyDER(&second.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	chain, _, err = chain.Extend(signedBy(KeySigner{Key: first}, RootLink{Version: at(150), PreviousKeyID: chain.Roots[0].KeyID, RootKey: next}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := chain.OpenRetirementRecord(record); !errors.Is(err, ErrSignature) {
		t.Errorf("a record of the root before the newest = %v, want ErrSignature", err)
	}
	if _, err := chain.OpenRetirementRecord(signedBy(KeySigner{Key: second}, retirement())); err != nil {
		t.Errorf("a record of the newest root = %v", err)
	}
	invalid := retirement()
	invalid.ServerCAFingerprint = "md5:abc"
	if _, err := chain.OpenRetirementRecord(signedBy(KeySigner{Key: second}, invalid)); !errors.Is(err, ErrContent) {
		t.Errorf("a malformed record = %v, want ErrContent", err)
	}
	if _, err := (RootChain{}).OpenRetirementRecord(record); !errors.Is(err, ErrKey) {
		t.Errorf("OpenRetirementRecord without a root = %v, want ErrKey", err)
	}
}
