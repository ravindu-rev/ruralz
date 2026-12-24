// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"hash/maphash"
	"maps"
	"math/big"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/dn"
)

// The Bloom filter's size (docs/architecture/08-security-and-identity.md
// "Revocation"): at least 20 bits an entry in a power of two, so 2^21 bits
// or 256 KiB at MaxEntries, probed 7 times, which passes fewer than 2 in
// 10,000 credentials that are not listed on to the exact set (target).
const (
	filterBitsPerEntry = 20
	filterProbes       = 7
	filterMinWords     = 8
)

// kind is an Item's type as the table indexes it. kindNone is an item
// that refuses nothing: a housekeeping item, or one this version cannot
// enforce.
type kind uint8

const (
	kindNone kind = iota
	kindToken
	kindSubject
	kindKey
	kindAPIKey
	kindUser
	kindCertificate
)

// entry is one enforced item in the compact form the lists hold it in:
// the credential as the lookups see it, and its times in Unix nanoseconds.
type entry struct {
	kind kind
	// issuer is the token issuer, and the dn.Key of a certificate's.
	issuer string
	// id is the jti, subject, kid or username; the 32 raw bytes of an API
	// key's digest; and the 20 bytes of a certificate's serial.
	id string
	// cutOff is a subject's cut-off.
	cutOff int64
	// expires is when the entry stops refusing by itself; zero is never.
	expires int64
}

// serialBytes is a certificate serial as 20 big-endian octets.
type serialBytes [maxSerialDigits / 2]byte

// entryOf returns the entry of a valid item.
func entryOf(i Item) entry {
	e := entry{issuer: i.Issuer}
	if t := i.Expires(); !t.IsZero() {
		e.expires = t.UnixNano()
	}
	switch i.Type {
	case TypeJWT:
		e.kind, e.id = kindToken, i.JTI
	case TypeSubject:
		e.kind, e.id, e.cutOff = kindSubject, i.Subject, i.CutOff.UnixNano()
	case TypeKey:
		e.kind, e.id = kindKey, i.KID
	case TypeAPIKey:
		d := digest(i.Hash)
		e.kind, e.id = kindAPIKey, string(d[:])
	case TypeBasic:
		e.kind, e.id = kindUser, i.Username
	case TypeCertificate:
		var b serialBytes
		n, _ := new(big.Int).SetString(i.Serial, 16)
		n.FillBytes(b[:])
		e.kind, e.issuer, e.id = kindCertificate, dn.Key(i.Issuer), string(b[:])
	default:
		return entry{}
	}
	return e
}

// expired reports whether the entry refuses nothing any more at now.
func (e entry) expired(now int64) bool { return e.expires != 0 && now >= e.expires }

// pair is a credential named within its issuer.
type pair struct{ issuer, id string }

// span is when a subject's older tokens are refused.
type span struct{ cutOff, expires int64 }

// certificate is one revoked certificate of a serial.
type certificate struct {
	issuer  string
	expires int64
}

// set is one immutable part of a list: the exact entries by the key each
// lookup has, behind a Bloom filter over all of them.
type set struct {
	n        int
	filter   bloom
	tokens   map[pair]int64
	subjects map[pair]span
	keys     map[pair]struct{}
	apiKeys  map[[32]byte]struct{}
	users    map[string]struct{}
	certs    map[serialBytes][]certificate
}

// add puts e in the set under construction. Of two entries for one
// credential the one that refuses longer wins.
func (s *set) add(e entry) {
	at := pair{e.issuer, e.id}
	switch e.kind {
	case kindToken:
		if old, ok := s.tokens[at]; !ok || old < e.expires {
			s.tokens[at] = e.expires
		}
	case kindSubject:
		if old, ok := s.subjects[at]; !ok || old.cutOff < e.cutOff {
			s.subjects[at] = span{cutOff: e.cutOff, expires: e.expires}
		}
	case kindKey:
		s.keys[at] = struct{}{}
	case kindAPIKey:
		s.apiKeys[[32]byte([]byte(e.id))] = struct{}{}
	case kindUser:
		s.users[e.id] = struct{}{}
	case kindCertificate:
		serial := serialBytes([]byte(e.id))
		// The slice of a cloned set is shared, so it is never appended to
		// in place.
		s.certs[serial] = append(s.certs[serial][:len(s.certs[serial]):len(s.certs[serial])], certificate{issuer: e.issuer, expires: e.expires})
	default:
	}
}

// newSet returns the set of entries, their hashes under seed, with a
// filter that has room for capacity entries.
func newSet(seed maphash.Seed, capacity int, entries []entry) *set {
	s := &set{
		n:        len(entries),
		filter:   newBloom(capacity),
		tokens:   map[pair]int64{},
		subjects: map[pair]span{},
		keys:     map[pair]struct{}{},
		apiKeys:  map[[32]byte]struct{}{},
		users:    map[string]struct{}{},
		certs:    map[serialBytes][]certificate{},
	}
	for _, e := range entries {
		s.add(e)
		s.filter.add(hashEntry(seed, e))
	}
	return s
}

// with returns a copy of s that also holds more, for which its filter has
// the room.
func (s *set) with(seed maphash.Seed, more []entry) *set {
	c := &set{
		n:        s.n + len(more),
		filter:   s.filter.clone(),
		tokens:   maps.Clone(s.tokens),
		subjects: maps.Clone(s.subjects),
		keys:     maps.Clone(s.keys),
		apiKeys:  maps.Clone(s.apiKeys),
		users:    maps.Clone(s.users),
		certs:    maps.Clone(s.certs),
	}
	for _, e := range more {
		c.add(e)
		c.filter.add(hashEntry(seed, e))
	}
	return c
}

