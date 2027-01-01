// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/satoken"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// maxVerifications bounds the service account tokens one replica verifies at
// once (target). They wait for an issuer, so they are counted apart from the
// requests the replica has with the leader: an issuer that does not answer
// holds up no Enrollment token.
const maxVerifications = 64

// Accounts verifies the Kubernetes service account tokens that enroll Nodes
// in place of a minted token. A satoken.Verifier is one.
type Accounts interface {
	// Cluster returns the Cluster a token would admit into if it held, ""
	// for none. Nothing is verified.
	Cluster(token string) string
	// Verify returns what a token admits. An error matches
	// satoken.ErrRefused or satoken.ErrUnavailable.
	Verify(ctx context.Context, token string) (satoken.Admission, error)
	// Admits reports whether this replica's own entries admit what a regional
	// relay verified.
	Admits(a satoken.Admission) bool
}

// accountClaim is what a verified service account token proves. The replica
// the token was presented to verified it, so the token goes nowhere else.
type accountClaim struct {
	Cluster string `json:"cluster"`
	// Account is the service account, NAMESPACE/NAME.
	Account string `json:"account"`
	Issuer  string `json:"issuer"`
	// Pod is the Pod the token is bound to, "" for none.
	Pod string `json:"pod,omitempty"`
}

// source names who sent a request, for the audit log: the service account
// beside the address, which many Pods of a cluster share.
func (c accountClaim) source(address string) string {
	pod := ""
	if c.Pod != "" {
		pod = ", pod " + c.Pod
	}
	return fmt.Sprintf("%s (service account %s%s of %s)", address, c.Account, pod, c.Issuer)
}

// account verifies the service account token of a request from source on the
// key of its source and Cluster. A refused token counts toward the lockout, and
// why it is refused is only logged; one nobody can judge now does not count.
// The log names the client's own address, also where the key holds more of them.
func (s *Service) account(ctx context.Context, key sourceKey, source, token string) (*accountClaim, error) {
	select {
	case s.verifications <- struct{}{}:
		defer func() { <-s.verifications }()
	default:
		return nil, shedError(time.Second, "the replica verifies as many service account tokens as it may")
	}
	a, err := s.o.Accounts.Verify(ctx, token)
	address, _, unsplit := net.SplitHostPort(source)
	if unsplit != nil {
		address = source
	}
	switch {
	case err == nil:
		return &accountClaim{Cluster: a.Cluster, Account: a.ServiceAccount, Issuer: a.Issuer, Pod: a.Pod}, nil
	case errors.Is(err, satoken.ErrRefused):
		s.sources.fail(key)
		s.log.WarnContext(ctx, "service account token refused", slog.String(catalog.KeyAddress, address), slog.String(catalog.KeyError, err.Error()))
		return nil, errcode.Errorf(controlstream.CodeToken, tokenRefused)
	default:
		s.log.WarnContext(ctx, "service account token not verified", slog.String(catalog.KeyAddress, address), slog.String(catalog.KeyError, err.Error()))
		return nil, shedError(satoken.RetryInterval, "the service account token cannot be verified now")
	}
}

// admitAccount admits a Node by its service account, which nothing uses up: the
// request stays good for whoever passed it on. The Node repeats it with its node.id
// and its key only while it has no answer, so the record keeps the certificate until
// the Node renews one: until then a repeat is given that certificate again, which
// changes nothing, and from then on the node.id is taken, as it is for everybody
// else. To a record without the certificate, of a version that keeps none, the first
// repeat adds one more.
func admitAccount(v controlstore.View, c accountClaim, nodeID string, key *ecdsa.PublicKey, now time.Time) (admitted, error) {
	version, _ := v.Version()
	out := admitted{cluster: c.Cluster, admission: c.Account, by: "service account " + c.Account, source: c.source, kept: version.HasRelays()}
	n, index, ok, err := fleet.Get[fleet.Node](v, fleet.BucketNodes, nodeID)
	if err != nil || !ok {
		return out, err
	}
	admissible, err := Admissible(v, now)
	if err != nil {
		return admitted{}, err
	}
	id, err := signed.KeyID(key)
	if err != nil {
		return admitted{}, err
	}
	switch {
	case n.Key != id || n.Cluster != c.Cluster || n.Admission != c.Account || !admissible(n):
	case len(n.Certificate) > 0:
		if out.again, err = x509.ParseCertificate(n.Certificate); err != nil {
			return admitted{}, fmt.Errorf("stream: the certificate of Node %s: %w", nodeID, err)
		}
	case len(n.Serials) == 1:
		out.enrolled, out.index = &n, index
	}
	return out, nil
}
