// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"cmp"
	"hash/maphash"
	"iter"
	"math/big"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/identity"
)

// recentEntries is how many entries a list adds beside its bulk before it
// builds the bulk anew: a new entry then copies at most this many, however
// long the list.
const recentEntries = 1024

// List is the revoked credentials a Node refuses, whichever source fills
// it. Lookups read one atomic pointer: they take no lock, never allocate
// for a credential that is not listed and never wait for an update. A
// lookup answers from the entries as of the last update and drops the ones
// that expired since.
type List struct {
	clk  clock.Clock
	seed maphash.Seed
	cur  atomic.Pointer[table]

	// mu guards what follows, and serializes updates of cur.
	mu sync.Mutex
	// changed is closed, and replaced, when the revoked IdP keys change.
	changed chan struct{}
	// served holds, by the Source of a JWKS, the revoked keys its last
	// fetch still served.
	served map[source][]string
}

// source is one JWKS: the issuer it serves and the URL it comes from.
type source struct{ issuer, url string }

var (
	_ identity.Revoker    = (*List)(nil)
	_ identity.KeyRevoker = (*List)(nil)
)

// newList returns an empty list.
func newList(clk clock.Clock) *List {
	l := &List{clk: clk, seed: maphash.MakeSeed(), changed: make(chan struct{}), served: map[source][]string{}}
	l.cur.Store(l.tableOf(nil))
	return l
}

// tableOf returns a table with entries in bulk and none beside them.
func (l *List) tableOf(entries []entry) *table {
	return &table{base: newSet(l.seed, len(entries), entries), recent: newSet(l.seed, recentEntries, nil)}
}

// replace makes entries the whole list.
func (l *List) replace(entries []entry) {
	t := l.tableOf(entries)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.publishLocked(t)
}

// add puts entries on the list beside the ones it holds. It reports false,
// changing nothing, when they are too many to add beside the bulk; the
// caller then replaces the list.
func (l *List) add(entries []entry) bool {
	if len(entries) == 0 {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	t := l.cur.Load()
	if t.recent.n+len(entries) > recentEntries {
		return false
	}
	l.publishLocked(&table{base: t.base, recent: t.recent.with(l.seed, entries)})
	return true
}

// publishLocked puts t in use, after it signaled KeysChanged when t revokes
// other IdP keys than the table before it: a lookup that shows the change
// comes after its signal, and a caller the signal woke gets the next channel
// only once t is in use. Callers hold mu.
func (l *List) publishLocked(t *table) {
	if !sameKeys(l.cur.Load(), t) {
		close(l.changed)
		l.changed = make(chan struct{})
	}
	l.cur.Store(t)
}

// sameKeys reports whether two tables revoke the same IdP keys.
func sameKeys(a, b *table) bool {
	if a.base == b.base && a.recent == b.recent {
		return true
	}
	covers := func(t, of *table) bool {
		for _, s := range []*set{of.base, of.recent} {
			for k := range s.keys {
				if _, ok := t.base.keys[k]; ok {
					continue
				}
				if _, ok := t.recent.keys[k]; !ok {
					return false
				}
			}
		}
		return true
	}
	return covers(a, b) && covers(b, a)
}

// Len returns how many entries the list holds, the ones that expired since
// its last update included.
func (l *List) Len() int {
	t := l.cur.Load()
	return t.base.n + t.recent.n
}

// RevokedJWT implements identity.Revoker: the token's key, its jti or a
// cut-off of its subject refuses it.
func (l *List) RevokedJWT(iss, kid, jti, sub string, iat time.Time) bool {
	t := l.cur.Load()
	if t.empty() {
		return false
	}
	if jti != "" {
		h := hashPair(l.seed, tagToken, iss, jti)
		if t.base.token(h, iss, jti, l.clk) || t.recent.token(h, iss, jti, l.clk) {
			return true
		}
	}
	if sub != "" {
		h := hashPair(l.seed, tagSubject, iss, sub)
		if t.base.subject(h, iss, sub, iat, l.clk) || t.recent.subject(h, iss, sub, iat, l.clk) {
			return true
		}
	}
	return l.key(t, iss, kid)
}

// RevokedKey implements identity.Revoker.
func (l *List) RevokedKey(iss, kid string) bool {
	t := l.cur.Load()
	return !t.empty() && l.key(t, iss, kid)
}

// key looks up an IdP key in t.
func (l *List) key(t *table, iss, kid string) bool {
	if kid == "" {
		return false
	}
	h := hashPair(l.seed, tagKey, iss, kid)
	return t.base.key(h, iss, kid) || t.recent.key(h, iss, kid)
}

// RevokedAPIKey implements identity.Revoker.
func (l *List) RevokedAPIKey(d [32]byte) bool {
	t := l.cur.Load()
	if t.empty() {
		return false
	}
	h := hashBytes(l.seed, tagAPIKey, d[:])
	return t.base.apiKey(h, d) || t.recent.apiKey(h, d)
}

// RevokedBasic implements identity.Revoker.
func (l *List) RevokedBasic(username string) bool {
	t := l.cur.Load()
	if t.empty() {
		return false
	}
	h := hashPair(l.seed, tagUser, "", username)
	return t.base.user(h, username) || t.recent.user(h, username)
}

// RevokedCert implements identity.Revoker. A serial longer than the 20
// octets RFC 5280 allows, or a negative one, is on no list.
func (l *List) RevokedCert(issuer []byte, serial *big.Int) bool {
	t := l.cur.Load()
	if t.empty() || serial == nil || serial.Sign() < 0 || serial.BitLen() > 8*len(serialBytes{}) {
		return false
	}
	var b serialBytes
	serial.FillBytes(b[:])
	h := hashBytes(l.seed, tagCertificate, b[:])
	return t.base.certificate(h, issuer, b, l.clk) || t.recent.certificate(h, issuer, b, l.clk)
}

// KeysChanged implements identity.KeyRevoker: the channel is closed when
// the revoked IdP keys next change.
func (l *List) KeysChanged() <-chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.changed
}

// ObserveKeys implements identity.KeyRevoker: kids are the revoked keys
// the issuer's JWKS at url still served at its last fetch, none once the
// Node stops fetching it.
func (l *List) ObserveKeys(issuer, url string, kids []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	at := source{issuer: issuer, url: url}
	if len(kids) == 0 {
		delete(l.served, at)
		return
	}
	l.served[at] = slices.Clone(kids)
}

// RevokedKeysServed returns the revoked IdP keys, by issuer and kid, that
// the Node still sees in their issuer's JWKS, each once and in order.
func (l *List) RevokedKeysServed() iter.Seq2[string, string] {
	l.mu.Lock()
	var out []pair
	for at, kids := range l.served {
		for _, kid := range kids {
			// A key whose entry was removed since the fetch is served
			// rightly.
			if l.RevokedKey(at.issuer, kid) {
				out = append(out, pair{at.issuer, kid})
			}
		}
	}
	l.mu.Unlock()
	slices.SortFunc(out, func(a, b pair) int {
		return cmp.Or(cmp.Compare(a.issuer, b.issuer), cmp.Compare(a.id, b.id))
	})
	out = slices.Compact(out)
	return func(yield func(string, string) bool) {
		for _, k := range out {
			if !yield(k.issuer, k.id) {
				return
			}
		}
	}
}
