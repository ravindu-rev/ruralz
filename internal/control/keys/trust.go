// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package keys

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// KeyState is what a held online key is to the accepted anchor set and
// the next one (docs/architecture/04-control-plane-and-gitops.md "Revision
// signing and verification").
type KeyState string

// Key states.
const (
	// KeyActive is the key that signs: held, active and listed in the
	// accepted anchor set. Without one nothing signs.
	KeyActive KeyState = "active"
	// KeyPending is the newest key the accepted anchor set lists, newer
	// than the active one: the rotation switches to it once the connected
	// Nodes acknowledged that set.
	KeyPending KeyState = "pending"
	// KeyNew is the newest key created since the accepted anchor set,
	// which the next anchor set is to add.
	KeyNew KeyState = "new"
	// KeyRetiring is any other held key. It signs nothing more, or never
	// did: the active key is newer, or a newer key was created or an
	// anchor set accepted without it before any listed it.
	KeyRetiring KeyState = "retiring"
)

// HeldKey is an online key the Control Store holds, or records for the
// external signer that holds it.
type HeldKey struct {
	signed.OnlineKey
	// Created is when Ruralz Control created or recorded the key.
	Created time.Time
	// External reports a key an external signer holds.
	External bool
	State    KeyState
}

// Trust is a deployment's trust at one index of the Control Store.
type Trust struct {
	// Chain is the trust root's chain, without roots before one is
	// pinned, and Links the root links that extended it, oldest first.
	Chain signed.RootChain
	Links []signed.Envelope
	// ServerCAFingerprint is the 8091 server CA's fingerprint, empty
	// before the CA exists.
	ServerCAFingerprint string
	// StoreEpoch is the current storeEpoch, AnchorSet the accepted anchor
	// set and SignedAnchorSet its Signed form; nil before the first.
	StoreEpoch      *signed.Time
	AnchorSet       *signed.AnchorSet
	SignedAnchorSet *signed.Envelope
	// Keys are the held online keys, oldest first.
	Keys []HeldKey
}

// Trust returns the deployment's trust, read at one index.
func (c *Custodian) Trust() (Trust, error) {
	st, err := c.read()
	if err != nil {
		return Trust{}, err
	}
	t := Trust{Chain: st.chain.Chain, Links: st.chain.Links, Keys: st.keys()}
	if c.o.ServerCA != nil {
		t.ServerCAFingerprint, _ = c.o.ServerCA()
	}
	if st.set != nil {
		epoch := signed.TimeOf(st.epoch)
		t.StoreEpoch, t.AnchorSet, t.SignedAnchorSet = &epoch, st.set, &st.signedSet
	}
	return t, nil
}

// KeyID returns the ID of the key in a state other than KeyRetiring,
// which at most one key is in, or "".
func (t Trust) KeyID(state KeyState) string {
	for _, k := range t.Keys {
		if k.State == state {
			return k.KeyID
		}
	}
	return ""
}

// NextAnchorSet returns the anchor set the offline root signs next, in
// the form ruralz trust sign reads, and false while there is no key to
// list or no server CA to name. It lists the held keys the accepted
// anchor set lists and the new one, so it never lists again a key that
// set left out, which may be compromised; carries the current storeEpoch,
// or none before the first set, which then opens one; and keeps
// compromisedSince, which a Node offline since an emergency removal has
// yet to learn. pluginTrustPolicy is process configuration's, empty for
// none: it reaches Nodes only this way.
func (t Trust) NextAnchorSet(pluginTrustPolicy json.RawMessage) (signed.UnsignedAnchorSet, bool) {
	next := signed.UnsignedAnchorSet{StoreEpoch: t.StoreEpoch, ServerCAFingerprint: t.ServerCAFingerprint, PluginTrustPolicy: pluginTrustPolicy}
	if t.AnchorSet != nil {
		next.CompromisedSince = t.AnchorSet.CompromisedSince
	}
	for _, k := range t.Keys {
		if k.State == KeyNew || (t.AnchorSet != nil && lists(*t.AnchorSet, k.KeyID)) {
			next.OnlineKeys = append(next.OnlineKeys, k.OnlineKey)
		}
	}
	return next, len(next.OnlineKeys) > 0 && next.ServerCAFingerprint != ""
}

// maxUnlisted bounds the created keys no anchor set has listed (target),
// so requests alone never grow the Control Store without end.
const maxUnlisted = 8

// ErrUnlistedKeys reports a key refused because maxUnlisted created keys
// already wait for an anchor set to list one of them.
var ErrUnlistedKeys = errors.New("keys: too many online keys wait for an anchor set")

