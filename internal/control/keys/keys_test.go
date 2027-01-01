// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package keys

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// fingerprint is the server CA fingerprint of the tests' anchor sets.
func fingerprint() string { return "sha256:" + strings.Repeat("ab", 32) }

// newKey returns a P-256 key.
func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// kek returns a KEK of fresh random bytes.
func kek(t *testing.T) *KEK {
	t.Helper()
	b := make([]byte, KEKSize)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	k, err := NewKEK(b)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// rig is a custodian over an in-memory Control Store, pinned to root.
type rig struct {
	store *controlstoretest.Store
	c     *Custodian
	root  *ecdsa.PrivateKey
	clk   *clocktest.Fake
	kek   *KEK
}

func newRig(t *testing.T, o Options) *rig {
	t.Helper()
	clk := clocktest.New(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	r := &rig{store: controlstoretest.New(clk), root: newKey(t), clk: clk}
	if o.KEK == nil {
		o.KEK = kek(t)
	}
	r.kek = o.KEK
	o.Store, o.Clock = r.store, clk
	c, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	r.c = c
	if err := c.PinRoot(t.Context(), &r.root.PublicKey, nil); err != nil {
		t.Fatal(err)
	}
	return r
}

// with returns another custodian over the same store, with the rig's
// KEK unless o names one.
func (r *rig) with(t *testing.T, o Options) *Custodian {
	t.Helper()
	if o.KEK == nil {
		o.KEK = r.kek
	}
	o.Store, o.Clock = r.store, r.clk
	c, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// at returns the signed Time s seconds after 2027-01-01.
func at(s int64) signed.Time {
	return signed.Time{Time: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(s) * time.Second)}
}

// set returns an anchor set signed by signer, of version v and storeEpoch
// e, listing keys.
func set(t *testing.T, signer *ecdsa.PrivateKey, v, e int64, keys ...signed.OnlineKey) signed.Envelope {
	t.Helper()
	env, err := signed.Sign(t.Context(), signed.KeySigner{Key: signer},
		signed.AnchorSet{Version: at(v), StoreEpoch: at(e), OnlineKeys: keys, ServerCAFingerprint: fingerprint()})
	if err != nil {
		t.Fatal(err)
	}
	return env
}

// code returns err's RZ code.
func code(err error) string {
	c, _ := errcode.CodeOf(err)
	return c
}

// TestKEK reads exactly 32 bytes and binds each wrapped key to its
// purpose and ID.
func TestKEK(t *testing.T) {
	dir := t.TempDir()
	for name, size := range map[string]int{"short": 31, "with a newline": 33} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, bytes.Repeat([]byte{1}, size), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadKEK(p); err == nil {
			t.Errorf("%s: LoadKEK accepted %d bytes", name, size)
		}
	}
	p := filepath.Join(dir, "kek")
	if err := os.WriteFile(p, bytes.Repeat([]byte{7}, KEKSize), 0o600); err != nil {
		t.Fatal(err)
	}
	k, err := LoadKEK(p)
	if err != nil || !strings.HasPrefix(k.ID(), "sha256:") {
		t.Fatalf("LoadKEK = %v", err)
	}
	wrapped, err := k.seal("ca", "server", []byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := k.open("ca", "server", wrapped); err != nil || string(got) != "secret" {
		t.Errorf("open = %q, %v", got, err)
	}
	for name, tc := range map[string]struct {
		purpose, id string
		wrapped     []byte
	}{
		"another ID":        {"ca", "node", wrapped},
		"another purpose":   {"online", "server", wrapped},
		"a flipped byte":    {"ca", "server", append(append([]byte{}, wrapped[:len(wrapped)-1]...), wrapped[len(wrapped)-1]^1)},
		"a truncated value": {"ca", "server", wrapped[:8]},
	} {
		if _, err := k.open(tc.purpose, tc.id, tc.wrapped); !errors.Is(err, errUnwrap) {
			t.Errorf("%s: open = %v", name, err)
		}
	}
	if _, err := kek(t).open("ca", "server", wrapped); !errors.Is(err, errUnwrap) {
		t.Errorf("open under another KEK = %v", err)
	}
}

// TestDerive: a derived key is HKDF-SHA-256 of the KEK, its purpose and its
// salt, in the two steps of RFC 5869, so replicas of every release derive the
// same one, and no other purpose, salt or KEK does.
func TestDerive(t *testing.T) {
	secret := bytes.Repeat([]byte{7}, KEKSize)
	k, err := NewKEK(secret)
	if err != nil {
		t.Fatal(err)
	}
	mac := func(key []byte, parts ...string) []byte {
		h := hmac.New(sha256.New, key)
		for _, p := range parts {
			h.Write([]byte(p))
		}
		return h.Sum(nil)
	}
	got, err := k.Derive("letter", []byte("salt"))
	if err != nil {
		t.Fatal(err)
	}
	if want := mac(mac([]byte("salt"), string(secret)), "ruralz.derived-key.v1\x00letter", "\x01"); !bytes.Equal(got, want) {
		t.Errorf("Derive = %x, want %x", got, want)
	}
	for name, tc := range map[string]struct {
		k             *KEK
		purpose, salt string
	}{
		"another purpose": {k, "other", "salt"},
		"another salt":    {k, "letter", "other"},
		"another KEK":     {kek(t), "letter", "salt"},
	} {
		other, err := tc.k.Derive(tc.purpose, []byte(tc.salt))
		if err != nil || len(other) != KEKSize || bytes.Equal(other, got) {
			t.Errorf("%s: Derive = %x, %v, want another key of %d bytes", name, other, err, KEKSize)
		}
	}
	for _, format := range []string{"%v", "%+v", "%s"} {
		if text := fmt.Sprintf(format, k); text != k.ID() {
			t.Errorf("a KEK printed with %s = %q, want its ID", format, text)
		}
	}
}

// TestFirstAnchorSet: no key signs before an anchor set lists one; the
// first set, opening its epoch, makes the held key active, and the
// custodian then signs with it.
func TestFirstAnchorSet(t *testing.T) {
	r := newRig(t, Options{})
	if _, err := r.c.Signer(); code(err) != CodeKeyUnavailable {
		t.Errorf("Signer before any anchor set = %v, want RZ-CP-014", err)
	}
	k1, err := r.c.EnsureOnlineKey(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := r.c.EnsureOnlineKey(t.Context(), nil); err != nil || again.KeyID != k1.KeyID {
		t.Errorf("EnsureOnlineKey again = %s, %v; want %s", again.KeyID, err, k1.KeyID)
	}
	got, err := r.c.AcceptAnchorSet(t.Context(), set(t, r.root, 100, 100, k1), nil)
	if err != nil || !got.OpensEpoch() {
		t.Fatalf("AcceptAnchorSet = %+v, %v", got, err)
	}
	var accepted controlstore.AnchorSet
	var epoch uint64
	_ = r.store.View(func(v controlstore.View) { accepted, _ = v.AnchorSet(); epoch = v.Epoch() })
	if want, _ := at(100).Nanos(); accepted.Version != want || epoch != want {
		t.Errorf("the store accepted version %d at epoch %d, want %d", accepted.Version, epoch, want)
	}
	s, err := r.c.Signer()
	if err != nil {
		t.Fatal(err)
	}
	env, err := signed.Sign(t.Context(), s, signed.Revision{Digest: "sha256:" + strings.Repeat("c", 64), Environment: "prod", KeyID: k1.KeyID, Time: at(150)})
	if err != nil || env.KeyID != k1.KeyID {
		t.Fatalf("Sign = %s, %v", env.KeyID, err)
	}
	pub, err := k1.Key()
	if err != nil {
		t.Fatal(err)
	}
	if err := signed.Verify(env, pub); err != nil {
		t.Errorf("the Revision does not verify with the online key: %v", err)
	}
}

// TestAcceptedAnchorSet: AcceptedAnchorSet returns the accepted anchor set,
// with the Plugin trust policy Nodes verify under, and none before one is
// accepted.
func TestAcceptedAnchorSet(t *testing.T) {
	r := newRig(t, Options{ServerCA: func() (string, bool) { return fingerprint(), true }})
	if _, ok, err := r.c.AcceptedAnchorSet(); ok || err != nil {
		t.Fatalf("AcceptedAnchorSet before one is accepted = %v, %v", ok, err)
	}
	k1, err := r.c.EnsureOnlineKey(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	env, err := signed.Sign(t.Context(), signed.KeySigner{Key: r.root}, signed.AnchorSet{
		Version: at(100), StoreEpoch: at(100), OnlineKeys: []signed.OnlineKey{k1}, ServerCAFingerprint: fingerprint(),
		PluginTrustPolicy: []byte(`{"mode":"warn"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.c.AcceptAnchorSet(t.Context(), env, nil); err != nil {
		t.Fatal(err)
	}
	got, ok, err := r.c.AcceptedAnchorSet()
	if err != nil || !ok || string(got.PluginTrustPolicy) != `{"mode":"warn"}` || !got.Version.Equal(at(100).Time) {
		t.Errorf("AcceptedAnchorSet = %+v, %v, %v", got, ok, err)
	}
}

// TestAnchorSetRefusals: a set the root did not sign, one not above the
// accepted version, one carrying an older epoch, one naming another
// server CA, one whose Plugin trust policy no Node can use and any set
// before a root is pinned are RZ-CP-024, and the accepted set stays.
func TestAnchorSetRefusals(t *testing.T) {
	r := newRig(t, Options{ServerCA: func() (string, bool) { return fingerprint(), true }})
	k1, err := r.c.EnsureOnlineKey(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.c.AcceptAnchorSet(t.Context(), set(t, r.root, 100, 100, k1), nil); err != nil {
		t.Fatal(err)
	}
	otherCA, err := signed.Sign(t.Context(), signed.KeySigner{Key: r.root},
		signed.AnchorSet{Version: at(300), StoreEpoch: at(100), OnlineKeys: []signed.OnlineKey{k1}, ServerCAFingerprint: "sha256:" + strings.Repeat("0", 64)})
	if err != nil {
		t.Fatal(err)
	}
	policy, err := signed.Sign(t.Context(), signed.KeySigner{Key: r.root}, signed.AnchorSet{
		Version: at(300), StoreEpoch: at(100), OnlineKeys: []signed.OnlineKey{k1}, ServerCAFingerprint: fingerprint(),
		PluginTrustPolicy: json.RawMessage(`{"mode":"enforce","keys":["plugins.pem"]}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, env := range map[string]signed.Envelope{
		"signed by another key":                 set(t, newKey(t), 300, 100, k1),
		"not above the accepted":                set(t, r.root, 100, 100, k1),
		"carrying an older epoch":               set(t, r.root, 300, 50, k1),
		"naming another server CA":              otherCA,
		"a Plugin trust policy no Node can use": policy,
	} {
		if _, err := r.c.AcceptAnchorSet(t.Context(), env, nil); code(err) != CodeTrustRefused {
			t.Errorf("%s: AcceptAnchorSet = %v, want RZ-CP-024", name, err)
		}
	}
	var accepted controlstore.AnchorSet
	_ = r.store.View(func(v controlstore.View) { accepted, _ = v.AnchorSet() })
	if want, _ := at(100).Nanos(); accepted.Version != want {
		t.Errorf("a refused set replaced the accepted one: %d", accepted.Version)
	}
	unpinned := &rig{}
	unpinned.store = controlstoretest.New(r.clk)
	c, err := New(Options{Store: unpinned.store, KEK: kek(t)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.AcceptAnchorSet(t.Context(), set(t, r.root, 100, 100, k1), nil); code(err) != CodeTrustRefused {
		t.Errorf("AcceptAnchorSet without a root = %v, want RZ-CP-024", err)
	}
}

// TestRotationAndEmergencyRemoval: a set adding a rotated key beside the
// active one keeps the active key; a set dropping the active key makes
// the newest held key it lists active at once.
func TestRotationAndEmergencyRemoval(t *testing.T) {
	r := newRig(t, Options{})
	k1, err := r.c.EnsureOnlineKey(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.c.AcceptAnchorSet(t.Context(), set(t, r.root, 100, 100, k1), nil); err != nil {
		t.Fatal(err)
	}
	r.clk.Advance(time.Hour)
	k2, err := r.c.Rotate(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.c.AcceptAnchorSet(t.Context(), set(t, r.root, 200, 100, k1, k2), nil); err != nil {
		t.Fatal(err)
	}
	if s := signerID(t, r.c); s != k1.KeyID {
		t.Errorf("after adding the rotated key the active key is %s, want %s", s, k1.KeyID)
	}
	keys, active, err := r.c.OnlineKeys()
	if err != nil || len(keys) != 2 || keys[0].KeyID != k1.KeyID || active != k1.KeyID {
		t.Errorf("OnlineKeys = %+v %s, %v", keys, active, err)
	}
	removal, err := signed.Sign(t.Context(), signed.KeySigner{Key: r.root}, signed.AnchorSet{
		Version: at(300), StoreEpoch: at(300), OnlineKeys: []signed.OnlineKey{k2}, ServerCAFingerprint: fingerprint(), CompromisedSince: ptr(at(150)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.c.AcceptAnchorSet(t.Context(), removal, nil); err != nil {
		t.Fatal(err)
	}
	if s := signerID(t, r.c); s != k2.KeyID {
		t.Errorf("after the emergency removal the active key is %s, want %s", s, k2.KeyID)
	}
}

// TestPlannedRotation: a key an accepted anchor set adds is pending until
// it is activated, and the old key is retired after it; neither the active
// key nor one no set lists can be activated or retired out of turn.
func TestPlannedRotation(t *testing.T) {
	r := newRig(t, Options{})
	if got, err := r.c.Pending(); err != nil || got != "" {
		t.Errorf("Pending without an anchor set = %q, %v, want none", got, err)
	}
	k1, err := r.c.EnsureOnlineKey(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.c.AcceptAnchorSet(t.Context(), set(t, r.root, 100, 100, k1), nil); err != nil {
		t.Fatal(err)
	}
	r.clk.Advance(time.Hour)
	k2, err := r.c.Rotate(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := r.c.Pending(); err != nil || got != "" {
		t.Errorf("Pending before a set lists the new key = %q, %v, want none", got, err)
	}
	if err := r.c.Activate(t.Context(), k2.KeyID, nil); code(err) != CodeKeyUnavailable {
		t.Errorf("Activate of a key no set lists = %v, want %s", err, CodeKeyUnavailable)
	}
	if _, err := r.c.AcceptAnchorSet(t.Context(), set(t, r.root, 200, 100, k1, k2), nil); err != nil {
		t.Fatal(err)
	}
	if got, err := r.c.Pending(); err != nil || got != k2.KeyID {
		t.Errorf("Pending = %q, %v, want %s", got, err, k2.KeyID)
	}
	if got, err := r.c.Retired(); err != nil || len(got) != 0 {
		t.Errorf("Retired before the switch = %v, %v, want none", got, err)
	}
	if err := r.c.Activate(t.Context(), k2.KeyID, []byte(`{"action":"key.rotated"}`)); err != nil {
		t.Fatal(err)
	}
	if err := r.c.Activate(t.Context(), k2.KeyID, []byte(`{"action":"again"}`)); err != nil {
		t.Errorf("Activate of the active key = %v, want nothing changed", err)
	}
	if s := signerID(t, r.c); s != k2.KeyID {
		t.Errorf("after Activate the signer is %s, want %s", s, k2.KeyID)
	}
	if got, err := r.c.Pending(); err != nil || got != "" {
		t.Errorf("Pending after the switch = %q, %v, want none", got, err)
	}
	if got, err := r.c.Retired(); err != nil || !slices.Equal(got, []string{k1.KeyID}) {
		t.Errorf("Retired = %v, %v, want %s", got, err, k1.KeyID)
	}
	if err := r.c.Retire(t.Context(), k2.KeyID, nil); code(err) != CodeKeyUnavailable {
		t.Errorf("Retire of the active key = %v, want %s", err, CodeKeyUnavailable)
	}
	for range 2 {
		if err := r.c.Retire(t.Context(), k1.KeyID, []byte(`{"action":"key.rotated"}`)); err != nil {
			t.Fatal(err)
		}
	}
	keys, active, err := r.c.OnlineKeys()
	if err != nil || len(keys) != 1 || keys[0].KeyID != k2.KeyID || active != k2.KeyID {
		t.Errorf("OnlineKeys after Retire = %+v %s, %v, want %s alone", keys, active, err, k2.KeyID)
	}
	if got, err := r.c.Pending(); err != nil || got != "" {
		t.Errorf("Pending while the set still lists the retired key = %q, %v, want none", got, err)
	}
	var audited int
	_ = r.store.View(func(v controlstore.View) { audited = len(v.AuditEntries()) })
	if audited != 2 {
		t.Errorf("%d audit entries, want one for the switch and one for the retirement", audited)
	}
}

func ptr[T any](v T) *T { return &v }

// signerID returns the key ID of c's signer.
func signerID(t *testing.T, c *Custodian) string {
	t.Helper()
	s, err := c.Signer()
	if err != nil {
		t.Fatal(err)
	}
	id, err := signed.KeyID(s.Public())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// TestRootLink: a link the pinned root signs moves anchor sets to the
// next root; a refused link is RZ-CP-024 and changes nothing.
func TestRootLink(t *testing.T) {
	r := newRig(t, Options{})
	root2 := newKey(t)
	der, err := signed.PublicKeyDER(&root2.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	id1, err := signed.KeyID(&r.root.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	bad, err := signed.Sign(t.Context(), signed.KeySigner{Key: newKey(t)}, signed.RootLink{Version: at(50), PreviousKeyID: id1, RootKey: der})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.c.AcceptRootLink(t.Context(), bad, nil); code(err) != CodeTrustRefused {
		t.Errorf("AcceptRootLink of a link the root did not sign = %v", err)
	}
	link, err := signed.Sign(t.Context(), signed.KeySigner{Key: r.root}, signed.RootLink{Version: at(50), PreviousKeyID: id1, RootKey: der})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.c.AcceptRootLink(t.Context(), link, nil); err != nil {
		t.Fatal(err)
	}
	chain, links, ok, err := r.c.RootChain()
	if err != nil || !ok || len(chain.Roots) != 2 || len(links) != 1 {
		t.Fatalf("RootChain = %+v %d links, %v %v", chain, len(links), ok, err)
	}
	k1, err := r.c.EnsureOnlineKey(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.c.AcceptAnchorSet(t.Context(), set(t, r.root, 100, 100, k1), nil); code(err) != CodeTrustRefused {
		t.Errorf("an anchor set by the superseded root = %v, want RZ-CP-024", err)
	}
	if _, err := r.c.AcceptAnchorSet(t.Context(), set(t, root2, 100, 100, k1), nil); err != nil {
		t.Errorf("an anchor set by the new root = %v", err)
	}
}

// TestRootLinksOf: a view gives the root links oldest first, as Nodes
// receive them, and the index of the chain moves with each of them and with
// nothing else.
func TestRootLinksOf(t *testing.T) {
	read := func(store *controlstoretest.Store) (links []signed.Envelope, index uint64) {
		t.Helper()
		var err error
		if verr := store.View(func(v controlstore.View) { links, err = RootLinksOf(v); index = RootChainIndex(v) }); verr != nil || err != nil {
			t.Fatal(verr, err)
		}
		return links, index
	}
	r := newRig(t, Options{})
	links, pinned := read(r.store)
	if len(links) != 0 || pinned == 0 {
		t.Errorf("before a rotation there are %d links at index %d", len(links), pinned)
	}
	previous, want := r.root, []signed.Envelope{}
	for i := range int64(3) {
		next := newKey(t)
		der, err := signed.PublicKeyDER(&next.PublicKey)
		if err != nil {
			t.Fatal(err)
		}
		id, err := signed.KeyID(&previous.PublicKey)
		if err != nil {
			t.Fatal(err)
		}
		link, err := signed.Sign(t.Context(), signed.KeySigner{Key: previous}, signed.RootLink{Version: at(50 + i), PreviousKeyID: id, RootKey: der})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.c.AcceptRootLink(t.Context(), link, nil); err != nil {
			t.Fatal(err)
		}
		previous, want = next, append(want, link)
		got, index := read(r.store)
		if !reflect.DeepEqual(got, want) || index <= pinned {
			t.Errorf("after link %d there are %d links at index %d, want %d after %d", i+1, len(got), index, len(want), pinned)
		}
		pinned = index
	}
	if _, err := r.c.EnsureOnlineKey(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if _, index := read(r.store); index != pinned {
		t.Error("a new online key moved the chain's index")
	}
	if links, index := read(controlstoretest.New(r.clk)); len(links) != 0 || index != 0 {
		t.Errorf("without a root there are %d links at index %d", len(links), index)
	}
}

// TestPinRootKeepsTheChain: a second pin leaves the first root.
func TestPinRootKeepsTheChain(t *testing.T) {
	r := newRig(t, Options{})
	if err := r.c.PinRoot(t.Context(), &newKey(t).PublicKey, nil); err != nil {
		t.Fatal(err)
	}
	chain, _, _, err := r.c.RootChain()
	if err != nil {
		t.Fatal(err)
	}
	if id, _ := signed.KeyID(&r.root.PublicKey); len(chain.Roots) != 1 || chain.Roots[0].KeyID != id {
		t.Errorf("the chain = %+v, want the first root alone", chain)
	}
}

// TestRewrap: a replica given the new KEK and the previous one opens
// keys the previous wrapped; Rewrap moves them, after which the new KEK
// alone opens them and the previous alone no longer does.
func TestRewrap(t *testing.T) {
	old, next := kek(t), kek(t)
	r := newRig(t, Options{KEK: old})
	k1, err := r.c.EnsureOnlineKey(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.c.AcceptAnchorSet(t.Context(), set(t, r.root, 100, 100, k1), nil); err != nil {
		t.Fatal(err)
	}
	ca := newKey(t)
	if err := r.c.SealKey(t.Context(), "ca", "server", ca, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := r.with(t, Options{KEK: next}).Signer(); code(err) != CodeKeyUnavailable {
		t.Errorf("the new KEK alone before the rewrap = %v, want RZ-CP-014", err)
	}
	both := r.with(t, Options{KEK: next, PreviousKEK: old})
	if signerID(t, both) != k1.KeyID {
		t.Fatal("the previous KEK does not open the online key")
	}
	n, err := both.Rewrap(t.Context(), nil)
	if err != nil || n != 2 {
		t.Fatalf("Rewrap = %d, %v; want 2", n, err)
	}
	if n, err := both.Rewrap(t.Context(), nil); err != nil || n != 0 {
		t.Errorf("a second Rewrap = %d, %v", n, err)
	}
	alone := r.with(t, Options{KEK: next})
	if signerID(t, alone) != k1.KeyID {
		t.Error("the new KEK does not open the rewrapped online key")
	}
	if got, ok, err := alone.PrivateKey("ca", "server"); err != nil || !ok || !got.Equal(ca) {
		t.Errorf("PrivateKey after the rewrap = %v %v", ok, err)
	}
	if _, err := r.with(t, Options{KEK: old}).Signer(); code(err) != CodeKeyUnavailable {
		t.Errorf("the previous KEK alone after the rewrap = %v, want RZ-CP-014", err)
	}
}

// TestCheckKEK: a replica holds the key-encryption key of its deployment when
// every key in the Control Store, an online key, a CA key or sealed bytes, is
// wrapped under the one it has or the one that replaces; any other is named,
// with no part of a key. A Control Store without keys, and an external online
// key, which it does not hold, need none.
func TestCheckKEK(t *testing.T) {
	other := kek(t)
	external := signed.KeySigner{Key: newKey(t)}
	online := func(r *rig) {
		if _, err := r.c.EnsureOnlineKey(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
	}
	ca := func(r *rig) {
		if err := r.c.SealKey(t.Context(), "ca", "node", newKey(t), nil); err != nil {
			t.Fatal(err)
		}
	}
	totp := func(r *rig) {
		put, err := r.c.SealBytesOp("totp", "alice", []byte("secret-bytes"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.store.Propose(t.Context(), controlstore.Proposal{Ops: []controlstore.Op{put}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		o    Options
		fill func(r *rig)
		// kek and previous are given the key that wrapped the keys.
		kek, previous func(own *KEK) *KEK
		// names is part of the key that the refusal names, empty for none.
		names string
	}{
		{"no key yet", Options{}, func(*rig) {}, func(*KEK) *KEK { return other }, nil, ""},
		{"the same key", Options{}, func(r *rig) { online(r); ca(r); totp(r) }, func(own *KEK) *KEK { return own }, nil, ""},
		{"the key that it replaces", Options{}, func(r *rig) { online(r); ca(r); totp(r) }, func(*KEK) *KEK { return other }, func(own *KEK) *KEK { return own }, ""},
		{"another key for an online key", Options{}, online, func(*KEK) *KEK { return other }, nil, "online/"},
		{"another key for a CA key", Options{}, ca, func(*KEK) *KEK { return other }, nil, "ca/node"},
		{"another key for sealed bytes", Options{}, totp, func(*KEK) *KEK { return other }, nil, "totp/alice"},
		{"two other keys", Options{}, ca, func(*KEK) *KEK { return other }, func(*KEK) *KEK { return kek(t) }, "ca/node"},
		{"an external online key", Options{External: external}, online, func(*KEK) *KEK { return other }, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, tc.o)
			tc.fill(r)
			var previous *KEK
			if tc.previous != nil {
				previous = tc.previous(r.kek)
			}
			var err error
			if verr := r.store.View(func(v controlstore.View) { err = CheckKEK(v, tc.kek(r.kek), previous) }); verr != nil {
				t.Fatal(verr)
			}
			if tc.names == "" {
				if err != nil {
					t.Errorf("CheckKEK = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.names) || !strings.Contains(err.Error(), r.kek.ID()) {
				t.Errorf("CheckKEK = %v, want an error that names the key %s and the key-encryption key %s", err, tc.names, r.kek.ID())
			}
		})
	}
}

// TestExternalSigner: an external key is recorded without private
// material and signs once a set lists it; another external key, or the
// local driver, cannot sign for it.
func TestExternalSigner(t *testing.T) {
	ext := signed.KeySigner{Key: newKey(t)}
	r := newRig(t, Options{External: ext})
	k, err := r.c.EnsureOnlineKey(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if id, _ := signed.KeyID(&ext.Key.PublicKey); k.KeyID != id {
		t.Fatalf("the external key ID = %s, want %s", k.KeyID, id)
	}
	if _, err := r.c.AcceptAnchorSet(t.Context(), set(t, r.root, 100, 100, k), nil); err != nil {
		t.Fatal(err)
	}
	if s, err := r.c.Signer(); err != nil || s != signed.Signer(ext) {
		t.Errorf("Signer = %v, %v; want the external signer", s, err)
	}
	var wrapped bool
	_ = r.store.View(func(v controlstore.View) {
		rec, _ := v.Record(bucketKeys, prefixOnline+k.KeyID)
		wrapped = bytes.Contains(rec.Value, []byte(`"wrapped"`))
	})
	if wrapped {
		t.Error("the external key's record holds private material")
	}
	if _, err := r.with(t, Options{External: signed.KeySigner{Key: newKey(t)}}).Signer(); code(err) != CodeKeyUnavailable {
		t.Errorf("another external key = %v, want RZ-CP-014", err)
	}
	if _, err := r.with(t, Options{}).Signer(); code(err) != CodeKeyUnavailable {
		t.Errorf("the local driver for an external key = %v, want RZ-CP-014", err)
	}
}

// TestSealKey stores a key once and returns it; a missing key is not
// found.
func TestSealKey(t *testing.T) {
	r := newRig(t, Options{})
	first, second := newKey(t), newKey(t)
	if err := r.c.SealKey(t.Context(), "ca", "node", first, nil); err != nil {
		t.Fatal(err)
	}
	if err := r.c.SealKey(t.Context(), "ca", "node", second, nil); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := r.c.PrivateKey("ca", "node"); err != nil || !ok || !got.Equal(first) {
		t.Errorf("PrivateKey = %v %v; want the first key", ok, err)
	}
	if _, ok, err := r.c.PrivateKey("ca", "peer"); ok || err != nil {
		t.Errorf("a missing key = %v %v", ok, err)
	}
	if err := r.c.SealKey(t.Context(), purposeOnline, "x", first, nil); err == nil {
		t.Error("SealKey took the online purpose")
	}
}

// TestAuditCommitsWithTheChange: a change's audit entry commits in the
// change's own entry, and a refused change leaves none.
func TestAuditCommitsWithTheChange(t *testing.T) {
	r := newRig(t, Options{})
	k1, err := r.c.Rotate(t.Context(), []byte(`{"action":"key.rotated"}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.c.AcceptAnchorSet(t.Context(), set(t, newKey(t), 100, 100, k1), []byte(`{"action":"refused"}`)); code(err) != CodeTrustRefused {
		t.Fatalf("a refused set = %v", err)
	}
	if _, err := r.c.AcceptAnchorSet(t.Context(), set(t, r.root, 100, 100, k1), []byte(`{"action":"trust-policy.changed"}`)); err != nil {
		t.Fatal(err)
	}
	var entries []controlstore.AuditEntry
	_ = r.store.View(func(v controlstore.View) { entries = v.AuditEntries() })
	var got []string
	for _, e := range entries {
		got = append(got, string(e.Data))
	}
	if want := `{"action":"key.rotated"}|{"action":"trust-policy.changed"}`; strings.Join(got, "|") != want {
		t.Errorf("audit entries %q, want %s", got, want)
	}
}

// TestFollowerRefuses: a replica that does not lead proposes nothing.
func TestFollowerRefuses(t *testing.T) {
	r := newRig(t, Options{})
	r.store.SetLeading(false)
	if _, err := r.c.Rotate(t.Context(), nil); !errors.Is(err, controlstore.ErrNoLeader) {
		t.Errorf("Rotate on a follower = %v, want RZ-CP-004", err)
	}
}

// TestSealedBytes stores secret bytes under the KEK, bound to their
// purpose and ID, rewraps them with the keys, and deletes them.
func TestSealedBytes(t *testing.T) {
	r := newRig(t, Options{})
	put, err := r.c.SealBytesOp("totp", "alice", []byte("secret-bytes"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.Propose(t.Context(), controlstore.Proposal{Ops: []controlstore.Op{put}}); err != nil {
		t.Fatal(err)
	}
	if b, ok, err := r.c.Bytes("totp", "alice"); err != nil || !ok || string(b) != "secret-bytes" {
		t.Errorf("Bytes = %q, %v, %v", b, ok, err)
	}
	if _, ok, _ := r.c.Bytes("totp", "bob"); ok {
		t.Error("Bytes found an absent record")
	}
	if _, err := r.c.SealBytesOp("online", "x", nil); err == nil {
		t.Error("SealBytesOp took the online purpose")
	}
	next := r.with(t, Options{KEK: kek(t), PreviousKEK: r.kek})
	if _, ok, err := next.Bytes("totp", "alice"); !ok || err != nil {
		t.Fatalf("the previous KEK's bytes do not open: %v", err)
	}
	if n, err := next.Rewrap(t.Context(), nil); err != nil || n == 0 {
		t.Fatalf("Rewrap = %d, %v", n, err)
	}
	if _, err := r.store.Propose(t.Context(), controlstore.Proposal{Ops: []controlstore.Op{next.DeleteSealedOp("totp", "alice")}}); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := next.Bytes("totp", "alice"); ok {
		t.Error("the deleted record is still stored")
	}
}
