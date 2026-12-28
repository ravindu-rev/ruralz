// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstreamsigv4

import (
	"context"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamcred"
	sigv4check "github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamsigv4/check"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Signer signs the attempts sent to one bedrock AIProvider with the
// credentials that its credentials.sigv4 names
// (docs/architecture/06-ai-llm-gateway.md "Credentials and trust
// boundaries"): for the service bedrock and the provider's AWS Region,
// always over the body, through the signer and from the credential sources
// of auth.upstream-sigv4 (package documentation). It is safe for concurrent
// use.
type Signer struct {
	p       params
	signers signers
	src     CredentialSource
	closed  atomic.Bool
}

// Signer returns the Signer of c, the credentials.sigv4 of the AIProvider
// named name. Static keys are read from h.Secrets, which must hold them,
// RZ-CFG-026 otherwise; keyless credentials live in a registry entry of the
// provider's own, apart from that of a Policy of the same name, whose
// fetches record into h. A c that the offline check refuses is that
// refusal, with its code, and Sources without a Registry refuse the keyless
// sources with ErrNoCredentialSource. Signer fetches nothing: the first
// Sign does. Close it once its snapshot retires, or a keyless credential
// keeps refreshing.
func (s Sources) Signer(name string, c *v1alpha1.AISigV4, h upstreamcred.Holder) (*Signer, error) {
	if err := sigv4check.ProviderProblem(c); err != nil {
		return nil, err
	}
	cfg := sigv4check.ProviderConfig(c)
	src, err := s.source(cfg, providerConfig, upstreamcred.Key{Provider: name}, h)
	if err != nil {
		return nil, err
	}
	return &Signer{p: paramsOf(cfg), src: src}, nil
}

// Sign signs r, the outgoing request of an attempt as it will be sent, at
// t, with the credentials valid now, which it waits for within ctx, marked
// on wait, when they must be fetched first (package documentation "Signing at
// the transport-time hook"). Nothing may change r afterwards. Credentials that
// cannot be obtained and a request that cannot be signed, such as one whose
// body streams, are errors with RZ-AUTH-020 that carry no secret, and r is
// not to be sent.
func (g *Signer) Sign(ctx context.Context, wait emit.Excluder, r *http.Request, t time.Time) error {
	if r == nil {
		return errcode.Wrap(CodeUpstreamAuth, errNoRequest)
	}
	c, err := g.src.Credentials(ctx, wait)
	if err != nil {
		return errcode.Wrap(CodeUpstreamAuth, fmt.Errorf("credentials: %w", err))
	}
	keys, err := c.keys()
	if err != nil {
		return errcode.Wrap(CodeUpstreamAuth, err)
	}
	if err := g.p.sign(ctx, g.signers.of(keys.SecretAccessKey), r, keys, t); err != nil {
		return errcode.Wrap(CodeUpstreamAuth, err)
	}
	return nil
}

// Close releases the credential source; the last holder of a keyless
// credential ends its refreshes. It is idempotent.
func (g *Signer) Close() error {
	if !g.closed.CompareAndSwap(false, true) {
		return nil
	}
	return closeSource(g.src)
}
