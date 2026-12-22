// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package keys

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"encoding/pem"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// serverCA is the Options.ServerCA of a deployment whose server CA has
// the tests' fingerprint.
func serverCA() (string, bool) { return fingerprint(), true }

// trust returns the custodian's trust.
func (r *rig) trust(t *testing.T) Trust {
	t.Helper()
	tr, err := r.c.Trust()
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

// states describes the held keys, oldest first, by the names given to
// their IDs.
func states(tr Trust, names map[string]string) string {
	out := make([]string, len(tr.Keys))
	for i, k := range tr.Keys {
		out[i] = names[k.KeyID] + " " + string(k.State)
	}
	return strings.Join(out, ", ")
}

// listed names the keys of an anchor set.
func listed(keys []signed.OnlineKey, names map[string]string) string {
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = names[k.KeyID]
	}
	return strings.Join(out, " ")
}

// signNext signs a deployment's next anchor set as the offline root does,
// version v seconds after 2027-01-01, after edit changed it.
func signNext(t *testing.T, r *rig, v int64, edit func(*signed.UnsignedAnchorSet)) signed.Envelope {
	t.Helper()
	next, ok := r.trust(t).NextAnchorSet(nil)
	if !ok {
		t.Fatal("no next anchor set")
	}
	if edit != nil {
		edit(&next)
	}
	set := signed.AnchorSet{
		Version: at(v), StoreEpoch: at(v), OnlineKeys: next.OnlineKeys, ServerCAFingerprint: next.ServerCAFingerprint,
		PluginTrustPolicy: next.PluginTrustPolicy, CompromisedSince: next.CompromisedSince,
	}
	if next.StoreEpoch != nil {
		set.StoreEpoch = *next.StoreEpoch
	}
	env, err := signed.Sign(t.Context(), signed.KeySigner{Key: r.root}, set)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

// TestTrustThroughARotation follows the online keys' states and the next
// anchor set through the first set, a rotation and an emergency removal:
// each next set is the one the custodian then accepts, a created key is
// added once, a key the accepted set left out is never listed again, and
// compromisedSince stays.
func TestTrustThroughARotation(t *testing.T) {
	r := newRig(t, Options{ServerCA: serverCA})
	names := map[string]string{}
	create := func(name string) signed.OnlineKey {
		t.Helper()
		k, created, err := r.c.CreateOnlineKey(t.Context(), nil)
		if err != nil || !created || k.State != KeyNew || k.External {
			t.Fatalf("CreateOnlineKey = %+v, %t, %v, want a new key the Control Store holds", k, created, err)
		}
		names[k.KeyID] = name
		return k.OnlineKey
	}
	check := func(step, wantStates, wantNext string) {
		t.Helper()
		tr := r.trust(t)
		if got := states(tr, names); got != wantStates {
			t.Errorf("%s: the keys are %q, want %q", step, got, wantStates)
		}
		next, ok := tr.NextAnchorSet(nil)
		if got := listed(next.OnlineKeys, names); !ok || got != wantNext || next.ServerCAFingerprint != fingerprint() {
			t.Errorf("%s: the next anchor set lists %q, %t, want %q", step, got, ok, wantNext)
		}
	}
	accept := func(env signed.Envelope) {
		t.Helper()
		if _, err := r.c.AcceptAnchorSet(t.Context(), env, nil); err != nil {
			t.Fatal(err)
		}
	}

	if tr := r.trust(t); tr.StoreEpoch != nil || tr.AnchorSet != nil || tr.SignedAnchorSet != nil || len(tr.Chain.Roots) != 1 || tr.ServerCAFingerprint != fingerprint() {
		t.Errorf("Trust before an anchor set = %+v, want the pinned root and the server CA alone", tr)
	}
	if _, ok := r.trust(t).NextAnchorSet(nil); ok {
		t.Error("there is a next anchor set without a key to list")
	}
	k1 := create("k1")
	check("before an anchor set", "k1 new", "k1")
	if next, _ := r.trust(t).NextAnchorSet(nil); next.StoreEpoch != nil || next.Version != nil || next.CompromisedSince != nil {
		t.Errorf("the first anchor set carries %+v, want one that opens its epoch at the signing time", next)
	}
	first := signNext(t, r, 100, nil)
	accept(first)
	check("after the first set", "k1 active", "k1")
	tr := r.trust(t)
	if tr.StoreEpoch == nil || !tr.StoreEpoch.Equal(at(100).Time) || tr.AnchorSet == nil || !tr.AnchorSet.Version.Equal(at(100).Time) {
		t.Errorf("Trust = epoch %v, set %+v, want the first set's", tr.StoreEpoch, tr.AnchorSet)
	}
	if tr.SignedAnchorSet == nil || string(tr.SignedAnchorSet.Payload) != string(first.Payload) || string(tr.SignedAnchorSet.Signature) != string(first.Signature) {
		t.Errorf("SignedAnchorSet = %+v, want the uploaded envelope", tr.SignedAnchorSet)
	}
	if tr.KeyID(KeyActive) != k1.KeyID || tr.KeyID(KeyPending) != "" || tr.KeyID(KeyNew) != "" {
		t.Errorf("KeyID active %q, pending %q, new %q", tr.KeyID(KeyActive), tr.KeyID(KeyPending), tr.KeyID(KeyNew))
	}

	k2 := create("k2")
	check("after a rotation", "k1 active, k2 new", "k1 k2")
	if next, _ := r.trust(t).NextAnchorSet(nil); next.StoreEpoch == nil || !next.StoreEpoch.Equal(at(100).Time) {
		t.Errorf("the rotation's anchor set has storeEpoch %v, want the current one", next.StoreEpoch)
	}
	create("k3")
	check("after a second rotation before any set", "k1 active, k2 retiring, k3 new", "k1 k3")
	accept(signNext(t, r, 200, func(u *signed.UnsignedAnchorSet) { u.OnlineKeys = []signed.OnlineKey{k1, k2} }))
	check("after a set that lists the second key", "k1 active, k2 pending, k3 retiring", "k1 k2")
	if err := r.c.Activate(t.Context(), k2.KeyID, nil); err != nil {
		t.Fatal(err)
	}
	check("after the switch", "k1 retiring, k2 active, k3 retiring", "k1 k2")

	k4 := create("k4")
	accept(signNext(t, r, 300, func(u *signed.UnsignedAnchorSet) {
		u.OnlineKeys, u.StoreEpoch, u.CompromisedSince = []signed.OnlineKey{k4}, nil, ptr(at(250))
	}))
	check("after an emergency removal", "k1 retiring, k2 retiring, k3 retiring, k4 active", "k4")
	next, _ := r.trust(t).NextAnchorSet(nil)
	if next.CompromisedSince == nil || !next.CompromisedSince.Equal(at(250).Time) || next.StoreEpoch == nil || !next.StoreEpoch.Equal(at(300).Time) {
		t.Errorf("the set after an emergency removal = compromisedSince %v, storeEpoch %v, want both kept", next.CompromisedSince, next.StoreEpoch)
	}
}

// TestTrustWithoutAUsableKey: an anchor set that lists no held key leaves
// none active, and the next set offers the key created after it.
func TestTrustWithoutAUsableKey(t *testing.T) {
	r := newRig(t, Options{ServerCA: serverCA})
	k1, err := r.c.Rotate(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.c.AcceptAnchorSet(t.Context(), set(t, r.root, 100, 100, k1), nil); err != nil {
		t.Fatal(err)
	}
	other, err := signed.NewOnlineKey(&newKey(t).PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.c.AcceptAnchorSet(t.Context(), set(t, r.root, 200, 200, other), nil); err != nil {
		t.Fatal(err)
	}
	names := map[string]string{k1.KeyID: "k1"}
	if got := states(r.trust(t), names); got != "k1 retiring" {
		t.Errorf("the keys are %q, want the dropped key retiring", got)
	}
	if next, ok := r.trust(t).NextAnchorSet(nil); ok {
		t.Errorf("the next anchor set = %+v, want none without a key", next)
	}
	if _, err := r.c.Signer(); code(err) != CodeKeyUnavailable {
		t.Errorf("Signer = %v, want %s", err, CodeKeyUnavailable)
	}
	k2, err := r.c.Rotate(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	names[k2.KeyID] = "k2"
	if next, ok := r.trust(t).NextAnchorSet(nil); !ok || listed(next.OnlineKeys, names) != "k2" {
		t.Errorf("the next anchor set = %+v, %t, want the created key alone", next, ok)
	}
}

// TestNextAnchorSetForm: the next anchor set carries process
// configuration's Plugin trust policy and nothing it lacks, and there is
// none before the deployment has a server CA.
func TestNextAnchorSetForm(t *testing.T) {
	r := newRig(t, Options{ServerCA: serverCA})
	k, err := r.c.Rotate(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	next, ok := r.trust(t).NextAnchorSet(json.RawMessage(`{"mode":"enforce"}`))
	b, err := json.Marshal(next)
	if err != nil {
		t.Fatal(err)
	}
	keyJSON, err := json.Marshal(k)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"onlineKeys":[` + string(keyJSON) + `],"serverCaFingerprint":"` + fingerprint() + `","pluginTrustPolicy":{"mode":"enforce"}}`; !ok || string(b) != want {
		t.Errorf("the next anchor set is %s, %t, want %s", b, ok, want)
	}
	noCA := r.with(t, Options{ServerCA: func() (string, bool) { return "", false }})
	tr, err := noCA.Trust()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := tr.NextAnchorSet(nil); ok {
		t.Error("there is a next anchor set before the server CA exists")
	}
}

// TestCreatedKeysAreBounded: created keys no anchor set lists stay within
// maxUnlisted, whose refusal keeps the newest one new, and an accepted
// anchor set makes room again.
func TestCreatedKeysAreBounded(t *testing.T) {
	r := newRig(t, Options{ServerCA: serverCA})
	var last signed.OnlineKey
	for range maxUnlisted {
		var err error
		if last, err = r.c.Rotate(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := r.c.CreateOnlineKey(t.Context(), nil); !errors.Is(err, ErrUnlistedKeys) {
		t.Fatalf("CreateOnlineKey past the bound = %v, want ErrUnlistedKeys", err)
	}
	tr := r.trust(t)
	if len(tr.Keys) != maxUnlisted || tr.KeyID(KeyNew) != last.KeyID {
		t.Errorf("%d keys, the new one %s, want %d and %s", len(tr.Keys), tr.KeyID(KeyNew), maxUnlisted, last.KeyID)
	}
	if _, err := r.c.AcceptAnchorSet(t.Context(), signNext(t, r, 100, nil), nil); err != nil {
		t.Fatal(err)
	}
	if k, created, err := r.c.CreateOnlineKey(t.Context(), nil); err != nil || !created || k.State != KeyNew {
		t.Errorf("CreateOnlineKey after an anchor set = %+v, %t, %v, want a new key", k, created, err)
	}
}

// TestCreateOnlineKeyAudit: the creation's audit entry is built for the
// created key and commits with it; an entry that fails creates nothing.
func TestCreateOnlineKeyAudit(t *testing.T) {
	r := newRig(t, Options{})
	broken := errors.New("no entry")
	if _, _, err := r.c.CreateOnlineKey(t.Context(), func(signed.OnlineKey) ([]byte, error) { return nil, broken }); !errors.Is(err, broken) {
		t.Errorf("CreateOnlineKey = %v, want the entry's error", err)
	}
	if n := len(r.trust(t).Keys); n != 0 {
		t.Fatalf("%d keys after a failed entry, want none", n)
	}
	k, _, err := r.c.CreateOnlineKey(t.Context(), func(k signed.OnlineKey) ([]byte, error) { return []byte(`{"target":"` + k.KeyID + `"}`), nil })
	if err != nil {
		t.Fatal(err)
	}
	var entries []controlstore.AuditEntry
	var rec controlstore.Record
	_ = r.store.View(func(v controlstore.View) {
		entries = v.AuditEntries()
		rec, _ = v.Record(bucketKeys, prefixOnline+k.KeyID)
	})
	if len(entries) != 1 || string(entries[0].Data) != `{"target":"`+k.KeyID+`"}` || entries[0].Index != rec.CreateIndex {
		t.Errorf("audit entries %+v, want one for the key at index %d", entries, rec.CreateIndex)
	}
}

// TestCreateOnlineKeyExternal: with an external signer the created key is
// the one the signer names; naming it again returns it and commits
// nothing, whatever its state.
func TestCreateOnlineKeyExternal(t *testing.T) {
	ext := signed.KeySigner{Key: newKey(t)}
	r := newRig(t, Options{External: ext, ServerCA: serverCA})
	k, created, err := r.c.CreateOnlineKey(t.Context(), nil)
	if id, _ := signed.KeyID(&ext.Key.PublicKey); err != nil || !created || k.KeyID != id || !k.External || k.State != KeyNew {
		t.Fatalf("CreateOnlineKey = %+v, %t, %v, want the signer's key recorded", k, created, err)
	}
	for _, want := range []KeyState{KeyNew, KeyActive} {
		if want == KeyActive {
			if _, err := r.c.AcceptAnchorSet(t.Context(), signNext(t, r, 100, nil), nil); err != nil {
				t.Fatal(err)
			}
		}
		before := r.store.Proposals
		again, created, err := r.c.CreateOnlineKey(t.Context(), func(signed.OnlineKey) ([]byte, error) { return []byte(`{}`), nil })
		if err != nil || created || again.KeyID != k.KeyID || again.State != want || !again.Created.Equal(k.Created) {
			t.Errorf("CreateOnlineKey of the held key = %+v, %t, %v, want it unchanged and %s", again, created, err, want)
		}
		if r.store.Proposals != before {
			t.Errorf("CreateOnlineKey of the held %s key committed an entry", want)
		}
	}
	next := r.with(t, Options{External: signed.KeySigner{Key: newKey(t)}, ServerCA: serverCA})
	if k2, created, err := next.CreateOnlineKey(t.Context(), nil); err != nil || !created || k2.State != KeyNew || k2.KeyID == k.KeyID {
		t.Errorf("CreateOnlineKey with the signer's next key = %+v, %t, %v, want it recorded", k2, created, err)
	}
}

// TestRotationOrdersKeysByCommit: a rotation switches to the key recorded
// last though the clock of the replica that created it runs behind the
// clock of the one that created the active key.
func TestRotationOrdersKeysByCommit(t *testing.T) {
	r := newRig(t, Options{ServerCA: serverCA})
	k1, err := r.c.Rotate(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.c.AcceptAnchorSet(t.Context(), set(t, r.root, 100, 100, k1), nil); err != nil {
		t.Fatal(err)
	}
	behind, err := New(Options{Store: r.store, KEK: r.kek, Clock: clocktest.New(r.clk.Now().Add(-time.Hour)), ServerCA: serverCA})
	if err != nil {
		t.Fatal(err)
	}
	k2, err := behind.Rotate(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := behind.EnsureOnlineKey(t.Context(), nil); err != nil || again.KeyID != k2.KeyID {
		t.Errorf("EnsureOnlineKey = %s, %v, want the key recorded last", again.KeyID, err)
	}
	if _, err := behind.AcceptAnchorSet(t.Context(), set(t, r.root, 200, 100, k1, k2), nil); err != nil {
		t.Fatal(err)
	}
	if got, err := behind.Pending(); err != nil || got != k2.KeyID {
		t.Errorf("Pending = %q, %v, want the key recorded last, %s", got, err, k2.KeyID)
	}
	if err := behind.Activate(t.Context(), k2.KeyID, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := behind.Retired(); err != nil || !slices.Equal(got, []string{k1.KeyID}) {
		t.Errorf("Retired = %v, %v, want %s", got, err, k1.KeyID)
	}
	keys, _, err := behind.OnlineKeys()
	if err != nil || len(keys) != 2 || keys[0].KeyID != k1.KeyID {
		t.Errorf("OnlineKeys = %+v, %v, want the first key first", keys, err)
	}
}

// hookedStore runs a hook after the custodian's first read.
type hookedStore struct {
	Store
	after func()
}

func (s *hookedStore) View(fn func(controlstore.View)) error {
	err := s.Store.View(fn)
	if after := s.after; after != nil {
		s.after = nil
		after()
	}
	return err
}

// TestTrustChangesTakeTurns: a change committing between the read and the
// commit of another would leave an active key the accepted anchor set
// does not list, or an anchor set the superseded root signed. The second
// change waits its turn, so it sees the first.
func TestTrustChangesTakeTurns(t *testing.T) {
	type change func(context.Context, *Custodian) error
	setup := func(t *testing.T) (r *rig, k1, k2 signed.OnlineKey) {
		t.Helper()
		r = newRig(t, Options{})
		var err error
		if k1, err = r.c.Rotate(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		if _, err = r.c.AcceptAnchorSet(t.Context(), set(t, r.root, 100, 100, k1), nil); err != nil {
			t.Fatal(err)
		}
		if k2, err = r.c.Rotate(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		if _, err = r.c.AcceptAnchorSet(t.Context(), set(t, r.root, 200, 100, k1, k2), nil); err != nil {
			t.Fatal(err)
		}
		return r, k1, k2
	}
	// run runs first, letting second commit right after first's read
	// unless first holds the turn, in which case second runs after it.
	run := func(t *testing.T, r *rig, first, second change) (firstErr, secondErr error) {
		t.Helper()
		st := &hookedStore{Store: r.store}
		c, err := New(Options{Store: st, KEK: r.kek, Clock: r.clk})
		if err != nil {
			t.Fatal(err)
		}
		interleaved := false
		st.after = func() {
			if len(c.turn) == 0 {
				interleaved, secondErr = true, second(t.Context(), c)
			}
		}
		firstErr = first(t.Context(), c)
		if !interleaved {
			secondErr = second(t.Context(), c)
		}
		return firstErr, secondErr
	}

	t.Run("a removal beside the switch to the removed key", func(t *testing.T) {
		r, k1, k2 := setup(t)
		removal := set(t, r.root, 300, 300, k1)
		first, second := run(t, r,
			func(ctx context.Context, c *Custodian) error { return c.Activate(ctx, k2.KeyID, nil) },
			func(ctx context.Context, c *Custodian) error {
				_, err := c.AcceptAnchorSet(ctx, removal, nil)
				return err
			})
		if first != nil || second != nil {
			t.Fatalf("Activate = %v, AcceptAnchorSet = %v", first, second)
		}
		if s := signerID(t, r.c); s != k1.KeyID {
			t.Errorf("the signer is %s, want the key the accepted set lists, %s", s, k1.KeyID)
		}
	})
	t.Run("a root link beside an anchor set of the previous root", func(t *testing.T) {
		r, k1, _ := setup(t)
		late := set(t, r.root, 300, 100, k1)
		link := rootLink(t, r.root, newKey(t), 250)
		first, second := run(t, r,
			func(ctx context.Context, c *Custodian) error { _, err := c.AcceptAnchorSet(ctx, late, nil); return err },
			func(ctx context.Context, c *Custodian) error { return c.AcceptRootLink(ctx, link, nil) })
		if first != nil || second != nil {
			t.Fatalf("AcceptAnchorSet = %v, AcceptRootLink = %v", first, second)
		}
		var setIndex, chainIndex uint64
		_ = r.store.View(func(v controlstore.View) {
			a, _ := v.AnchorSet()
			rec, _ := v.Record(bucketTrust, keyRootChain)
			setIndex, chainIndex = a.Index, rec.ModifyIndex
		})
		if setIndex > chainIndex {
			t.Errorf("the previous root's anchor set committed at %d, after the link that superseded it at %d", setIndex, chainIndex)
		}
	})
	t.Run("a canceled wait", func(t *testing.T) {
		r, k1, k2 := setup(t)
		unlock, err := r.c.lock(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, setErr := r.c.AcceptAnchorSet(ctx, set(t, r.root, 300, 100, k1), nil)
		_, _, keyErr := r.c.CreateOnlineKey(ctx, nil)
		for name, err := range map[string]error{
			"AcceptAnchorSet": setErr, "CreateOnlineKey": keyErr, "AcceptRootLink": r.c.AcceptRootLink(ctx, signed.Envelope{}, nil),
			"Activate": r.c.Activate(ctx, k2.KeyID, nil), "Retire": r.c.Retire(ctx, k2.KeyID, nil),
		} {
			if !errors.Is(err, context.Canceled) {
				t.Errorf("%s = %v, want the context's error", name, err)
			}
		}
	})
}

// rootLink returns a root link from signer to next, version v seconds
// after 2027-01-01.
func rootLink(t *testing.T, signer, next *ecdsa.PrivateKey, v int64) signed.Envelope {
	t.Helper()
	id, err := signed.KeyID(&signer.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	der, err := signed.PublicKeyDER(&next.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	env, err := signed.Sign(t.Context(), signed.KeySigner{Key: signer}, signed.RootLink{Version: at(v), PreviousKeyID: id, RootKey: der})
	if err != nil {
		t.Fatal(err)
	}
	return env
}

// TestOversizedAnchorSetIsRefused: an anchor set too large for one Control
// Store entry is RZ-CP-024, refused content, and changes nothing.
func TestOversizedAnchorSetIsRefused(t *testing.T) {
	r := newRig(t, Options{})
	k1, err := r.c.Rotate(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	// A PEM text may hold a comment before its block, so this policy is a
	// valid one of 900 KiB.
	der, err := signed.PublicKeyDER(&r.root.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	key := strings.Repeat("x", 900<<10) + "\n" + string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	policy, err := json.Marshal(map[string][]string{"keys": {key}})
	if err != nil {
		t.Fatal(err)
	}
	env, err := signed.Sign(t.Context(), signed.KeySigner{Key: r.root}, signed.AnchorSet{
		Version: at(100), StoreEpoch: at(100), OnlineKeys: []signed.OnlineKey{k1}, ServerCAFingerprint: fingerprint(), PluginTrustPolicy: policy,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.c.AcceptAnchorSet(t.Context(), env, nil); code(err) != CodeTrustRefused || !errors.Is(err, controlstore.ErrEntryTooLarge) {
		t.Errorf("AcceptAnchorSet of an oversized set = %v, want %s", err, CodeTrustRefused)
	}
	if tr := r.trust(t); tr.AnchorSet != nil {
		t.Error("the oversized set was accepted")
	}
}