// CreateOnlineKey creates the next online key for the anchor set the
// offline root signs next, and returns it with whether this call created
// it: a new key the Control Store holds or, with an external signer, the
// key the signer names, which the operator created there. An external
// key already held changes nothing, whatever its state. The active key
// does not change. entry returns the creation's audit entry, committed
// with it; nil adds none.
func (c *Custodian) CreateOnlineKey(ctx context.Context, entry func(signed.OnlineKey) ([]byte, error)) (HeldKey, bool, error) {
	unlock, err := c.lock(ctx)
	if err != nil {
		return HeldKey{}, false, err
	}
	defer unlock()
	st, err := c.read()
	if err != nil {
		return HeldKey{}, false, err
	}
	var rec onlineRecord
	var priv *ecdsa.PrivateKey
	if c.o.External != nil {
		key, err := signed.NewOnlineKey(c.o.External.Public())
		if err != nil {
			return HeldKey{}, false, errcode.Wrap(CodeKeyUnavailable, fmt.Errorf("the external signer's key: %w", err))
		}
		for _, held := range st.keys() {
			if held.KeyID == key.KeyID {
				return held, false, nil
			}
		}
		rec = onlineRecord{KeyID: key.KeyID, PublicKey: key.PublicKey, External: true, Created: c.o.Clock.Now().UTC()}
	} else {
		if len(st.unlisted()) >= maxUnlisted {
			return HeldKey{}, false, fmt.Errorf("%w: %d do; upload one that lists the newest", ErrUnlistedKeys, maxUnlisted)
		}
		if rec, priv, err = newOnlineKey(c.o.KEK, c.o.Clock.Now()); err != nil {
			return HeldKey{}, false, err
		}
	}
	var audit []byte
	if entry != nil {
		if audit, err = entry(rec.public()); err != nil {
			return HeldKey{}, false, err
		}
	}
	p, err := put(bucketKeys, prefixOnline+rec.KeyID, rec, controlstore.Cond{Absent: true})
	if err != nil {
		return HeldKey{}, false, err
	}
	if err := c.propose(ctx, audit, p); err != nil {
		return HeldKey{}, false, fmt.Errorf("keys: record online key %s: %w", rec.KeyID, err)
	}
	if priv != nil {
		c.mu.Lock()
		c.cache[rec.KeyID] = priv
		c.mu.Unlock()
	}
	c.log.InfoContext(ctx, "online key created", slog.String(catalog.KeyKeyID, rec.KeyID), slog.Bool(catalog.KeyExternal, rec.External))
	return HeldKey{OnlineKey: rec.public(), Created: rec.Created, External: rec.External, State: KeyNew}, true, nil
}

// newOnlineKey generates an online key and its record, the private key
// wrapped under kek.
func newOnlineKey(kek *KEK, now time.Time) (onlineRecord, *ecdsa.PrivateKey, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return onlineRecord{}, nil, fmt.Errorf("keys: generate the online key: %w", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return onlineRecord{}, nil, fmt.Errorf("keys: encode the online key: %w", err)
	}
	key, err := signed.NewOnlineKey(&priv.PublicKey)
	if err != nil {
		return onlineRecord{}, nil, err
	}
	wrapped, err := kek.seal(purposeOnline, key.KeyID, der)
	if err != nil {
		return onlineRecord{}, nil, err
	}
	return onlineRecord{KeyID: key.KeyID, PublicKey: key.PublicKey, Wrapped: wrapped, KEK: kek.ID(), Created: now.UTC()}, priv, nil
}

// public returns the key's public half, as an anchor set lists it.
func (r onlineRecord) public() signed.OnlineKey {
	return signed.OnlineKey{KeyID: r.KeyID, PublicKey: r.PublicKey}
}

// sorted returns the held online keys, oldest first.
func (st state) sorted() []onlineRecord {
	return slices.SortedFunc(maps.Values(st.online), func(a, b onlineRecord) int {
		if older(a, b) {
			return -1
		}
		return 1
	})
}

// pending returns the ID of the key a rotation switches to, or "".
func (st state) pending() string {
	if st.set == nil {
		return ""
	}
	next, ok := st.online[newestHeld(*st.set, st.online)]
	if !ok || next.KeyID == st.active {
		return ""
	}
	if active, held := st.online[st.active]; held && !older(active, next) {
		return ""
	}
	return next.KeyID
}

// unlisted returns the keys created since the accepted anchor set that it
// does not list, oldest first: no anchor set ever listed them.
func (st state) unlisted() []onlineRecord {
	var out []onlineRecord
	for _, r := range st.sorted() {
		if r.index > st.setIndex && (st.set == nil || !lists(*st.set, r.KeyID)) {
			out = append(out, r)
		}
	}
	return out
}

// keys returns the held keys with their states, oldest first.
func (st state) keys() []HeldKey {
	var fresh string
	if u := st.unlisted(); len(u) > 0 {
		fresh = u[len(u)-1].KeyID
	}
	pending := st.pending()
	out := make([]HeldKey, 0, len(st.online))
	for _, r := range st.sorted() {
		k := HeldKey{OnlineKey: r.public(), Created: r.Created, External: r.External, State: KeyRetiring}
		switch {
		case r.KeyID == st.active && st.set != nil && lists(*st.set, r.KeyID):
			k.State = KeyActive
		case r.KeyID == pending:
			k.State = KeyPending
		case r.KeyID == fresh:
			k.State = KeyNew
		}
		out = append(out, k)
	}
	return out
}
