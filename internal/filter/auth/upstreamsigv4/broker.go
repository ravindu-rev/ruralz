// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upstreamsigv4

import (
	"context"
	"fmt"
	"sync/atomic"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamcred"
	sigv4check "github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamsigv4/check"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// BrokerKeys are the AWS credentials that a Node signs in to one message broker
// with (docs/architecture/07-multi-protocol.md "Signing in to brokers"): those
// of the source that messaging.credentials.sigv4 names. The client of the
// broker signs each sign-in itself. They are safe for concurrent use.
type BrokerKeys struct {
	src    CredentialSource
	closed atomic.Bool
}

// BrokerKeys returns the credentials of c, the messaging.credentials.sigv4 of
// the Upstream named upstream. Static keys are read from h.Secrets, which must
// hold them, RZ-CFG-026 otherwise; keyless credentials live in a registry entry
// of the Upstream's own, whose fetches record into h. A c that the offline
// check refuses is that refusal, with its code, and Sources without a Registry
// refuse the keyless sources with ErrNoCredentialSource. BrokerKeys fetches
// nothing: the first Credentials does. Close it once its snapshot retires, or a
// keyless credential keeps refreshing.
func (s Sources) BrokerKeys(upstream string, c *v1alpha1.AISigV4, h upstreamcred.Holder) (*BrokerKeys, error) {
	if err := sigv4check.BrokerProblem(c); err != nil {
		return nil, err
	}
	src, err := s.source(sigv4check.BrokerConfig(c), brokerConfig, upstreamcred.Key{Upstream: upstream}, h)
	if err != nil {
		return nil, err
	}
	return &BrokerKeys{src: src}, nil
}

// Credentials returns the credentials valid now. It waits for them within ctx
// when they must be fetched first; the client of the broker calls it in the
// background, so no request has a wait to mark. Credentials that cannot be
// obtained, or that lack the access key ID or the secret access key, are an
// error with RZ-AUTH-020 that carries no secret.
func (k *BrokerKeys) Credentials(ctx context.Context) (Credentials, error) {
	return usable(k.src.Credentials(ctx, emit.NoopExcluder()))
}

// Static returns static keys as the secrets hold them now, with the errors of
// Credentials and without a wait. It reports false for the keyless sources,
// whose credentials have to be fetched.
func (k *BrokerKeys) Static() (c Credentials, static bool, err error) {
	s, ok := k.src.(*staticKeys)
	if !ok {
		return Credentials{}, false, nil
	}
	c, err = usable(s.read())
	return c, true, err
}

// usable returns what a source gave, or an error with RZ-AUTH-020.
func usable(c Credentials, err error) (Credentials, error) {
	if err != nil {
		return Credentials{}, errcode.Wrap(CodeUpstreamAuth, fmt.Errorf("credentials: %w", err))
	}
	if c.AccessKeyID == "" || c.SecretAccessKey.Len() == 0 {
		return Credentials{}, errcode.Wrap(CodeUpstreamAuth, errNoCredentials)
	}
	return c, nil
}

// Close releases the credential source; the last holder of a keyless
// credential ends its refreshes. It is idempotent.
func (k *BrokerKeys) Close() error {
	if !k.closed.CompareAndSwap(false, true) {
		return nil
	}
	return closeSource(k.src)
}