// table is one immutable generation of a list. base holds the bulk of a
// long list and recent the few entries added since base was built, so one
// new entry never copies a hundred thousand.
type table struct{ base, recent *set }

// empty reports a list without an entry, the common case.
func (t *table) empty() bool { return t.base.n == 0 && t.recent.n == 0 }

// Hash tags keep the kinds' keys apart in the one filter.
const (
	tagToken       = 'j'
	tagSubject     = 's'
	tagKey         = 'k'
	tagAPIKey      = 'a'
	tagUser        = 'b'
	tagCertificate = 'c'
)

// hashEntry hashes e as the lookup that finds it does.
func hashEntry(seed maphash.Seed, e entry) uint64 {
	switch e.kind {
	case kindToken:
		return hashPair(seed, tagToken, e.issuer, e.id)
	case kindSubject:
		return hashPair(seed, tagSubject, e.issuer, e.id)
	case kindKey:
		return hashPair(seed, tagKey, e.issuer, e.id)
	case kindAPIKey:
		return hashPair(seed, tagAPIKey, "", e.id)
	case kindUser:
		return hashPair(seed, tagUser, "", e.id)
	case kindCertificate:
		// By serial alone: a lookup has the issuer in DER, and writes it as
		// a string only for a serial that is listed.
		return hashPair(seed, tagCertificate, "", e.id)
	default:
		return 0
	}
}

// hashPair hashes one credential. The seed is random, so no client can
// choose credentials that pass the filter.
func hashPair(seed maphash.Seed, tag byte, issuer, id string) uint64 {
	var h maphash.Hash
	h.SetSeed(seed)
	_ = h.WriteByte(tag)
	_, _ = h.WriteString(issuer)
	_ = h.WriteByte(0)
	_, _ = h.WriteString(id)
	return h.Sum64()
}

// hashBytes hashes a credential held as raw bytes as hashPair does.
func hashBytes(seed maphash.Seed, tag byte, id []byte) uint64 {
	var h maphash.Hash
	h.SetSeed(seed)
	_ = h.WriteByte(tag)
	_ = h.WriteByte(0)
	_, _ = h.Write(id)
	return h.Sum64()
}

// live reports whether an entry that expires at expires still refuses. The
// clock is read only here, once a credential is listed.
func live(clk clock.Clock, expires int64) bool {
	return expires == 0 || clk.Now().UnixNano() < expires
}

// token reports whether the token is revoked by its jti.
func (s *set) token(h uint64, iss, jti string, clk clock.Clock) bool {
	if !s.filter.has(h) {
		return false
	}
	expires, ok := s.tokens[pair{iss, jti}]
	return ok && live(clk, expires)
}

// subject reports whether a token of the subject issued at iat is older
// than a cut-off; one without an iat is.
func (s *set) subject(h uint64, iss, sub string, iat time.Time, clk clock.Clock) bool {
	if !s.filter.has(h) {
		return false
	}
	c, ok := s.subjects[pair{iss, sub}]
	return ok && (iat.IsZero() || iat.UnixNano() < c.cutOff) && live(clk, c.expires)
}

// key reports whether the issuer's key is revoked.
func (s *set) key(h uint64, iss, kid string) bool {
	if !s.filter.has(h) {
		return false
	}
	_, ok := s.keys[pair{iss, kid}]
	return ok
}

// apiKey reports whether the API key is revoked.
func (s *set) apiKey(h uint64, d [32]byte) bool {
	if !s.filter.has(h) {
		return false
	}
	_, ok := s.apiKeys[d]
	return ok
}

// user reports whether the auth.basic user is revoked.
func (s *set) user(h uint64, name string) bool {
	if !s.filter.has(h) {
		return false
	}
	_, ok := s.users[name]
	return ok
}

// certificate reports whether the certificate is revoked. Only a listed
// serial pays for the issuer's string.
func (s *set) certificate(h uint64, issuer []byte, serial serialBytes, clk clock.Clock) bool {
	if !s.filter.has(h) {
		return false
	}
	certs, ok := s.certs[serial]
	if !ok {
		return false
	}
	name, ok := dn.Format(issuer)
	if !ok {
		return false
	}
	key := dn.Key(name)
	for _, c := range certs {
		if c.issuer == key && live(clk, c.expires) {
			return true
		}
	}
	return false
}

// bloom is a Bloom filter over 64-bit hashes, a power of two of 64-bit
// words.
type bloom struct{ words []uint64 }

// newBloom returns a filter for n entries.
func newBloom(n int) bloom {
	words := filterMinWords
	for words*64 < n*filterBitsPerEntry {
		words *= 2
	}
	return bloom{words: make([]uint64, words)}
}

// clone returns a copy to add to.
func (b bloom) clone() bloom { return bloom{words: append([]uint64(nil), b.words...)} }

// add records h.
func (b bloom) add(h uint64) {
	step := h>>32 | 1
	for range filterProbes {
		bit := h & uint64(len(b.words)*64-1) //nolint:gosec // G115: a filter has at least filterMinWords words.
		b.words[bit>>6] |= 1 << (bit & 63)
		h += step
	}
}

// has reports whether h may have been added; false is certain.
func (b bloom) has(h uint64) bool {
	step := h>>32 | 1
	for range filterProbes {
		bit := h & uint64(len(b.words)*64-1) //nolint:gosec // G115: a filter has at least filterMinWords words.
		if b.words[bit>>6]&(1<<(bit&63)) == 0 {
			return false
		}
		h += step
	}
	return true
}
