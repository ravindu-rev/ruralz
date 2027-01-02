// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package jwt

import (
	"crypto"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/auth"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/jwt/jwks"
)

// proof is what the Filter keeps of the token of a device (filter.Grant): all that Handle decides
// by, and neither the token nor its signature.
type proof struct {
	// token has the alg and the kid of the header, and the claims, which the identity of the
	// connection has too.
	token
	iss, sub, jti string
	iat           time.Time
	// signed is the newest look at the key that signed the token.
	signed atomic.Pointer[signed]
	// consumer is the name of the bound Consumer, "" for none.
	consumer string
}

// signed is the key by which a token stands, with the key set of its issuer that serves it.
type signed struct {
	keys *jwks.Keys
	key  *jwks.Key
}

// grantOf returns what the device of the verified token t gets: p, completed with the key k of ks
// that verified it, until the token expires.
func grantOf(t *parsed, ks *jwks.Keys, k *jwks.Key, p *proof) filter.Grant {
	p.token, p.iat = t.token, t.claims.issuedAt()
	p.signed.Store(&signed{keys: ks, key: k})
	return filter.Grant{Until: t.claims.expires(), Proof: p}
}

// Keeps implements filter.Keeper. It goes through the rules of Handle, those of the Policy included
// that f is compiled from, and says Revoked or Withdrawn where Handle would refuse the token, Expired
// where only its time is over. In place of the signature it compares public keys: the token stands as long
// as the issuer serves the key that signed it, in the place where Handle looks for it. An issuer
// whose keys the Node does not have at the moment withdraws nothing: nobody can say then that the
// token is bad.
func (f *Filter) Keeps(g *filter.Grant, now time.Time) filter.Standing {
	p, ok := g.Proof.(*proof)
	if !ok {
		return filter.Withdrawn
	}
	is := f.issuers[p.iss]
	if is == nil {
		return filter.Withdrawn
	}
	k := p.signer(is.keys.Keys(), now)
	if k == nil {
		return filter.Withdrawn
	}
	if f.revoker.RevokedJWT(p.iss, k.ID, p.jti, p.sub, p.iat) {
		return filter.Revoked
	}
	if s := p.claims.standing(is.audiences, now); s != filter.Kept {
		return s
	}
	if !now.Before(g.Until) {
		return filter.Expired
	}
	c, ambiguous := f.index.JWT(p.iss, p.claims)
	return auth.Standing(c, ambiguous, p.consumer)
}

// signer returns the key of ks, the key set of the issuer at now, by which the token stands, nil for
// none. It searches one set once.
func (p *proof) signer(ks *jwks.Keys, now time.Time) *jwks.Key {
	was := p.signed.Load()
	if ks == nil || ks.Expired(now) || ks == was.keys {
		return was.key
	}
	k, _ := signer(ks, &p.token, func(k *jwks.Key) bool { return samePublic(k.Public, was.key.Public) })
	if k != nil {
		p.signed.Store(&signed{keys: ks, key: k})
	}
	return k
}

// samePublic reports whether a and b are one public key, as those of the standard library tell.
func samePublic(a, b crypto.PublicKey) bool {
	k, ok := a.(interface{ Equal(x crypto.PublicKey) bool })
	return ok && k.Equal(b)
}
