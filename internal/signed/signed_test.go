// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package signed

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// newKey returns a P-256 key.
func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// at returns a Time at Unix second s.
func at(s int64) Time { return Time{time.Unix(s, 0).UTC()} }

// TestCanonical writes RFC 8785: members sorted by UTF-16 code units, so a
// supplementary character sorts before U+FFFD though its UTF-8 bytes sort
// after; ECMAScript numbers; no HTML escaping; no whitespace.
func TestCanonical(t *testing.T) {
	got, err := Canonical(map[string]any{
		"z": 1, "\uFFFD": "replacement", "\U0001F600": "emoji",
		"a": []any{1.50, 1e21, true, nil}, "html": "x<y&z", "n": json.Number("100"),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"a":[1.5,1e+21,true,null],"html":"x<y&z","n":100,"z":1,"` + "\U0001F600" + `":"emoji","` + "\uFFFD" + `":"replacement"}`
	if string(got) != want {
		t.Errorf("Canonical = %s, want %s", got, want)
	}
}

// TestSignAndVerify: a signed object verifies with its key and fails with
// another key, a tampered payload or signature, or a key ID naming
// another key; Open decodes it and ignores members it does not know.
func TestSignAndVerify(t *testing.T) {
	k, other := newKey(t), newKey(t)
	content := Revision{Digest: "sha256:" + strings.Repeat("a", 64), Environment: "prod", KeyID: "sha256:x", Time: at(1_800_000_000)}
	env, err := Sign(t.Context(), KeySigner{Key: k}, content)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"digest":"sha256:` + strings.Repeat("a", 64) + `","environment":"prod","keyId":"sha256:x","time":"2027-01-15T08:00:00Z"}`
	if string(env.Payload) != want {
		t.Errorf("payload = %s, want %s", env.Payload, want)
	}
	if err := Verify(env, &k.PublicKey); err != nil {
		t.Errorf("Verify = %v", err)
	}
	for name, e := range map[string]Envelope{
		"another key's ID":     {Payload: env.Payload, KeyID: mustID(t, &other.PublicKey), Signature: env.Signature},
		"a tampered payload":   {Payload: []byte(strings.Replace(string(env.Payload), "prod", "stage", 1)), KeyID: env.KeyID, Signature: env.Signature},
		"a tampered signature": {Payload: env.Payload, KeyID: env.KeyID, Signature: append([]byte{}, env.Signature[:len(env.Signature)-1]...)},
	} {
		if err := Verify(e, &k.PublicKey); !errors.Is(err, ErrSignature) {
			t.Errorf("%s: Verify = %v, want ErrSignature", name, err)
		}
	}
	if err := Verify(env, &other.PublicKey); !errors.Is(err, ErrSignature) {
		t.Errorf("Verify with another key = %v", err)
	}
	keys := map[string]*ecdsa.PublicKey{env.KeyID: &k.PublicKey}
	var got Revision
	if err := Open(env, keys, &got); err != nil || got.Environment != "prod" || !got.Time.Equal(content.Time.Time) {
		t.Errorf("Open = %+v, %v", got, err)
	}
	newer, err := Sign(t.Context(), KeySigner{Key: k}, map[string]any{"digest": content.Digest, "environment": "prod", "keyId": "k", "time": "2027-01-15T08:00:00Z", "addedLater": 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := Open(newer, keys, &got); err != nil {
		t.Errorf("Open of content with a member a newer signer added = %v", err)
	}
	if err := Open(env, map[string]*ecdsa.PublicKey{}, &got); !errors.Is(err, ErrSignature) {
		t.Errorf("Open without the key = %v", err)
	}
	dup := []byte(`{"environment":"prod","environment":"stage"}`)
	digest := sha256.Sum256(dup)
	sig, err := ecdsa.SignASN1(rand.Reader, k, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	if err := Open(Envelope{Payload: dup, KeyID: env.KeyID, Signature: sig}, keys, &got); !errors.Is(err, ErrContent) {
		t.Errorf("Open of a payload with a duplicate member = %v, want ErrContent", err)
	}
}

// lyingSigner signs with one key and claims another.
type lyingSigner struct{ claimed, real *ecdsa.PrivateKey }

func (s lyingSigner) Public() *ecdsa.PublicKey { return &s.claimed.PublicKey }

func (s lyingSigner) SignDigest(_ context.Context, d []byte) ([]byte, error) {
	return ecdsa.SignASN1(rand.Reader, s.real, d)
}

// TestSignRefusesAnAnswerForAnotherKey: an external signer answering with
// another key's signature fails Sign.
func TestSignRefusesAnAnswerForAnotherKey(t *testing.T) {
	if _, err := Sign(t.Context(), lyingSigner{claimed: newKey(t), real: newKey(t)}, map[string]any{"a": 1}); !errors.Is(err, ErrSignature) {
		t.Errorf("Sign = %v, want ErrSignature", err)
	}
}

func mustID(t *testing.T, pub *ecdsa.PublicKey) string {
	t.Helper()
	id, err := KeyID(pub)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// TestParseEnvelope reads the JSON form strictly.
func TestParseEnvelope(t *testing.T) {
	env, err := Sign(t.Context(), KeySigner{Key: newKey(t)}, map[string]any{"a": 1})
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseEnvelope(b)
	if err != nil || string(got.Payload) != string(env.Payload) || got.KeyID != env.KeyID {
		t.Fatalf("ParseEnvelope = %+v, %v", got, err)
	}
	for name, in := range map[string]string{
		"an unknown member":    `{"payload":"e30=","keyId":"k","signature":"AA==","extra":1}`,
		"a duplicate member":   `{"payload":"e30=","keyId":"k","keyId":"j","signature":"AA=="}`,
		"no signature":         `{"payload":"e30=","keyId":"k"}`,
		"a payload not base64": `{"payload":"!","keyId":"k","signature":"AA=="}`,
	} {
		if _, err := ParseEnvelope([]byte(in)); !errors.Is(err, ErrContent) {
			t.Errorf("%s: ParseEnvelope = %v, want ErrContent", name, err)
		}
	}
}

// TestKeys accepts only P-256 keys, in DER or one PEM PUBLIC KEY block.
func TestKeys(t *testing.T) {
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := KeyID(&p384.PublicKey); !errors.Is(err, ErrKey) {
		t.Errorf("KeyID of a P-384 key = %v", err)
	}
	der, err := x509.MarshalPKIXPublicKey(&p384.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParsePublicKey(der); !errors.Is(err, ErrKey) {
		t.Errorf("ParsePublicKey of a P-384 key = %v", err)
	}
	k := newKey(t)
	pder, err := PublicKeyDER(&k.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	block := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pder})
	if pub, err := ParsePublicKeyPEM(block); err != nil || !pub.Equal(&k.PublicKey) {
		t.Errorf("ParsePublicKeyPEM = %v", err)
	}
	for name, in := range map[string][]byte{
		"two blocks":    append(append([]byte{}, block...), block...),
		"a private key": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pder}),
		"no PEM at all": []byte("sha256:x"),
	} {
		if _, err := ParsePublicKeyPEM(in); !errors.Is(err, ErrKey) {
			t.Errorf("%s: ParsePublicKeyPEM = %v", name, err)
		}
	}
}

// TestTime writes UTC and reads only UTC; Nanos orders times after 1970.
func TestTime(t *testing.T) {
	tm := Time{time.Date(2027, 1, 2, 3, 4, 5, 600, time.FixedZone("x", 3600))}
	b, err := json.Marshal(tm)
	if err != nil || string(b) != `"2027-01-02T02:04:05.0000006Z"` {
		t.Errorf("MarshalJSON = %s, %v", b, err)
	}
	var back Time
	if err := json.Unmarshal(b, &back); err != nil || !back.Equal(tm.Time) {
		t.Errorf("UnmarshalJSON = %v, %v", back, err)
	}
	if err := json.Unmarshal([]byte(`"2027-01-02T03:04:05+01:00"`), &back); !errors.Is(err, ErrContent) {
		t.Errorf("a time with an offset = %v", err)
	}
	if _, err := json.Marshal(Time{}); err == nil {
		t.Error("a zero time marshaled")
	}
	n, err := tm.Nanos()
	if err != nil || !TimeOf(n).Equal(tm.Time) {
		t.Errorf("Nanos and TimeOf = %d, %v", n, err)
	}
	if _, err := (Time{time.Unix(0, 0)}).Nanos(); !errors.Is(err, ErrContent) {
		t.Errorf("Nanos of 1970 = %v", err)
	}
}

// anchor returns a valid anchor set of version v and storeEpoch e over
// the online keys.
func anchor(t *testing.T, v, e int64, keys ...*ecdsa.PrivateKey) AnchorSet {
	t.Helper()
	a := AnchorSet{Version: at(v), StoreEpoch: at(e), ServerCAFingerprint: "sha256:" + strings.Repeat("0", 64)}
	for _, k := range keys {
		ok, err := NewOnlineKey(&k.PublicKey)
		if err != nil {
			t.Fatal(err)
		}
		a.OnlineKeys = append(a.OnlineKeys, ok)
	}
	return a
}

// TestAnchorSetValidate refuses every malformed anchor set.
func TestAnchorSetValidate(t *testing.T) {
	k := newKey(t)
	if err := anchor(t, 200, 100, k).Validate(); err != nil {
		t.Fatalf("a valid set = %v", err)
	}
	since := at(300)
	for name, mutate := range map[string]func(*AnchorSet){
		"storeEpoch after version":  func(a *AnchorSet) { a.StoreEpoch = at(300) },
		"no online key":             func(a *AnchorSet) { a.OnlineKeys = nil },
		"a key ID of another key":   func(a *AnchorSet) { a.OnlineKeys[0].KeyID = "sha256:" + strings.Repeat("1", 64) },
		"a key listed twice":        func(a *AnchorSet) { a.OnlineKeys = append(a.OnlineKeys, a.OnlineKeys[0]) },
		"a fingerprint not SHA-256": func(a *AnchorSet) { a.ServerCAFingerprint = "md5:abc" },
		"a policy not an object":    func(a *AnchorSet) { a.PluginTrustPolicy = json.RawMessage(`[1]`) },
		"compromised after version": func(a *AnchorSet) { a.CompromisedSince = &since },
		"a version in 1970":         func(a *AnchorSet) { a.Version = Time{time.Unix(0, 0)} },
	} {
		a := anchor(t, 200, 100, k)
		mutate(&a)
		if err := a.Validate(); err == nil {
			t.Errorf("%s: Validate passed", name)
		}
	}
}

// TestRevocationAck: a Node signs the nonce and sequence it answers, and
// Validate refuses a nonce of another size.
func TestRevocationAck(t *testing.T) {
	k := newKey(t)
	want := RevocationAck{Nonce: bytes.Repeat([]byte{7}, 16), Sequence: 42}
	env, err := Sign(t.Context(), KeySigner{Key: k}, want)
	if err != nil {
		t.Fatal(err)
	}
	var got RevocationAck
	if err := Open(env, map[string]*ecdsa.PublicKey{env.KeyID: &k.PublicKey}, &got); err != nil || !bytes.Equal(got.Nonce, want.Nonce) || got.Sequence != 42 {
		t.Errorf("Open = %+v, %v, want %+v", got, err, want)
	}
	if err := got.Validate(); err != nil {
		t.Errorf("Validate = %v", err)
	}
	if err := (RevocationAck{Nonce: []byte{1}, Sequence: 42}).Validate(); !errors.Is(err, ErrContent) {
		t.Errorf("Validate with a nonce of one byte = %v, want ErrContent", err)
	}
}

// TestRenewalProof: a Node signs the digest of its certificate request and the
// time of asking, which a proof of another request or without a time does not
// pass for; nor does an answer to a RevocationUpdate, which the same key signs.
func TestRenewalProof(t *testing.T) {
	k := newKey(t)
	keys := map[string]*ecdsa.PublicKey{}
	sign := func(content any) Envelope {
		env, err := Sign(t.Context(), KeySigner{Key: k}, content)
		if err != nil {
			t.Fatal(err)
		}
		keys[env.KeyID] = &k.PublicKey
		return env
	}
	proof := RenewalProofOf([]byte("a request"), time.Unix(100, 5))
	env := sign(proof)
	if want := fmt.Sprintf(`{"csrDigest":"sha256:%x","time":"1970-01-01T00:01:40.000000005Z"}`, sha256.Sum256([]byte("a request"))); string(env.Payload) != want {
		t.Errorf("a proof signs %s, want %s", env.Payload, want)
	}
	var got RenewalProof
	if err := Open(env, keys, &got); err != nil || got.Validate() != nil || got.CSRDigest != proof.CSRDigest || !got.Time.Equal(time.Unix(100, 5)) {
		t.Errorf("Open = %+v, %v", got, err)
	}
	if RenewalProofOf([]byte("another"), time.Unix(100, 5)).CSRDigest == proof.CSRDigest {
		t.Error("two requests have one digest")
	}
	if err := (RenewalProof{CSRDigest: proof.CSRDigest}).Validate(); !errors.Is(err, ErrContent) {
		t.Errorf("a proof without a time: %v", err)
	}
	if err := (RenewalProof{Time: at(100)}).Validate(); !errors.Is(err, ErrContent) {
		t.Errorf("a proof without a digest: %v", err)
	}
	var mixed RenewalProof
	if err := Open(sign(RevocationAck{Nonce: bytes.Repeat([]byte{7}, 16), Sequence: 42}), keys, &mixed); err != nil || !errors.Is(mixed.Validate(), ErrContent) {
		t.Errorf("the answer to a RevocationUpdate passes for a proof: %+v, %v", mixed, err)
	}
	var ack RevocationAck
	if err := Open(env, keys, &ack); err != nil || !errors.Is(ack.Validate(), ErrContent) {
		t.Errorf("a proof passes for the answer to a RevocationUpdate: %+v, %v", ack, err)
	}
}

// TestRevocationContent: a revocation entry and a high-water mark sign
// their Cluster and storeEpoch beside the sequence, and Validate names no
// content without them.
func TestRevocationContent(t *testing.T) {
	entry := RevocationEntry{Cluster: "eu-1", StoreEpoch: at(100), Sequence: 7, Item: json.RawMessage(`{"type":"basic","username":"bob"}`)}
	b, err := Canonical(entry)
	if want := `{"cluster":"eu-1","item":{"type":"basic","username":"bob"},"sequence":7,"storeEpoch":"1970-01-01T00:01:40Z"}`; err != nil || string(b) != want {
		t.Errorf("an entry signs %s, %v; want %s", b, err, want)
	}
	mark := HighWaterMark{Sequence: 7, Cluster: "eu-1", StoreEpoch: at(100), IssueTime: at(200)}
	b, err = Canonical(mark)
	if want := `{"cluster":"eu-1","issueTime":"1970-01-01T00:03:20Z","sequence":7,"storeEpoch":"1970-01-01T00:01:40Z"}`; err != nil || string(b) != want {
		t.Errorf("a mark signs %s, %v; want %s", b, err, want)
	}
	entryBut := func(edit func(*RevocationEntry)) RevocationEntry { e := entry; edit(&e); return e }
	markBut := func(edit func(*HighWaterMark)) HighWaterMark { m := mark; edit(&m); return m }
	for _, tt := range []struct {
		name    string
		content interface{ Validate() error }
		ok      bool
	}{
		{"an entry", entry, true},
		{"an entry without a Cluster", entryBut(func(e *RevocationEntry) { e.Cluster = "" }), false},
		{"an entry without a storeEpoch", entryBut(func(e *RevocationEntry) { e.StoreEpoch = Time{} }), false},
		{"an entry at sequence 0", entryBut(func(e *RevocationEntry) { e.Sequence = 0 }), false},
		{"an entry without an item", entryBut(func(e *RevocationEntry) { e.Item = nil }), false},
		{"an entry whose item is no object", entryBut(func(e *RevocationEntry) { e.Item = json.RawMessage(`[]`) }), false},
		{"a mark", mark, true},
		{"the mark of a feed without entries", markBut(func(m *HighWaterMark) { m.Sequence = 0 }), true},
		{"a mark without a Cluster", markBut(func(m *HighWaterMark) { m.Cluster = "" }), false},
		{"a mark without a storeEpoch", markBut(func(m *HighWaterMark) { m.StoreEpoch = Time{} }), false},
		{"a mark without an issue time", markBut(func(m *HighWaterMark) { m.IssueTime = Time{} }), false},
	} {
		if err := tt.content.Validate(); (err == nil) != tt.ok || err != nil && !errors.Is(err, ErrContent) {
			t.Errorf("%s: Validate = %v, want valid %v", tt.name, err, tt.ok)
		}
	}
}

// TestRootChain: the pinned root extends the chain by a link it signs;
// anchor sets then verify against the newest root only; a link the newest
// root did not sign, naming another previous root, not after the newest
// link, or naming a root already in the chain is refused.
func TestRootChain(t *testing.T) {
	root1, root2, root3, online := newKey(t), newKey(t), newKey(t), newKey(t)
	chain, err := NewRootChain(&root1.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	link := func(signer *ecdsa.PrivateKey, prev *ecdsa.PrivateKey, next *ecdsa.PrivateKey, v int64) Envelope {
		der, err := PublicKeyDER(&next.PublicKey)
		if err != nil {
			t.Fatal(err)
		}
		env, err := Sign(t.Context(), KeySigner{Key: signer}, RootLink{Version: at(v), PreviousKeyID: mustID(t, &prev.PublicKey), RootKey: der})
		if err != nil {
			t.Fatal(err)
		}
		return env
	}
	chain2, l, err := chain.Extend(link(root1, root1, root2, 100))
	if err != nil || len(chain2.Roots) != 2 || l.PreviousKeyID != mustID(t, &root1.PublicKey) {
		t.Fatalf("Extend = %+v, %v", chain2, err)
	}
	set, err := Sign(t.Context(), KeySigner{Key: root2}, anchor(t, 200, 200, online))
	if err != nil {
		t.Fatal(err)
	}
	if a, err := chain2.OpenAnchorSet(set); err != nil || !a.OpensEpoch() {
		t.Errorf("OpenAnchorSet by the newest root = %+v, %v", a, err)
	}
	if _, err := chain.OpenAnchorSet(set); !errors.Is(err, ErrSignature) {
		t.Errorf("OpenAnchorSet with the old chain = %v, want ErrSignature", err)
	}
	old, err := Sign(t.Context(), KeySigner{Key: root1}, anchor(t, 300, 200, online))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := chain2.OpenAnchorSet(old); !errors.Is(err, ErrSignature) {
		t.Errorf("OpenAnchorSet by a superseded root = %v, want ErrSignature", err)
	}
	for name, tc := range map[string]struct {
		env  Envelope
		want error
	}{
		"signed by a superseded root": {env: link(root1, root2, root3, 300), want: ErrSignature},
		"following another root":      {env: link(root2, root1, root3, 300), want: ErrOrder},
		"not after the newest link":   {env: link(root2, root2, root3, 100), want: ErrOrder},
		"naming a root of the chain":  {env: link(root2, root2, root1, 300), want: ErrOrder},
	} {
		if _, _, err := chain2.Extend(tc.env); !errors.Is(err, tc.want) {
			t.Errorf("%s: Extend = %v, want %v", name, err, tc.want)
		}
	}
}

// TestCheckOrder: an anchor set above the accepted version either opens
// its epoch or carries the current one; the first must open one.
func TestCheckOrder(t *testing.T) {
	k := newKey(t)
	for _, tc := range []struct {
		name            string
		set             AnchorSet
		accepted, epoch int64
		ok              bool
	}{
		{name: "the first, opening its epoch", set: anchor(t, 100, 100, k), ok: true},
		{name: "the first, carrying no epoch", set: anchor(t, 100, 50, k)},
		{name: "carrying the current epoch", set: anchor(t, 300, 100, k), accepted: 200, epoch: 100, ok: true},
		{name: "opening a new epoch", set: anchor(t, 300, 300, k), accepted: 200, epoch: 100, ok: true},
		{name: "carrying an older epoch", set: anchor(t, 300, 50, k), accepted: 200, epoch: 100},
		{name: "not above the accepted version", set: anchor(t, 200, 100, k), accepted: 200, epoch: 100},
	} {
		acc, ep := uint64(0), uint64(0)
		if tc.accepted > 0 {
			acc, _ = at(tc.accepted).Nanos()
			ep, _ = at(tc.epoch).Nanos()
		}
		err := CheckOrder(tc.set, acc, ep)
		if (err == nil) != tc.ok || (err != nil && !errors.Is(err, ErrOrder)) {
			t.Errorf("%s: CheckOrder = %v, want ok %v", tc.name, err, tc.ok)
		}
	}
}
