// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package enrollment

import (
	"bytes"
	"errors"
	"fmt"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Errors of a trust change. Each keeps the Node's trust as it was.
var (
	// ErrChain reports an anchor set of a root the Node's chain does not
	// reach: the Node is older than the retained root links and enrolls
	// again.
	ErrChain = errors.New("enrollment: the root links do not reach the root that signed the anchor set")
	// ErrStale reports an anchor set below the accepted version, an equal
	// one with other content, one of an older storeEpoch, or one signed by
	// a root a later one replaced.
	ErrStale = errors.New("enrollment: the anchor set is not newer than the accepted one")
	// ErrRetired reports a deployment a retirement record names, which the
	// Node refuses.
	ErrRetired = errors.New("enrollment: a retirement record names this Ruralz Control deployment")
)

// AcceptTrust verifies and applies a TrustUpdate: the root links that
// follow the Node's newest root, the anchor set, signed by the newest root
// and above the accepted version, and the retirement records. It is
// idempotent: the accepted set again, byte for byte, only adds what is new
// beside it. A set of a deployment that a retirement record names is
// refused, since only that deployment still sends it; the Node keeps a
// record that came with the set, so it refuses the deployment from now on.
func (s *Store) AcceptTrust(anchor signed.Envelope, links, records []signed.Envelope) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.Current()
	if cur == nil {
		return ErrNoIdentity
	}
	next := cur.clone()
	if err := next.extendRoots(links); err != nil {
		return err
	}
	if err := s.addRetired(next, records); err != nil {
		return err
	}
	set, refusal := next.openAnchorSet(anchor)
	if refusal == nil {
		refusal = next.replaceAnchorSet(anchor, set)
	}
	if refusal != nil && !errors.Is(refusal, ErrRetired) {
		return refusal
	}
	if next.anchor.Version.Equal(cur.anchor.Version.Time) && len(next.roots.Roots) == len(cur.roots.Roots) && slices.EqualFunc(next.retired, cur.retired, sameRetirement) {
		return refusal // nothing new to save
	}
	if err := s.apply(next); err != nil {
		return err
	}
	return refusal
}

// extendRoots applies the root links that follow the Node's newest root,
// in order. A link another root signed is skipped: the links may start
// before the root the Node's token pinned. One the newest root signed must
// verify. It changes i, a clone.
func (i *Identity) extendRoots(links []signed.Envelope) error {
	for n, link := range links {
		newest, _, err := i.roots.Newest()
		if err != nil {
			return fmt.Errorf("enrollment: the trust root: %w", err)
		}
		if link.KeyID != newest.KeyID {
			continue
		}
		next, _, err := i.roots.Extend(link)
		if err != nil {
			return fmt.Errorf("enrollment: root link %d: %w", n, err)
		}
		if len(next.Roots) > maxRoots {
			return fmt.Errorf("enrollment: a chain of over %d roots", maxRoots)
		}
		i.roots = next
	}
	return nil
}

// openAnchorSet verifies an anchor set against the newest root and refuses
// one of a retired deployment.
func (i *Identity) openAnchorSet(env signed.Envelope) (signed.AnchorSet, error) {
	switch n := rootAt(i.roots, env.KeyID); {
	case n < 0:
		return signed.AnchorSet{}, fmt.Errorf("%w: it is signed by %s", ErrChain, env.KeyID)
	case n < len(i.roots.Roots)-1:
		return signed.AnchorSet{}, fmt.Errorf("%w: root %s, which signed it, is replaced", ErrStale, env.KeyID)
	}
	set, err := i.roots.OpenAnchorSet(env)
	if err != nil {
		return signed.AnchorSet{}, fmt.Errorf("enrollment: the anchor set: %w", err)
	}
	if i.Refuses(set.StoreEpoch, set.ServerCAFingerprint) {
		return signed.AnchorSet{}, ErrRetired
	}
	return set, nil
}

// addRetired verifies retirement records and adds the new ones to i, a
// clone, oldest first and at most maxRetired. A record signed by a root
// older than the one the Node's token pinned cannot be verified: it is
// logged and left out, since refusing the anchor set beside it would leave
// the Node without one.
func (s *Store) addRetired(i *Identity, records []signed.Envelope) error {
	retired := slices.Clone(i.retired)
	for n, env := range records {
		if rootAt(i.roots, env.KeyID) < 0 {
			s.log.Warn("a retirement record is signed by a root this Node does not trust and is left out", catalog.KeyKeyID, env.KeyID)
			continue
		}
		r, err := openRetirement(i.roots, env)
		if err != nil {
			return fmt.Errorf("enrollment: retirement record %d: %w", n, err)
		}
		add := Retirement{Signed: env, Record: r}
		if !slices.ContainsFunc(retired, func(have Retirement) bool { return sameRetirement(have, add) }) {
			retired = append(retired, add)
		}
	}
	slices.SortStableFunc(retired, func(a, b Retirement) int { return a.Record.Version.Compare(b.Record.Version.Time) })
	if n := len(retired) - maxRetired; n > 0 {
		retired = slices.Delete(retired, 0, n)
	}
	i.retired = retired
	return nil
}

// sameRetirement reports whether two records retire the same deployment.
func sameRetirement(a, b Retirement) bool {
	return a.Record.RetiredStoreEpoch.Equal(b.Record.RetiredStoreEpoch.Time) && a.Record.ServerCAFingerprint == b.Record.ServerCAFingerprint
}

// replaceAnchorSet accepts set, whose signature was verified: one above
// the accepted version whose storeEpoch does not go back, or the accepted
// set itself. The keys it drops become former keys. A set that carries
// compromisedSince applies it to every key it does not list, those earlier
// sets dropped included, so Nodes that missed a set in between judge the
// same. It changes i, a clone.
func (i *Identity) replaceAnchorSet(env signed.Envelope, set signed.AnchorSet) error {
	switch {
	case set.Version.Equal(i.anchor.Version.Time) && bytes.Equal(env.Payload, i.anchorEnv.Payload):
		return nil
	case !set.Version.After(i.anchor.Version.Time):
		return ErrStale
	case set.StoreEpoch.Before(i.anchor.StoreEpoch.Time):
		return fmt.Errorf("%w: its storeEpoch goes back", ErrStale)
	}
	keys, err := set.Keys()
	if err != nil {
		return fmt.Errorf("enrollment: the anchor set: %w", err)
	}
	var former []FormerKey
	add := func(k signed.OnlineKey, since *signed.Time) {
		if keys[k.KeyID] == nil {
			former = append(former, FormerKey{OnlineKey: k, CompromisedSince: earliest(since, set.CompromisedSince)})
		}
	}
	for _, k := range i.former {
		add(k.OnlineKey, k.CompromisedSince)
	}
	for _, k := range i.anchor.OnlineKeys {
		add(k, nil)
	}
	if n := len(former) - maxFormerKeys; n > 0 {
		former = slices.Delete(former, 0, n)
	}
	if set.ServerCAFingerprint != i.anchor.ServerCAFingerprint {
		i.serverCA = nil
	}
	i.anchorEnv, i.anchor, i.keys, i.former = env, set, keys, former
	return nil
}

// earliest returns the earlier of two optional times.
func earliest(a, b *signed.Time) *signed.Time {
	if a == nil || (b != nil && b.Before(a.Time)) {
		return b
	}
	return a
}
