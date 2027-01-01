// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sync/atomic"

	"github.com/ravindu-rev/ruralz/internal/buildinfo"
	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/control/regional"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/feed"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/relaycert"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// A regional relay is a ruralz-control on a data directory that a join for the role
// relay made (docs/architecture/04-control-plane-and-gitops.md "The regional
// relay"). It runs the services that a replica runs for its Nodes on 8091, over the
// state of its Clusters that a replica of the home Region feeds it, and has nothing
// of what a replica has for people, for other replicas and for a leader: no 8090,
// 8092 or 8093, no key of the deployment and no Control Store of its own.

// isRelay reports whether this process is a regional relay, by its data directory.
func (r *replica) isRelay() bool { return r.role == controlstore.RoleRelay }

// roleOf returns what a data directory has the process be. A build that serves no
// relays refuses to be one.
func roleOf(dir replicadir.Dir, o Options) (controlstore.Role, error) {
	role, err := dir.Role()
	if err != nil {
		return "", refuse("%w", err)
	}
	if item := controlstore.RelayMilestone(); role == controlstore.RoleRelay && !o.serving().Serves(item) {
		return "", refuse("%s belongs to a regional relay, which is %s", dir.Root, item.Tag())
	}
	return role, nil
}

// relayIdentity is identity for a relay. Its join gave the data directory the
// server ID, the address of 8091 that its Nodes dial, the peer where it began and
// the peer certificate; a directory without one of them, or with anything of a
// replica, refuses the start.
func (r *replica) relayIdentity(id string, hasID bool) error {
	hasStore, err := r.dir.HasControlStore()
	if err != nil {
		return refuse("%w", err)
	}
	onPostgres, err := r.dir.OnPostgres()
	if err != nil {
		return refuse("%w", err)
	}
	if hasStore || onPostgres {
		return refuse("%s belongs to a regional relay and holds the Control Store of a replica: a relay joins on an empty data directory", r.dir.Root)
	}
	peer, joined, err := r.dir.JoinPeer()
	if err != nil {
		return refuse("%w", err)
	}
	chain, err := r.dir.Chain(replicadir.Peer)
	switch {
	case errors.Is(err, replicadir.ErrNoCertificate), err == nil && (!hasID || !joined):
		return refuse("%s holds a join of a regional relay that is not complete: join again with ruralz control join", r.dir.Root)
	case err != nil:
		return refuse("%w", err)
	}
	if err := r.heldIdentity(id, "the address of 8091 that this relay joined with: a relay at another address joins anew, on an empty data directory"); err != nil {
		return err
	}
	if err := r.checkPeer(chain[0]); err != nil {
		return refuse("the peer certificate in %s: %w", r.dir.Root, err)
	}
	r.joinPeer = peer
	return nil
}

// openRelay opens what a relay has where a replica has its Control Store, its keys
// and its REST API: the state of its Clusters, which it asks the replicas for from
// then on, and the services for its Nodes.
func (r *replica) openRelay(ctx context.Context) error {
	var err error
	if r.creds, err = loadRelayCredentials(r.dir); err != nil {
		return refuse("%w", err)
	}
	if _, err := r.bind(ctx); err != nil {
		return err
	}
	sc := regional.StoreConfig{
		ServerID: controlstore.ServerID(r.id), BinaryVersion: buildinfo.Get().Version, Dir: r.dir.Root, JoinPeer: r.joinPeer,
		Settings: func() feed.Settings {
			set := r.cfg.Load().Relay
			return feed.Settings{Peers: slices.Clone(set.Peers), Clusters: slices.Clone(set.Clusters)}
		},
		ConfigDigest: func() string { return r.cfg.Load().Digest },
		TLS:          r.creds.peerSource(), Clock: r.clk, Logger: r.rt.Logger(componentStore), OnHalt: r.halted,
		OnRecord: func() {
			wake(r.recordKick)
			wake(r.renewKick)
		},
		OnWhole: func() { wake(r.renewKick) },
	}
	if r.o.Relay != nil {
		r.o.Relay(&sc)
	}
	r.version = sc.BinaryVersion
	if r.fed, err = regional.OpenStore(sc); err != nil {
		return refuse("the state of the relay's Clusters: %w", err)
	}
	r.store = r.fed
	r.run("Control Store", func() { r.store.Run(r.ctx) })
	if err := errors.Join(r.met.watchAge(r.fed), r.met.watchFeed(r.fed.Wholes)); err != nil {
		return err
	}
	// A relay only reads the CAs, so it needs no key for them.
	r.ca = pki.New(r.store, nil, r.clk, r.id)
	// It fetches artifacts and leaves the checks of their signatures to its Nodes.
	r.sources = sources{registries: r.registryClient(func() ([]byte, error) { return nil, errors.New("a regional relay checks no signature") })}
	r.services, err = build(r.revocationService, r.streamService, r.relayService)
	return err
}

