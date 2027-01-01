// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package keys is the key custody of Ruralz Control
// (docs/architecture/04-control-plane-and-gitops.md "Revision signing and
// verification"): the key-encryption key that wraps the online key and
// the CA keys in the Control Store, the online key the leader signs with,
// held there or by an external signer, and the offline trust root's
// chain, against which every anchor set verifies before the leader
// proposes it.
//
// The online key the leader signs with is the active key: the newest held
// key an accepted anchor set lists. An anchor set that drops the active
// key, an emergency removal, makes the newest held key it lists active at
// once; switching to a new key that an anchor set adds beside the active
// one waits for the Nodes' acknowledgments, which the Control Stream
// carries: the leader reads Pending, calls Activate once every connected
// Node acknowledged the set, signs again what the old key signed, and
// calls Retire once nothing names the old key.
//
// Every method that changes the Control Store takes the change's audit
// entry, committed in the same entry, as every state change is
// audited before the write returns
// (docs/architecture/08-security-and-identity.md "Audit log"); nil adds
// none.
package keys

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Error codes the custodian returns.
const (
	// CodeKeyUnavailable is RZ-CP-014: no usable online key.
	CodeKeyUnavailable = "RZ-CP-014"
	// CodeTrustRefused is RZ-CP-024: an anchor set or root link refused.
	CodeTrustRefused = "RZ-CP-024"
)

// Records of the Control Store the custodian keeps.
const (
	bucketKeys    = "keys"
	bucketTrust   = "trust"
	keyRootChain  = "root-chain"
	keyActive     = "online-active"
	prefixOnline  = "online/"
	prefixSealed  = "sealed/"
	purposeOnline = "online"
)

// Store is what the custodian needs of the Control Store.
type Store interface {
	Propose(ctx context.Context, p controlstore.Proposal) (controlstore.Result, error)
	View(fn func(controlstore.View)) error
}

// Options configure a Custodian.
type Options struct {
	// Store is the Control Store.
	Store Store
	// KEK wraps keys (keyEncryptionKeyFile). PreviousKEK, when set
	// (previousKeyEncryptionKeyFile), is the key it replaces: records it
	// wrapped still open, and Rewrap moves them to KEK.
	KEK, PreviousKEK *KEK
	// External holds the online key when signer.driver names an external
	// signer; nil keeps it in the Control Store.
	External signed.Signer
	// ServerCA returns the SHA-256 fingerprint of the 8091 server CA, and
	// false before one exists; an anchor set naming another is refused.
	ServerCA func() (string, bool)
	// Clock times new keys; nil is clock.Real().
	Clock clock.Clock
	// Logger receives custody events; nil discards.
	Logger *slog.Logger
}

// Custodian keeps the keys of one replica's Control Store.
type Custodian struct {
	o   Options
	log *slog.Logger

	// turn holds one token while a trust change reads what it checks and
	// commits; see lock.
	turn chan struct{}

	mu    sync.Mutex
	cache map[string]*ecdsa.PrivateKey
}

