// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"crypto/ecdsa"
	"time"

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
// Node's Cluster, which waits for the Node's Enrollment to name one.
func (n *node) buildRevocations(ctx context.Context) *refusal {
	switch {
	case n.s.Mode == setting.ModeControl:
		if err := n.openFeed(ctx, "", nil); err != nil {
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

// openFeed makes the signed feed of cluster the Node's revocation list: the
// entries stored in the data directory, verified again with keys, the
// online keys of the stored anchor set, then what the Control Stream
// session hands to the Feed. An empty cluster is a Node that has not
// enrolled yet; the session then names it with Feed.Bind.
func (n *node) openFeed(ctx context.Context, cluster string, keys map[string]*ecdsa.PublicKey) error {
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