// relayClusters returns the Clusters that the relay serves: those of its record that
// its configuration names.
func (r *replica) relayClusters() (out []string, err error) {
	named := r.cfg.Load().Relay.Clusters
	err = r.store.View(func(v controlstore.View) { out = regional.Clusters(v, controlstore.ServerID(r.id), named) })
	return out, err
}

// checkRelayClusters refuses a configuration whose relay.clusters[] names a Cluster
// that the relay's record lacks. Before the relay has a state only the replica that
// it asks for one can tell, and /readyz passes that on.
func (r *replica) checkRelayClusters(cfg *config.Config) error {
	var lacks error
	if err := r.store.View(func(v controlstore.View) {
		lacks = regional.Admits(v, controlstore.ServerID(r.id), cfg.Relay.Clusters)
	}); err != nil && !errors.Is(err, controlstore.ErrLoading) {
		return err
	}
	if lacks != nil {
		return fmt.Errorf("relay.clusters: %w", lacks)
	}
	return nil
}

// warnUnserved warns when relay.clusters[] names a Cluster that the relay's record
// lacks, as once an operator took it away. The relay goes on with the others, while a
// start with such a file waits until the file is right.
func (r *replica) warnUnserved(ctx context.Context) {
	if err := r.checkRelayClusters(r.cfg.Load()); err != nil {
		r.log.WarnContext(ctx, "the relay goes on without a Cluster that its process configuration names; the next start waits until the file is right",
			slog.String(catalog.KeyFile, r.s.configFile), slog.String(catalog.KeyError, err.Error()))
	}
}

// applyRelay has a relay go by next: changed settings of relay open its feed anew,
// with which the services serve other Clusters. Its 8091 certificate names them once
// their state is there: before that the relay has no replica that would pass the
// request for it on to the leader.
func (r *replica) applyRelay(next *config.Config) {
	before := r.cfg.Swap(next).Relay
	if slices.Equal(before.Peers, next.Relay.Peers) && slices.Equal(before.Clusters, next.Relay.Clusters) {
		return
	}
	r.fed.Restart()
}

// relayKinds returns what a relay renews of the credentials that fell due: beside
// them its 8091 certificate once the relay serves other Clusters than that names, as
// after a change of relay.clusters[] or of the relay's record. While the relay serves
// none there is no such certificate to ask for, and the others do not wait for one.
func (r *replica) relayKinds(due []replicadir.Kind) []replicadir.Kind {
	serves, err := r.relayClusters()
	if err != nil {
		return due
	}
	if len(serves) == 0 {
		return slices.DeleteFunc(due, func(k replicadir.Kind) bool { return k == replicadir.Server })
	}
	if leaf := r.creds.server.leaf(); leaf != nil && !slices.Contains(due, replicadir.Server) {
		if named, _ := relaycert.Of(leaf); !slices.Equal(named.Clusters, serves) {
			return append(due, replicadir.Server)
		}
	}
	return due
}