// New returns a Custodian.
func New(o Options) (*Custodian, error) {
	if o.Store == nil || o.KEK == nil {
		return nil, errors.New("keys: a Store and a key-encryption key are required")
	}
	if o.Clock == nil {
		o.Clock = clock.Real()
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	return &Custodian{
		o: o, log: o.Logger.With(slog.String(catalog.KeyComponent, "keys")), turn: make(chan struct{}, 1), cache: map[string]*ecdsa.PrivateKey{},
	}, nil
}

// lock takes the custodian's turn to change the trust, or fails with ctx.
// Such a change checks more than the records it writes, whose
// preconditions alone would miss a change to the rest: an anchor set is
// verified against the chain a root link moves, and a key is activated or
// dropped by what the accepted anchor set lists. Only the leader commits,
// so one replica's turn orders them all.
func (c *Custodian) lock(ctx context.Context) (unlock func(), err error) {
	select {
	case c.turn <- struct{}{}:
		return func() { <-c.turn }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// onlineRecord is one online key: its public half and, for a key the
// Control Store holds, its PKCS #8 private key wrapped under the KEK that
// KEK names.
type onlineRecord struct {
	KeyID     string    `json:"keyId"`
	PublicKey []byte    `json:"publicKey"`
	External  bool      `json:"external,omitempty"`
	Wrapped   []byte    `json:"wrapped,omitempty"`
	KEK       string    `json:"kek,omitempty"`
	Created   time.Time `json:"created"`
	// index is the record's create index in the Control Store. It orders
	// the keys: replicas' clocks may disagree on Created, so a new
	// leader's key could carry an earlier time than the key it replaces.
	index uint64
}

// activeRecord names the active online key.
type activeRecord struct {
	KeyID string `json:"keyId"`
}

// sealedRecord is a private key of another purpose, such as a CA's,
// wrapped under the KEK that KEK names.
type sealedRecord struct {
	Purpose string `json:"purpose"`
	ID      string `json:"id"`
	Wrapped []byte `json:"wrapped"`
	KEK     string `json:"kek"`
}

// chainRecord is the trust root's chain and the root links that extended
// it, which Nodes receive.
type chainRecord struct {
	Chain signed.RootChain  `json:"chain"`
	Links []signed.Envelope `json:"links,omitempty"`
}

// state is what one view tells the custodian.
type state struct {
	chain       chainRecord
	chainIndex  uint64
	hasChain    bool
	active      string
	activeIndex uint64
	online      map[string]onlineRecord
	// set is the accepted anchor set, signedSet its Signed form, accepted
	// its version and setIndex the index it was accepted at.
	set       *signed.AnchorSet
	signedSet signed.Envelope
	accepted  uint64
	setIndex  uint64
	epoch     uint64
}

// read takes the custodian's state from one view.
func (c *Custodian) read() (state, error) {
	st := state{online: map[string]onlineRecord{}}
	var decodeErr error
	err := c.o.Store.View(func(v controlstore.View) {
		if r, ok := v.Record(bucketTrust, keyRootChain); ok {
			st.hasChain, st.chainIndex = true, r.ModifyIndex
			if err := json.Unmarshal(r.Value, &st.chain); err != nil {
				decodeErr = fmt.Errorf("keys: the root chain record: %w", err)
			}
		}
		if r, ok := v.Record(bucketKeys, keyActive); ok {
			var a activeRecord
			if err := json.Unmarshal(r.Value, &a); err != nil {
				decodeErr = fmt.Errorf("keys: the active key record: %w", err)
			}
			st.active, st.activeIndex = a.KeyID, r.ModifyIndex
		}
		v.Records(bucketKeys, prefixOnline, func(r controlstore.Record) bool {
			var o onlineRecord
			if err := json.Unmarshal(r.Value, &o); err != nil {
				decodeErr = fmt.Errorf("keys: online key record %s: %w", r.Key, err)
				return false
			}
			o.index = r.CreateIndex
			st.online[o.KeyID] = o
			return true
		})
		if a, ok := v.AnchorSet(); ok {
			set, env, err := acceptedSet(a)
			if err != nil {
				decodeErr = err
			}
			st.set, st.signedSet, st.accepted, st.setIndex = &set, env, a.Version, a.Index
		}
		st.epoch = v.Epoch()
	})
	if err != nil {
		return state{}, err
	}
	return st, decodeErr
}

// acceptedSet decodes an accepted anchor set, verified before the leader
// proposed it.
func acceptedSet(a controlstore.AnchorSet) (signed.AnchorSet, signed.Envelope, error) {
	env, err := signed.ParseEnvelope(a.Signed)
	if err != nil {
		return signed.AnchorSet{}, signed.Envelope{}, fmt.Errorf("keys: the accepted anchor set: %w", err)
	}
	var set signed.AnchorSet
	if err := json.Unmarshal(env.Payload, &set); err != nil {
		return signed.AnchorSet{}, signed.Envelope{}, fmt.Errorf("keys: the accepted anchor set: %w", err)
	}
	return set, env, nil
}

// propose commits ops with the audit entry, when there is one, in the
// same entry.
func (c *Custodian) propose(ctx context.Context, audit []byte, ops ...controlstore.Op) error {
	if len(audit) > 0 {
		ops = append(ops, controlstore.AppendAudit{Entries: [][]byte{audit}})
	}
	_, err := c.o.Store.Propose(ctx, controlstore.Proposal{Ops: ops})
	return err
}

// put returns the Put of a JSON record.
func put(bucket, key string, v any, cond controlstore.Cond) (controlstore.Put, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return controlstore.Put{}, fmt.Errorf("keys: encode %s/%s: %w", bucket, key, err)
	}
	return controlstore.Put{Bucket: bucket, Key: key, Value: b, Cond: cond}, nil
}

// PinRoot stores the trust root Ruralz Control was pinned to, read from
// trust.rootKeyFile on the first serve of an empty Control Store. A
// Control Store that already holds a chain keeps it.
func (c *Custodian) PinRoot(ctx context.Context, root *ecdsa.PublicKey, audit []byte) error {
	chain, err := signed.NewRootChain(root)
	if err != nil {
		return fmt.Errorf("trust.rootKeyFile: %w", err)
	}
	st, err := c.read()
	if err != nil {
		return err
	}
	if st.hasChain {
		return nil
	}
	p, err := put(bucketTrust, keyRootChain, chainRecord{Chain: chain}, controlstore.Cond{Absent: true})
	if err != nil {
		return err
	}
	if err := c.propose(ctx, audit, p); err != nil {
		return fmt.Errorf("keys: pin the trust root: %w", err)
	}
	c.log.InfoContext(ctx, "trust root pinned", slog.String(catalog.KeyKeyID, chain.Roots[0].KeyID))
	return nil
}

// RootChain returns the trust root's chain and the links that extended
// it, and false before a root is pinned.
func (c *Custodian) RootChain() (signed.RootChain, []signed.Envelope, bool, error) {
	st, err := c.read()
	if err != nil {
		return signed.RootChain{}, nil, false, err
	}
	return st.chain.Chain, st.chain.Links, st.hasChain, nil
}

// AcceptedAnchorSet returns the accepted anchor set's content, and false
// before one is accepted. Its Plugin trust policy is the one Nodes verify
// under (docs/architecture/04-control-plane-and-gitops.md "Revision signing
// and verification").
func (c *Custodian) AcceptedAnchorSet() (signed.AnchorSet, bool, error) {
	st, err := c.read()
	if err != nil || st.set == nil {
		return signed.AnchorSet{}, false, err
	}
	return *st.set, true, nil
}

// AcceptRootLink verifies a root link against the chain and stores the
// chain it extends; a refused link is RZ-CP-024.
func (c *Custodian) AcceptRootLink(ctx context.Context, link signed.Envelope, audit []byte) error {
	unlock, err := c.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	st, err := c.read()
	if err != nil {
		return err
	}
	if !st.hasChain {
		return errcode.Errorf(CodeTrustRefused, "no trust root is pinned: trust.rootKeyFile names its public key")
	}
	next, l, err := st.chain.Chain.Extend(link)
	if err != nil {
		return errcode.Wrap(CodeTrustRefused, fmt.Errorf("root link: %w", err))
	}
	rec := chainRecord{Chain: next, Links: append(append([]signed.Envelope(nil), st.chain.Links...), link)}
	p, err := put(bucketTrust, keyRootChain, rec, controlstore.Cond{Index: st.chainIndex})
	if err != nil {
		return err
	}
	if err := c.propose(ctx, audit, p); err != nil {
		if refusedEntry(err) {
			return errcode.Wrap(CodeTrustRefused, fmt.Errorf("root link: %w", err))
		}
		return err
	}
	newest := next.Roots[len(next.Roots)-1]
	c.log.InfoContext(ctx, "root link accepted", slog.String(catalog.KeyPreviousKeyID, l.PreviousKeyID), slog.String(catalog.KeyKeyID, newest.KeyID))
	return nil
}

// AcceptAnchorSet verifies an anchor set against the newest root, checks
// its order against the accepted set, its server CA fingerprint and its
// Plugin trust policy's form, and proposes it; a refused set is RZ-CP-024.
// When it does not list the
// active key, the newest held key it lists becomes active in the same
// entry: an emergency removal takes effect at once.
func (c *Custodian) AcceptAnchorSet(ctx context.Context, env signed.Envelope, audit []byte) (signed.AnchorSet, error) {
	unlock, err := c.lock(ctx)
	if err != nil {
		return signed.AnchorSet{}, err
	}
	defer unlock()
	st, err := c.read()
	if err != nil {
		return signed.AnchorSet{}, err
	}
	if !st.hasChain {
		return signed.AnchorSet{}, errcode.Errorf(CodeTrustRefused, "no trust root is pinned: trust.rootKeyFile names its public key")
	}
	set, err := st.chain.Chain.OpenAnchorSet(env)
	if err != nil {
		return signed.AnchorSet{}, errcode.Wrap(CodeTrustRefused, fmt.Errorf("anchor set: %w", err))
	}
	// A Node that cannot use the set's Plugin trust policy trusts no
	// Plugin, so a set with such a policy never reaches one.
	if _, err := signing.ParsePluginTrustPolicy(set.PluginTrustPolicy); err != nil {
		return signed.AnchorSet{}, errcode.Wrap(CodeTrustRefused, fmt.Errorf("anchor set: %w", err))
	}
	if c.o.ServerCA != nil {
		if fp, ok := c.o.ServerCA(); ok && fp != set.ServerCAFingerprint {
			return signed.AnchorSet{}, errcode.Errorf(CodeTrustRefused, "anchor set: it names server CA %s, not this deployment's %s", set.ServerCAFingerprint, fp)
		}
	}
	if err := signed.CheckOrder(set, st.accepted, st.epoch); err != nil {
		return signed.AnchorSet{}, errcode.Wrap(CodeTrustRefused, fmt.Errorf("anchor set: %w", err))
	}
	version, _ := set.Version.Nanos()
	epoch, _ := set.StoreEpoch.Nanos()
	raw, err := json.Marshal(env)
	if err != nil {
		return signed.AnchorSet{}, fmt.Errorf("keys: encode the anchor set: %w", err)
	}
	ops := []controlstore.Op{controlstore.AcceptAnchorSet{AnchorSet: controlstore.AnchorSet{Version: version, Epoch: epoch, Signed: raw}}}
	if !lists(set, st.active) {
		if next := newestHeld(set, st.online); next != "" {
			p, err := put(bucketKeys, keyActive, activeRecord{KeyID: next}, unchanged(st.activeIndex))
			if err != nil {
				return signed.AnchorSet{}, err
			}
			ops = append(ops, p)
		}
	}
	if err := c.propose(ctx, audit, ops...); err != nil {
		if refusedEntry(err) {
			return signed.AnchorSet{}, errcode.Wrap(CodeTrustRefused, fmt.Errorf("anchor set: %w", err))
		}
		return signed.AnchorSet{}, err
	}
	c.log.InfoContext(ctx, "anchor set accepted", slog.String(catalog.KeyAnchorSetVersion, set.Version.UTC().Format(time.RFC3339Nano)), slog.Bool(catalog.KeyOpensEpoch, set.OpensEpoch()))
	return set, nil
}

// refusedEntry reports whether the Control Store refused an entry for
// what it holds: a precondition or an order it breaks, or an object too
// large for one entry.
func refusedEntry(err error) bool {
	return errors.Is(err, controlstore.ErrRejected) || errors.Is(err, controlstore.ErrEntryTooLarge)
}

// newestHeld returns the ID of the newest key both set and the Control
// Store hold, or "".
func newestHeld(set signed.AnchorSet, online map[string]onlineRecord) string {
	var best onlineRecord
	for _, k := range set.OnlineKeys {
		if r, ok := online[k.KeyID]; ok && (best.KeyID == "" || older(best, r)) {
			best = r
		}
	}
	return best.KeyID
}

// Rotate is CreateOnlineKey with a fixed audit entry: it creates the next
// online key and returns its public half.
func (c *Custodian) Rotate(ctx context.Context, audit []byte) (signed.OnlineKey, error) {
	key, _, err := c.CreateOnlineKey(ctx, func(signed.OnlineKey) ([]byte, error) { return audit, nil })
	return key.OnlineKey, err
}

// EnsureOnlineKey creates the first online key when the Control Store
// holds none, so the first anchor set can list it.
func (c *Custodian) EnsureOnlineKey(ctx context.Context, audit []byte) (signed.OnlineKey, error) {
	st, err := c.read()
	if err != nil {
		return signed.OnlineKey{}, err
	}
	if recs := st.sorted(); len(recs) > 0 {
		if newest := recs[len(recs)-1]; c.o.External == nil || newest.External {
			return newest.public(), nil
		}
	}
	return c.Rotate(ctx, audit)
}

// OnlineKeys returns the online keys the Control Store holds, oldest
// first, and the active key's ID, empty before an anchor set lists one.
func (c *Custodian) OnlineKeys() ([]signed.OnlineKey, string, error) {
	st, err := c.read()
	if err != nil {
		return nil, "", err
	}
	recs := st.sorted()
	out := make([]signed.OnlineKey, len(recs))
	for i, r := range recs {
		out[i] = r.public()
	}
	return out, st.active, nil
}

// Pending returns the online key a rotation switches to: the newest held
// key the accepted anchor set lists, when it is newer than the active key;
// empty when no rotation waits. The leader activates it once every
// connected Node acknowledged the accepted anchor set.
func (c *Custodian) Pending() (string, error) {
	st, err := c.read()
	if err != nil {
		return "", err
	}
	return st.pending(), nil
}

// Activate makes a held key the accepted anchor set lists the active one,
// which signs from then on; activating the active key changes nothing.
func (c *Custodian) Activate(ctx context.Context, keyID string, audit []byte) error {
	unlock, err := c.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	st, err := c.read()
	if err != nil {
		return err
	}
	if st.active == keyID {
		return nil
	}
	if _, held := st.online[keyID]; !held || st.set == nil || !lists(*st.set, keyID) {
		return errcode.Errorf(CodeKeyUnavailable, "online key %s is not both held and listed in the accepted anchor set", keyID)
	}
	p, err := put(bucketKeys, keyActive, activeRecord{KeyID: keyID}, unchanged(st.activeIndex))
	if err != nil {
		return err
	}
	if err := c.propose(ctx, audit, p); err != nil {
		return fmt.Errorf("keys: activate online key %s: %w", keyID, err)
	}
	c.log.InfoContext(ctx, "online key activated", slog.String(catalog.KeyKeyID, keyID), slog.String(catalog.KeyPreviousKeyID, st.active))
	return nil
}

// Retired returns the held online keys older than the active one, oldest
// first, which a rotation left behind. The leader deletes each once no
// Node reports a Revision it signed and no committed signature names it.
func (c *Custodian) Retired() ([]string, error) {
	st, err := c.read()
	if err != nil {
		return nil, err
	}
	active, held := st.online[st.active]
	if !held {
		return nil, nil
	}
	var out []string
	for _, r := range st.sorted() {
		if older(r, active) {
			out = append(out, r.KeyID)
		}
	}
	return out, nil
}

// Retire deletes the record of an online key that is not the active one,
// after which no replica can sign with it again; retiring a key the
// Control Store no longer holds changes nothing. The accepted anchor set
// goes on listing the key until the offline root signs one that drops it.
func (c *Custodian) Retire(ctx context.Context, keyID string, audit []byte) error {
	unlock, err := c.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	st, err := c.read()
	if err != nil {
		return err
	}
	if st.active == keyID {
		return errcode.Errorf(CodeKeyUnavailable, "online key %s is the active one", keyID)
	}
	if _, held := st.online[keyID]; !held {
		return nil
	}
	// Putting the active record back unchanged, under its modify index,
	// refuses the deletion when the active key moved meanwhile.
	keep, err := put(bucketKeys, keyActive, activeRecord{KeyID: st.active}, unchanged(st.activeIndex))
	if err != nil {
		return err
	}
	if err := c.propose(ctx, audit, keep, controlstore.Delete{Bucket: bucketKeys, Key: prefixOnline + keyID}); err != nil {
		return fmt.Errorf("keys: retire online key %s: %w", keyID, err)
	}
	c.mu.Lock()
	delete(c.cache, keyID)
	c.mu.Unlock()
	c.log.InfoContext(ctx, "online key retired", slog.String(catalog.KeyKeyID, keyID))
	return nil
}

// lists reports whether an anchor set lists a key.
func lists(set signed.AnchorSet, keyID string) bool {
	return slices.ContainsFunc(set.OnlineKeys, func(k signed.OnlineKey) bool { return k.KeyID == keyID })
}

// unchanged is the precondition that a record is still at the modify index
// it was read at, zero for none.
func unchanged(index uint64) controlstore.Cond {
	if index == 0 {
		return controlstore.Cond{Absent: true}
	}
	return controlstore.Cond{Index: index}
}

// older reports whether the Control Store recorded a before b; the key
// IDs order two keys of one entry, so the order is total.
func older(a, b onlineRecord) bool {
	if a.index != b.index {
		return a.index < b.index
	}
	return a.KeyID < b.KeyID
}

// Signer returns the active online key's signer: RZ-CP-014 when no
// accepted anchor set lists a key the Control Store holds, when the
// active key left the accepted set, or when the external signer no longer
// names the active key.
func (c *Custodian) Signer() (signed.Signer, error) {
	st, err := c.read()
	if err != nil {
		return nil, err
	}
	if st.active == "" || st.set == nil {
		return nil, errcode.Errorf(CodeKeyUnavailable, "no accepted anchor set lists an online key Ruralz Control holds")
	}
	keys, err := st.set.Keys()
	if err != nil {
		return nil, errcode.Wrap(CodeKeyUnavailable, err)
	}
	if _, ok := keys[st.active]; !ok {
		return nil, errcode.Errorf(CodeKeyUnavailable, "the active online key %s is not in the accepted anchor set", st.active)
	}
	rec, ok := st.online[st.active]
	if !ok {
		return nil, errcode.Errorf(CodeKeyUnavailable, "the active online key %s has no record", st.active)
	}
	if rec.External {
		if c.o.External == nil {
			return nil, errcode.Errorf(CodeKeyUnavailable, "the active online key %s is held by an external signer, and signer.driver is local", st.active)
		}
		id, err := signed.KeyID(c.o.External.Public())
		if err != nil || id != st.active {
			return nil, errcode.Errorf(CodeKeyUnavailable, "the external signer holds key %s, not the active key %s", id, st.active)
		}
		return c.o.External, nil
	}
	priv, err := c.privateOnline(rec)
	if err != nil {
		return nil, err
	}
	return signed.KeySigner{Key: priv}, nil
}

// privateOnline unwraps a held online key, cached once opened.
func (c *Custodian) privateOnline(rec onlineRecord) (*ecdsa.PrivateKey, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if k, ok := c.cache[rec.KeyID]; ok {
		return k, nil
	}
	der, err := c.open(purposeOnline, rec.KeyID, rec.KEK, rec.Wrapped)
	if err != nil {
		return nil, errcode.Wrap(CodeKeyUnavailable, fmt.Errorf("online key %s: %w", rec.KeyID, err))
	}
	priv, err := parseP256(der)
	if err != nil {
		return nil, errcode.Wrap(CodeKeyUnavailable, fmt.Errorf("online key %s: %w", rec.KeyID, err))
	}
	if id, err := signed.KeyID(&priv.PublicKey); err != nil || id != rec.KeyID {
		return nil, errcode.Errorf(CodeKeyUnavailable, "online key %s: the wrapped key is another key", rec.KeyID)
	}
	c.cache[rec.KeyID] = priv
	return priv, nil
}

// open unwraps a record with the KEK its kek field names.
func (c *Custodian) open(purpose, id, kek string, wrapped []byte) ([]byte, error) {
	switch {
	case kek == c.o.KEK.ID():
		return c.o.KEK.open(purpose, id, wrapped)
	case c.o.PreviousKEK != nil && kek == c.o.PreviousKEK.ID():
		return c.o.PreviousKEK.open(purpose, id, wrapped)
	default:
		return nil, fmt.Errorf("it is wrapped under key-encryption key %s, which neither keyEncryptionKeyFile nor previousKeyEncryptionKeyFile holds", kek)
	}
}

// CheckKEK returns an error that names a key of v that was wrapped under
// neither kek nor previous, which may be nil, or nil when there is none: a
// replica needs every key of its deployment to lead it. It opens no key.
func CheckKEK(v controlstore.View, kek, previous *KEK) error {
	var found error
	v.Records(bucketKeys, "", func(r controlstore.Record) bool {
		var rec struct {
			KEK string `json:"kek"`
		}
		if !strings.HasPrefix(r.Key, prefixOnline) && !strings.HasPrefix(r.Key, prefixSealed) {
			return true
		}
		if err := json.Unmarshal(r.Value, &rec); err != nil {
			found = fmt.Errorf("keys: %s: %w", r.Key, err)
			return false
		}
		// The key of an external signer is not in the Control Store.
		if rec.KEK != "" && rec.KEK != kek.ID() && (previous == nil || rec.KEK != previous.ID()) {
			found = fmt.Errorf("the key %s is wrapped under key-encryption key %s, which neither keyEncryptionKeyFile nor previousKeyEncryptionKeyFile holds", r.Key, rec.KEK)
		}
		return found == nil
	})
	return found
}

// parseP256 parses a PKCS #8 ECDSA P-256 private key.
func parseP256(der []byte) (*ecdsa.PrivateKey, error) {
	k, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, err
	}
	priv, ok := k.(*ecdsa.PrivateKey)
	if !ok || priv.Curve != elliptic.P256() {
		return nil, signed.ErrKey
	}
	return priv, nil
}

// SealKey stores a private key of another purpose, such as a CA's,
// wrapped under the KEK; an existing key of the same purpose and ID
// stays.
func (c *Custodian) SealKey(ctx context.Context, purpose, id string, priv *ecdsa.PrivateKey, audit []byte) error {
	p, err := c.SealOp(purpose, id, priv)
	if err != nil {
		return err
	}
	if err := c.propose(ctx, audit, p); err != nil {
		if errors.Is(err, controlstore.ErrRejected) {
			return nil
		}
		return fmt.Errorf("keys: seal %s key %s: %w", purpose, id, err)
	}
	return nil
}

// SealOp returns the op storing a sealed key, for a caller that commits
// it with other records in one entry, such as a CA's certificate; it
// fails the entry when a key of the same purpose and ID exists.
func (c *Custodian) SealOp(purpose, id string, priv *ecdsa.PrivateKey) (controlstore.Put, error) {
	if purpose == "" || purpose == purposeOnline || strings.Contains(purpose, "/") || id == "" {
		return controlstore.Put{}, fmt.Errorf("keys: purpose %q and ID %q", purpose, id)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return controlstore.Put{}, fmt.Errorf("keys: encode %s key: %w", purpose, err)
	}
	wrapped, err := c.o.KEK.seal(purpose, id, der)
	if err != nil {
		return controlstore.Put{}, err
	}
	return put(bucketKeys, prefixSealed+purpose+"/"+id, sealedRecord{Purpose: purpose, ID: id, Wrapped: wrapped, KEK: c.o.KEK.ID()}, controlstore.Cond{Absent: true})
}

// PrivateKey returns a sealed key, and false when none is stored.
func (c *Custodian) PrivateKey(purpose, id string) (*ecdsa.PrivateKey, bool, error) {
	der, ok, err := c.Bytes(purpose, id)
	if err != nil || !ok {
		return nil, ok, err
	}
	priv, err := parseP256(der)
	if err != nil {
		return nil, true, fmt.Errorf("keys: %s key %s: %w", purpose, id, err)
	}
	return priv, true, nil
}

// Bytes returns the plaintext of a sealed record, and false when none of
// that purpose and ID is stored.
func (c *Custodian) Bytes(purpose, id string) ([]byte, bool, error) {
	var rec sealedRecord
	var found bool
	var decodeErr error
	if err := c.o.Store.View(func(v controlstore.View) {
		r, ok := v.Record(bucketKeys, prefixSealed+purpose+"/"+id)
		if !ok {
			return
		}
		found = true
		decodeErr = json.Unmarshal(r.Value, &rec)
	}); err != nil {
		return nil, false, err
	}
	if !found {
		return nil, false, nil
	}
	if decodeErr != nil {
		return nil, true, fmt.Errorf("keys: sealed %s %s: %w", purpose, id, decodeErr)
	}
	b, err := c.open(purpose, id, rec.KEK, rec.Wrapped)
	if err != nil {
		return nil, true, errcode.Wrap(CodeKeyUnavailable, fmt.Errorf("sealed %s %s: %w", purpose, id, err))
	}
	return b, true, nil
}

// SealBytesOp returns the op storing secret bytes of a purpose, such as a
// TOTP secret, wrapped under the KEK and bound to the purpose and ID,
// replacing any record of both; Rewrap moves it as it moves keys.
func (c *Custodian) SealBytesOp(purpose, id string, b []byte) (controlstore.Put, error) {
	if purpose == "" || purpose == purposeOnline || strings.Contains(purpose, "/") || id == "" {
		return controlstore.Put{}, fmt.Errorf("keys: purpose %q and ID %q", purpose, id)
	}
	wrapped, err := c.o.KEK.seal(purpose, id, b)
	if err != nil {
		return controlstore.Put{}, err
	}
	return put(bucketKeys, prefixSealed+purpose+"/"+id, sealedRecord{Purpose: purpose, ID: id, Wrapped: wrapped, KEK: c.o.KEK.ID()}, controlstore.Cond{})
}

// DeleteSealedOp returns the op deleting a sealed record.
func (c *Custodian) DeleteSealedOp(purpose, id string) controlstore.Delete {
	return controlstore.Delete{Bucket: bucketKeys, Key: prefixSealed + purpose + "/" + id}
}

// Rewrap moves every key the previous KEK wrapped to the current KEK in
// one entry, and returns how many it moved; without a previous KEK it
// does nothing.
func (c *Custodian) Rewrap(ctx context.Context, audit []byte) (int, error) {
	if c.o.PreviousKEK == nil {
		return 0, nil
	}
	prev := c.o.PreviousKEK.ID()
	var ops []controlstore.Op
	var rewrapErr error
	if err := c.o.Store.View(func(v controlstore.View) {
		v.Records(bucketKeys, "", func(r controlstore.Record) bool {
			op, err := c.rewrapRecord(r, prev)
			if err != nil {
				rewrapErr = err
				return false
			}
			if op != nil {
				ops = append(ops, op)
			}
			return true
		})
	}); err != nil {
		return 0, err
	}
	if rewrapErr != nil {
		return 0, rewrapErr
	}
	if len(ops) == 0 {
		return 0, nil
	}
	if err := c.propose(ctx, audit, ops...); err != nil {
		return 0, fmt.Errorf("keys: rewrap: %w", err)
	}
	c.log.InfoContext(ctx, "keys rewrapped under the new key-encryption key", slog.Int(catalog.KeyCount, len(ops)), slog.String(catalog.KeyKEKID, c.o.KEK.ID()))
	return len(ops), nil
}

// rewrapRecord returns the Put moving one record the previous KEK wrapped
// to the current KEK, or nil for a record it did not wrap.
func (c *Custodian) rewrapRecord(r controlstore.Record, prev string) (controlstore.Op, error) {
	cond := controlstore.Cond{Index: r.ModifyIndex}
	switch {
	case strings.HasPrefix(r.Key, prefixOnline):
		var o onlineRecord
		if err := json.Unmarshal(r.Value, &o); err != nil {
			return nil, fmt.Errorf("keys: %s: %w", r.Key, err)
		}
		if o.External || o.KEK != prev {
			return nil, nil
		}
		der, err := c.o.PreviousKEK.open(purposeOnline, o.KeyID, o.Wrapped)
		if err != nil {
			return nil, errcode.Wrap(CodeKeyUnavailable, fmt.Errorf("online key %s: %w", o.KeyID, err))
		}
		if o.Wrapped, err = c.o.KEK.seal(purposeOnline, o.KeyID, der); err != nil {
			return nil, err
		}
		o.KEK = c.o.KEK.ID()
		return put(bucketKeys, r.Key, o, cond)
	case strings.HasPrefix(r.Key, prefixSealed):
		var s sealedRecord
		if err := json.Unmarshal(r.Value, &s); err != nil {
			return nil, fmt.Errorf("keys: %s: %w", r.Key, err)
		}
		if s.KEK != prev {
			return nil, nil
		}
		der, err := c.o.PreviousKEK.open(s.Purpose, s.ID, s.Wrapped)
		if err != nil {
			return nil, errcode.Wrap(CodeKeyUnavailable, fmt.Errorf("%s key %s: %w", s.Purpose, s.ID, err))
		}
		if s.Wrapped, err = c.o.KEK.seal(s.Purpose, s.ID, der); err != nil {
			return nil, err
		}
		s.KEK = c.o.KEK.ID()
		return put(bucketKeys, r.Key, s, cond)
	}
	return nil, nil
}
