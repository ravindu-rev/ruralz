// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/ravindu-rev/ruralz/internal/buildinfo"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/control/regional"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/postgres"
)

// changeDriver says how a deployment changes its Control Store driver
// (docs/operations/04-high-availability-and-disaster-recovery.md).
const changeDriver = "a deployment changes controlStore.driver by a backup and ruralz control restore, into an empty data directory"

// onPostgres reports whether the Control Store is in a PostgreSQL database
// (docs/architecture/04-control-plane-and-gitops.md "Leadership on
// PostgreSQL").
func (r *replica) onPostgres() bool { return r.start.ControlStore.Driver == config.DriverPostgres }

// readConfig reads the process configuration data of the file name, for what the
// options serve and for the role of the data directory. It refuses one whose
// controlStore.postgres.urlFile holds nothing that the postgres driver may connect
// with.
func readConfig(ctx context.Context, o Options, role controlstore.Role, data []byte, name string) (*config.Config, error) {
	if role == controlstore.RoleRelay {
		cfg, err := config.ParseRelay(ctx, data, name, o.serving())
		if err != nil {
			return nil, fmt.Errorf("the data directory belongs to a regional relay: %w", err)
		}
		return cfg, nil
	}
	cfg, err := config.ParseFor(ctx, data, name, o.serving())
	if err != nil || cfg.ControlStore.Driver != config.DriverPostgres {
		return cfg, err
	}
	text, err := postgres.URLFile(cfg.ControlStore.Postgres.URLFile)()
	if err == nil {
		err = postgres.CheckURL(text)
	}
	if err != nil {
		return nil, fmt.Errorf("controlStore.postgres.urlFile: %w", err)
	}
	return cfg, nil
}

// identityOnPostgres is identity for a replica under the postgres driver, with
// the server ID that its data directory holds, if it does. It needs no join:
// one with an empty data directory takes a new server ID, and the database
// tells whether there is a deployment already. The first serve is that of a
// replica that never loaded the Control Store. Its peer certificate, which it
// shows the regional relays on 8092, comes after that, so one that lies there
// before is that of a replica over Raft.
func (r *replica) identityOnPostgres(id string, hasID bool) (bool, error) {
	hasStore, err := r.dir.HasControlStore()
	if err != nil {
		return false, refuse("%w", err)
	}
	_, joined, err := r.dir.JoinPeer()
	if err != nil {
		return false, refuse("%w", err)
	}
	chain, err := r.dir.Chain(replicadir.Peer)
	hasCert := err == nil
	if err != nil && !errors.Is(err, replicadir.ErrNoCertificate) {
		return false, refuse("%w", err)
	}
	loaded, err := postgres.HasMarker(r.dir.Root)
	switch {
	case err != nil:
		return false, refuse("%w", err)
	case hasStore || joined || hasCert && !loaded:
		return false, refuse("%s belongs to a replica that keeps its Control Store over Raft: %s", r.dir.Root, changeDriver)
	case !hasID && loaded:
		return false, refuse("%s holds the place of a replica in its Control Store but no %s", r.dir.Root, replicadir.ServerIDFile)
	case !hasID:
		return true, r.newIdentity()
	}
	if err := r.heldIdentity(id, "the address of this data directory: a replica at another address takes an empty one"); err != nil {
		return false, err
	}
	if hasCert {
		if err := checkPeerLeaf(chain[0], id, r.host); err != nil {
			return false, refuse("the peer certificate in %s: %w", r.dir.Root, err)
		}
	}
	return !loaded, nil
}

// openPostgres opens the Control Store in the database whose connection string
// controlStore.postgres.urlFile holds, and the 8092 of regional relays on the
// listener peer. It returns before the Control Store is loaded.
func (r *replica) openPostgres(peer net.Listener, kek, previous *keys.KEK) (controlstore.Replica, error) {
	cfg := r.cfg.Load()
	pc := postgres.Config{
		DataDir: r.dir.Root, ServerID: controlstore.ServerID(r.id), Address: r.advertise,
		URL:           postgres.URLFile(cfg.ControlStore.Postgres.URLFile),
		BinaryVersion: buildinfo.Get().Version, Clock: r.clk, Logger: r.rt.Logger(componentStore),
		AuditRetention:     time.Duration(cfg.AuditRetentionDays()) * 24 * time.Hour,
		TimedSoak:          time.Duration(cfg.ControlStore.FinalizeAfter),
		TimedFinalizeAudit: r.finalizeAudit,
		ConfigDigest:       func() string { return r.cfg.Load().Digest },
		JoinAudit:          r.joinAudit,
		ForwardHandler:     r.serveForwarded, MaxStreams: r.o.ceiling(PortPeer).all, StatusHandler: r.handleStatus,
		Listener: peer, TLS: r.creds.peerSource(), JoinHandler: r.serveJoin, RelayHandlers: r.relayHandlers(), ClusterOf: regional.ClusterOf,
		KEK: kek,
		Check: func(v controlstore.View) *controlstore.HaltError {
			if err := keys.CheckKEK(v, kek, previous); err != nil {
				return &controlstore.HaltError{Reason: controlstore.HaltKey, Err: fmt.Errorf("%w: give this replica the key-encryption key of the others", err)}
			}
			return nil
		},
		ObserveCommit: func(d time.Duration) { r.met.commit.Record(0, uint64(max(d, 0))) },
		OnHalt:        r.halted,
	}
	if previous != nil {
		pc.PreviousKEK = previous
	}
	if r.o.Postgres != nil {
		r.o.Postgres(&pc)
	}
	r.version = pc.BinaryVersion
	store, err := postgres.Open(pc)
	if err != nil {
		return nil, refuse("the Control Store: %w", err)
	}
	return store, nil
}

// joinAudit is the audit entry of a replica that a deployment in PostgreSQL
// takes in. Nobody gave it a token: it holds the credentials of the database
// and the key-encryption key, which is what admits it.
func (r *replica) joinAudit(m controlstore.Member) ([]byte, error) {
	return audit.Entry{
		Time: r.clk.Now(), Actor: audit.Actor{Kind: audit.ActorReplica, Name: string(m.ServerID)}, Action: audit.ActionReplicaJoined,
		Target: "replica " + string(m.ServerID) + " at " + m.Address, Source: m.Address, Result: audit.ResultSuccess,
	}.Encode()
}
