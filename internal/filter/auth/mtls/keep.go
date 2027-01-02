// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mtls

import (
	"crypto/x509"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/auth"
)

// proof is what the Filter keeps of the client certificate of a device (filter.Grant): all that
// Handle decides by.
type proof struct {
	// certs is the chain that the device presented, subject the RFC 4514 subject of its leaf and
	// uris the URI SANs of that.
	certs   []*x509.Certificate
	subject string
	uris    []string
	// chain is the newest verdict on certs: that of the sign-in until the trust state is another. No
	// rule of a Policy is in it, as the next Filter can have others.
	chain atomic.Pointer[chainVerdict]
	// consumer is the name of the bound Consumer, "" for none.
	consumer string
}

// grantOf returns what a device gets whose certs have the verdict v, until the first certificate of
// the chain expires.
func grantOf(certs []*x509.Certificate, v *verdict) filter.Grant {
	p := &proof{certs: certs, subject: v.subject, uris: uriSANs(certs[0]), consumer: auth.NameOf(v.consumer)}
	chain := v.chainVerdict
	p.chain.Store(&chain)
	return filter.Grant{Until: v.until, Proof: p}
}

// Keeps implements filter.Keeper. It goes through the rules of Handle, those of the Policy included
// that f is compiled from, and says Revoked or Withdrawn where Handle would refuse the certificate,
// Expired where only its time is over. One that a CRL of the Policy names is Withdrawn, since the CRL is
// one of its secrets. The chain is verified again only after a rotation of the trust anchors or of the
// CRLs, once.
func (f *Filter) Keeps(g *filter.Grant, now time.Time) filter.Standing {
	p, ok := g.Proof.(*proof)
	if !ok {
		return filter.Withdrawn
	}
	if f.revoker.RevokedCert(p.certs[0].RawIssuer, p.certs[0].SerialNumber) {
		return filter.Revoked
	}
	c, taken := f.bind(p.subject, p.uris)
	if !taken {
		return filter.Withdrawn
	}
	if now.After(g.Until) {
		return filter.Expired
	}
	switch v := p.under(f.trust.state(), now); {
	case v.code != "", now.Before(v.from):
		return filter.Withdrawn
	case now.After(v.until):
		return filter.Expired
	default:
		return auth.Standing(c, false, p.consumer)
	}
}

// under returns the verdict on the chain under the trust state ts, for which the chain is verified
// where the newest verdict is of another.
func (p *proof) under(ts *trustState, now time.Time) *chainVerdict {
	v := p.chain.Load()
	if v.ts != ts {
		again := verifyChain(ts, p.certs, now)
		v = &again
		p.chain.Store(v)
	}
	return v
}