// issueRelay is issue for a regional relay, by its record: the peer certificate
// names the relay alone, and the 8091 certificate the host of the address that its
// Nodes dial and the Clusters that it serves. It asks for no other Cluster than its
// record has, and for no other certificate. The record decides once more when all
// is signed, so the relay gets nothing that was signed after its removal.
func (r *replica) issueRelay(id string, req certificatesRequest) (certificatesAnswer, error) {
	if len(req.API) > 0 || len(req.Webhook) > 0 {
		return certificatesAnswer{}, errcode.Errorf(join.CodeRefused, "a regional relay serves neither 8090 nor 8093")
	}
	var clusters []string
	if len(req.Server) > 0 {
		clusters = req.Clusters
		if err := controlstore.CheckRelayClusters(clusters); err != nil {
			return certificatesAnswer{}, errcode.Errorf(join.CodeRefused, "a certificate of 8091 for relay %s: %v", id, err)
		}
	}
	relay, err := r.recordOf(id, clusters)
	if err != nil {
		return certificatesAnswer{}, err
	}
	var a certificatesAnswer
	if len(req.Peer) > 0 {
		leaf, err := r.ca.IssueRelay(req.Peer, id)
		if err != nil {
			return certificatesAnswer{}, err
		}
		if a.Peer, a.PeerCA, err = r.chained(leaf, pki.KindPeer); err != nil {
			return certificatesAnswer{}, err
		}
	}
	if len(req.Server) > 0 {
		host, err := pki.CheckAdvertise(relay.Address)
		if err != nil {
			return certificatesAnswer{}, err
		}
		leaf, err := r.ca.IssueRelayServer(req.Server, id, host, clusters)
		if err != nil {
			return certificatesAnswer{}, err
		}
		if a.Server, _, err = r.chained(leaf, pki.KindServer); err != nil {
			return certificatesAnswer{}, err
		}
	}
	if _, err := r.recordOf(id, clusters); err != nil {
		return certificatesAnswer{}, err
	}
	return a, nil
}

// recordOf returns the record of a regional relay, or why none has it serve these
// Clusters.
func (r *replica) recordOf(id string, clusters []string) (controlstore.Relay, error) {
	var relay controlstore.Relay
	var known bool
	if err := r.store.View(func(v controlstore.View) { relay, known = v.Relay(controlstore.ServerID(id)) }); err != nil {
		return controlstore.Relay{}, err
	}
	if !known {
		return controlstore.Relay{}, errcode.Errorf(join.CodeRefused, "no regional relay %s is on record", id)
	}
	for _, c := range clusters {
		if !relay.Serves(c) {
			return controlstore.Relay{}, errcode.Errorf(join.CodeRefused, "relay %s may not serve Cluster %s", id, c)
		}
	}
	return relay, nil
}

// early says of a connection of 8091 whether a relay took it before it had a state.
// The relay did not ask for a certificate of a Node then, which it could not check.
type early struct{ set atomic.Bool }

// earlyKey keys the early of a connection in the context of its requests.
type earlyKey struct{}

// markable gives every connection of 8091 its early.
func markable(ctx context.Context, _ net.Conn) context.Context {
	return context.WithValue(ctx, earlyKey{}, new(early))
}

// markEarly marks the connection in whose handshake or request ctx is.
func markEarly(ctx context.Context) {
	if e, ok := ctx.Value(earlyKey{}).(*early); ok {
		e.set.Store(true)
	}
}

// beforeItsState answers whatever comes over a connection from before the relay had
// a state with RZ-CP-004, or 503, and ends the connection: the Node then tries
// another address, or this one again. Any other answer, such as that the Node shows
// no certificate, could have it give up its identity.
func beforeItsState(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if e, ok := req.Context().Value(earlyKey{}).(*early); !ok || !e.set.Load() {
			next.ServeHTTP(w, req)
			return
		}
		controlstream.Refuse(w, req, errcode.Wrap(controlstream.CodeNoLeader, errNoState), http.StatusServiceUnavailable)
	})
}

// errNoState says why a relay serves no Node yet.
var errNoState = errors.New("this relay has no state of its Clusters yet")
