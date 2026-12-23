// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"crypto/ecdsa"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/enrollment"
	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
	"github.com/ravindu-rev/ruralz/internal/identity"
	"github.com/ravindu-rev/ruralz/internal/revocation"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// revocationList is the Node's revocation list, whichever source fills it:
// what every auth Filter and the JWKS manager ask, and the loop that keeps
// it current.
type revocationList interface {
	identity.KeyRevoker
	Name() string
	Run(ctx context.Context) error
}

// buildRevocations opens the revocation list of the Node's configuration
// mode (docs/architecture/08-security-and-identity.md "Revocation"). In
// either file mode it is what RURALZ_REVOCATION_FILE holds, and the Node
// refuses to start on a file it cannot use: with no last valid list to
// keep, it would accept every credential the file revokes. Without the
// setting nothing is revoked. In Control mode it is the signed feed of the
// Node's Cluster, of which the data directory holds what the Node got
// before, so a Node that starts while Ruralz Control is away refuses what
// it refused.
func (n *node) buildRevocations(ctx context.Context) *refusal {
	switch {
	case n.s.Mode == setting.ModeControl:
		if err := n.openFeed(ctx, n.enrolled()); err != nil {
			return fail("%s: %w", revocation.FeedName, err)
		}
	case n.s.RevocationFile != "":
		f, err := revocation.OpenFile(ctx, revocation.FileOptions{
			Path: n.s.RevocationFile, Clock: n.clk, Logger: n.rt.Logger(componentRevocation), Status: n.rt,
		})
		if err != nil {
			return refuse("%s: %w", setting.EnvRevocationFile, err)
		}
		n.revocations = f
	}
	return nil
}

// openFeed makes the signed feed of id's Cluster the Node's revocation
// list: the entries stored in the data directory, verified again with the
// online keys of the stored anchor set, then what the Control Stream
// session hands to the Feed. A nil id is a Node that has not enrolled yet;
// identityChanged tells the Feed every identity after it.
func (n *node) openFeed(ctx context.Context, id *enrollment.Identity) error {
	var cluster string
	var keys map[string]*ecdsa.PublicKey
	if id != nil {
		cluster, keys = id.Cluster, id.Keys()
	}
	f := revocation.Open(ctx, revocation.Options{
		Dir: n.dir, Lock: n.lock.Held, Cluster: cluster, Keys: keys,
		Clock: n.clk, Logger: n.rt.Logger(componentRevocation), Status: n.rt,
	})
	n.feed, n.revocations = f, f
	return n.rt.Meter().GaugeFunc(catalog.NodeRevocationMarkAgeSeconds, nil, func() int64 {
		return int64(f.MarkAge() / time.Second)
	})
}

// revoker returns the list the Filters ask, one that revokes nothing for a
// Node without a list.
func (n *node) revoker() identity.Revoker {
	if n.revocations == nil {
		return identity.NopRevoker{}
	}
	return n.revocations
}
