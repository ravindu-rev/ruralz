// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/api/openapi"
	"github.com/ravindu-rev/ruralz/internal/adminauth"
	"github.com/ravindu-rev/ruralz/internal/buildinfo"
	"github.com/ravindu-rev/ruralz/internal/cgroup"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/conversion"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/control/regional"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/control/rest"
	"github.com/ravindu-rev/ruralz/internal/control/revocation"
	"github.com/ravindu-rev/ruralz/internal/control/rollout"
	"github.com/ravindu-rev/ruralz/internal/control/signer"
	"github.com/ravindu-rev/ruralz/internal/control/stream"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/postgres"
	"github.com/ravindu-rev/ruralz/internal/controlstore/raft"
	"github.com/ravindu-rev/ruralz/internal/fdlimit"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/portlimit"
	"github.com/ravindu-rev/ruralz/internal/sdnotify"
	"github.com/ravindu-rev/ruralz/internal/telemetry"
	"github.com/ravindu-rev/ruralz/internal/telemetry/auditexport"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// Process-log components.
const (
	componentControl = "control"
	componentStore   = "controlstore"
	componentAdmin   = "admin"
	componentAPI     = "api"
	componentCRD     = "crd"
	componentKube    = "kube"
	// componentConversion logs the conversion webhook and what names it in
	// the definitions of the Kubernetes cluster.
	componentConversion = "conversion"
	// componentWatchdog logs parts that stopped answering the service
	// manager's watchdog.
	componentWatchdog = "watchdog"
)

// stopBound bounds, as the replica stops, how long the requests in flight on
// 8090 and 8091 have to end, and how long everything else has after them
// (target).
const stopBound = 5 * time.Second

// replica is one running Ruralz Control replica or, on the data directory of one,
// a regional relay (regional.go).
type replica struct {
	o   Options
	s   settings
	clk clock.Clock
	rt  *telemetry.Runtime
	log *slog.Logger
	// role is what the data directory belongs to, a replica or a relay.
	role controlstore.Role

	dir       replicadir.Dir
	id        string
	advertise string
	host      string
	joinPeer  string
	// version is the release the Control Store knows this replica by.
	version string

	// start is the configuration the replica started with; cfg is the
	// one it applies now.
	start *config.Config
	cfg   atomic.Pointer[config.Config]

	store controlstore.Replica
	// fed is the store of a relay, which a replica feeds; nil on a replica.
	fed *regional.Store
	ca  *pki.Authority
	// What a replica has beside that and a relay has not, nil there: the keys of
	// the deployment, hub, which serves the regional relays, joiner, which takes in
	// the replicas and the relays that join, and what the REST API serves.
	keys     *keys.Custodian
	hub      *regional.Hub
	joiner   *join.Joiner
	access   *access.Directory
	backups  *backup.Service
	rest     *rest.Server
	exporter *auditexport.Exporter

	auth     *adminauth.Authenticator
	creds    *credentials
	notifier *sdnotify.Notifier
	met      metrics
	services []service
	// revocations are the revocation feeds, nodes enrolls and revokes the
	// Nodes, live is what they report and serving says why this replica would
	// not keep a stream of one now, all three the Control Stream's,
	// sources is what turns Git and the other sources into Revisions,
	// definitions has the definitions of the Kubernetes cluster name the
	// conversion webhook, nil in a build that converts nothing, and rollouts
	// is the engine that runs Rollouts, both while this replica leads.
	revocations *revocation.Service
	nodes       *stream.Service
	live        fleet.Live
	serving     func() error
	sources     sources
	definitions *conversion.Keeper
	rollouts    *rollout.Engine
	// first marks the first serve of an empty data directory, under the
	// postgres driver one that never loaded the Control Store.
	first bool

	// api is the server of 8090, nil on a relay.
	api, stream, admin *http.Server
	// lns are the listeners of these, by their ports.
	lns map[int]net.Listener
	// webhook is 8093, nil on a replica that serves no conversion webhook.
	webhook *webhook
	// adminTLS is 9902's TLS configuration, nil for cleartext.
	adminTLS *tls.Config

	// retirement ends the deployment once a restored one replaced it.
	retirement *retirement
	// up is set, and begun closed, once the replica can read its Control Store
	// and serves from it (begin). Until then 8090 answers that it is not loaded
	// and 8091 ends every handshake, or on a relay refuses every call, and so do
	// the handlers of what other replicas ask, which the store may call while it
	// opens.
	up       atomic.Bool
	begun    chan struct{}
	bound    atomic.Bool
	draining atomic.Bool
	// failed receives the error that stops a serving replica: a halt, a server
	// that ended or a part that panicked. panicked is closed at the first panic,
	// also at one while the replica stops.
	failed    chan error
	panicked  chan struct{}
	panicOnce sync.Once

	// reloadKick and renewKick wake the reload and renewal loops. recordKick wakes
	// the reload loop of a relay once the relay's record changed.
	reloadKick chan struct{}
	renewKick  chan struct{}
	recordKick chan struct{}
	// pendingAudit is the digest of this replica's newest configuration
	// application not audited yet (guarded by mu).
	mu           sync.Mutex
	pendingAudit string
	// kube is the client kubeClient made (guarded by kubeMu).
	kubeMu sync.Mutex
	kube   *kube.Client

	ctx    context.Context
	cancel context.CancelFunc
	// wg is the parts of the replica, which run starts.
	wg goroutine.Group
}

// start brings a replica, or a regional relay, up to serving: settings, process
// configuration, data directory, telemetry, listeners, Control Store, keys, CAs
// and the HTTP servers. A Control Store that cannot be read yet, as in a database
// that does not answer, or on a relay that no replica fed yet, holds no start up:
// the replica then serves from it, by begin, once it loaded. On error everything
// started is stopped.
func start(ctx context.Context, o Options, stdout io.Writer) (*replica, error) {
	// No option of the OpenTelemetry SDK comes from the environment
	// (ADR-0018), and its constructors run below.
	telemetry.ScrubOTELEnvironment()
	s, err := loadSettings(o.getenv())
	if err != nil {
		return nil, err
	}
	dir := replicadir.Dir{Root: s.dataDir}
	role, err := roleOf(dir, o)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(s.configFile)
	if err != nil {
		return nil, refuse("%s: %w", EnvConfig, err)
	}
	cfg, err := readConfig(ctx, o, role, data, s.configFile)
	if err != nil {
		return nil, refuse("%w", err)
	}
	r := &replica{
		o: o, s: s, clk: o.clock(), role: role, dir: dir, start: cfg,
		log: slog.New(slog.DiscardHandler), lns: map[int]net.Listener{}, retirement: newRetirement(), begun: make(chan struct{}),
		failed: make(chan error, 1), panicked: make(chan struct{}),
		reloadKick: make(chan struct{}, 1), renewKick: make(chan struct{}, 1), recordKick: make(chan struct{}, 1),
	}
	r.cfg.Store(cfg)
	r.ctx, r.cancel = context.WithCancel(context.WithoutCancel(ctx))
	started := false
	defer func() {
		if !started {
			r.abort(ctx)
		}
	}()
	first, err := r.identity()
	if err != nil {
		return nil, err
	}
	r.first = first
	// One that cannot be read refuses the start, whether or not the Control
	// Store, which says what it is about, can be read by then.
	if _, _, err := r.heldRetirement(); err != nil {
		return nil, refuse("%w", err)
	}
	// Under the postgres driver only the Control Store tells whether there is
	// a deployment to set up, so begin checks it there.
	if first && !r.onPostgres() {
		if err := r.checkBootstrapCredential(); err != nil {
			return nil, err
		}
	}
	if r.rt, err = telemetry.New(telemetry.Options{ //nolint:contextcheck // the runtime's workers run on their own contexts until Shutdown, past the start.
		Service: telemetry.ServiceControl, Relay: r.isRelay(), NodeID: r.id, Version: buildinfo.Get().Version, Stdout: stdout, Level: s.level, Clock: r.clk,
	}); err != nil {
		return nil, refuse("telemetry: %w", err)
	}
	r.log = r.rt.Logger(componentControl)
	r.run("telemetry", func() { _ = r.rt.Run(r.ctx) })
	files, setMemoryLimit := o.memory()
	cgroup.SetGoLimit(ctx, r.log, files, o.getenv(), setMemoryLimit)
	fdlimit.Check(ctx, r.log, o.fileLimit, r.filesNeeded())
	watchdog := r.openNotifier(ctx)
	if err := r.applyTelemetry(ctx, cfg); err != nil {
		return nil, err
	}
	if r.met, err = newMetrics(r.rt.Meter(), r.ports()); err != nil {
		return nil, err
	}
	if err := r.met.setDigest(cfg.Digest); err != nil {
		return nil, err
	}
	if err := r.met.watchRetirement(&r.retirement.over); err != nil {
		return nil, err
	}
	if r.auth, err = adminauth.New(s.admin, adminauth.Options{Logger: r.rt.Logger(componentAdmin)}); err != nil {
		return nil, refuse("admin credentials: %w", err)
	}
	open := r.open
	if r.isRelay() {
		open = r.openRelay
	}
	if err := open(ctx); err != nil {
		return nil, err
	}
	if err := r.serveHTTP(); err != nil { //nolint:contextcheck // each handshake of the servers has a context of its own.
		return nil, err
	}
	r.run("process configuration", func() { r.reloadLoop(r.ctx) })
	loading := errors.Is(r.store.View(func(controlstore.View) {}), controlstore.ErrLoading)
	switch {
	case loading && r.isRelay():
		r.log.InfoContext(ctx, "regional relay waits for the state of its Clusters", slog.String(catalog.KeyServerID, r.id), slog.String(catalog.KeyAddress, r.advertise))
	case loading:
		r.log.InfoContext(ctx, "replica waits for its Control Store", slog.String(catalog.KeyServerID, r.id), slog.String(catalog.KeyAddress, r.advertise))
	default:
		if err := r.begin(ctx); err != nil {
			return nil, err
		}
	}
	if err := r.notifyReady(ctx, watchdog); err != nil {
		return nil, err
	}
	started = true
	return r, nil
}

// open opens what a replica has: the ports, the Control Store, the keys, the CAs,
// and what the REST API and the services serve of them.
func (r *replica) open(ctx context.Context) error {
	if err := r.met.ofReplica(); err != nil {
		return err
	}
	cfg := r.start
	kek, err := keys.LoadKEK(cfg.KeyEncryptionKeyFile)
	if err != nil {
		return refuse("keyEncryptionKeyFile: %w", err)
	}
	var previous *keys.KEK
	if cfg.PreviousKeyEncryptionKeyFile != "" {
		if previous, err = keys.LoadKEK(cfg.PreviousKeyEncryptionKeyFile); err != nil {
			return refuse("previousKeyEncryptionKeyFile: %w", err)
		}
	}
	external, err := signer.Open(ctx, cfg.Signer)
	if err != nil {
		return refuse("signer: %w", err)
	}
	r.webhook = r.newWebhook()
	if r.creds, err = loadCredentials(r.dir, cfg, r.webhook.host(), apiNames(r.advertise)...); err != nil {
		return refuse("%w", err)
	}
	peerLn, err := r.bind(ctx)
	if err != nil {
		return err
	}
	r.serveWebhook()
	if err := r.openStore(peerLn, kek, previous); err != nil {
		return err
	}
	if r.keys, err = keys.New(keys.Options{
		Store: r.store, KEK: kek, PreviousKEK: previous, External: external, ServerCA: r.serverCAFingerprint,
		Clock: r.clk, Logger: r.rt.Logger(componentControl),
	}); err != nil {
		return err
	}
	r.ca = pki.New(r.store, r.keys, r.clk, r.id)
	r.joiner = join.New(r.store, leadership{r.store}, r.ca, r.clk, r.joins()...)
	r.access = access.New(access.Options{Store: r.store, Sealer: r.keys, Clock: r.clk, Iterations: r.o.PasswordIterations})
	if r.exporter, err = auditExporter(cfg, r.id); err != nil {
		return refuse("%w", err)
	}
	r.backups = backup.NewService(backup.ServiceOptions{
		Store: r.store, Signer: r.keys.Signer, Clock: r.clk,
		Recipients: func() ([]backup.Recipient, error) { return backup.LoadRecipients(r.cfg.Load().Backup.RecipientFiles) },
	})
	if r.services, err = r.buildServices(); err != nil {
		return err
	}
	if r.rest, err = rest.New(rest.Options{
		Store: r.store, Access: r.access, Joiner: r.joiner, Meter: r.rt.Meter(), Tracer: r.rt.Tracer(), Clock: r.clk,
		Logger: r.rt.Logger(componentAPI), Advertise: r.advertise, OpenAPI: openapi.Document(), Backups: r.backups,
		Trust:       rest.Trust{Keys: r.keys, PluginTrustPolicy: func() json.RawMessage { return r.cfg.Load().PluginTrustPolicy }},
		Revocations: r.revocations, GitOps: r.gitOps(), Rollouts: r.rollouts, Nodes: r.nodes, Live: r.live, Loaded: r.up.Load,
	}); err != nil {
		return err
	}
	r.run("forwarded requests", func() { r.rest.Run(r.ctx) })
	r.queueConfigAudit(cfg.Digest)
	return nil
}

// begin has the replica serve from its Control Store, which can be read: at
// the end of start, or, where it loaded only later, from serve. A replica
// whose deployment is retired closes 8090 and 8091 first.
func (r *replica) begin(ctx context.Context) error {
	retired, err := r.retiredAtStart()
	if err != nil {
		return refuse("%w", err)
	}
	if r.onPostgres() {
		isNew, err := r.newDeployment()
		if err != nil {
			return refuse("%w", err)
		}
		if isNew {
			if err := r.checkBootstrapCredential(); err != nil {
				return err
			}
		}
	}
	r.creds.refreshPools(r.ca)
	if retired {
		r.endService(ctx)
	}
	r.up.Store(true)
	if !r.isRelay() {
		r.run("leader work", func() { r.leaderLoop(r.ctx) })
		r.run("bootstrap credential", func() { r.watchBootstrapCredential(r.ctx) })
	}
	r.run("certificate renewal", func() { r.renewLoop(r.ctx) })
	r.run("retirement", func() { r.watchRetirement(r.ctx) })
	r.startServices()
	close(r.begun)
	if r.isRelay() {
		r.log.InfoContext(ctx, "regional relay started", slog.String(catalog.KeyServerID, r.id), slog.String(catalog.KeyAddress, r.advertise))
		return nil
	}
	r.log.InfoContext(ctx, "replica started",
		slog.String(catalog.KeyServerID, r.id), slog.String(catalog.KeyAddress, r.advertise), slog.Bool(catalog.KeyFirstServe, r.first))
	return nil
}

// identity reads or creates the replica's server ID and advertised
// address, and reports whether this is the first serve of an empty data
// directory: no join and no peer certificate (docs/architecture/04-control-plane-and-gitops.md
// "Certificates and replica join"). The first serve needs
// RURALZ_ADVERTISE and generates the server ID; later serves read both
// from the data directory, whose peer certificate must name them, and a
// RURALZ_ADVERTISE naming another address refuses the start. So does an
// unfinished restore, whose directory is neither empty nor a replica's, and
// a directory that a join left incomplete, or that lost its Control Store or
// its server ID: serving it would start another deployment. The directory of a
// replica under the other driver is refused too, as a deployment changes its
// driver only by a backup and a restore. A regional relay is never a first serve:
// its join gave it all that it starts with (relayIdentity).
func (r *replica) identity() (bool, error) {
	if err := os.MkdirAll(r.dir.Root, nodedir.DirPerm); err != nil {
		return false, refuse("%s: %w", EnvDataDir, err)
	}
	if restoring, err := r.dir.UnfinishedRestore(); err != nil {
		return false, refuse("%w", err)
	} else if restoring {
		return false, refuse("%s holds %s, the online key of an unfinished restore: complete it with ruralz control restore", r.dir.Root, replicadir.PreparedKeyFile)
	}
	id, hasID, err := r.dir.ServerID()
	if err != nil {
		return false, refuse("%w", err)
	}
	if r.isRelay() {
		return false, r.relayIdentity(id, hasID)
	}
	if r.onPostgres() {
		return r.identityOnPostgres(id, hasID)
	}
	if other, err := postgres.HasMarker(r.dir.Root); err != nil {
		return false, refuse("%w", err)
	} else if other {
		return false, refuse("%s belongs to a replica whose Control Store is in PostgreSQL: %s", r.dir.Root, changeDriver)
	}
	hasStore, err := r.dir.HasControlStore()
	if err != nil {
		return false, refuse("%w", err)
	}
	joinPeer, joined, err := r.dir.JoinPeer()
	if err != nil {
		return false, refuse("%w", err)
	}
	chain, err := r.dir.Chain(replicadir.Peer)
	hasCert := err == nil
	if err != nil && !errors.Is(err, replicadir.ErrNoCertificate) {
		return false, refuse("%w", err)
	}
	if !hasID {
		if hasStore || joined || hasCert {
			return false, refuse("%s holds a Control Store or a join but no %s", r.dir.Root, replicadir.ServerIDFile)
		}
		return true, r.newIdentity()
	}
	if err := r.heldIdentity(id, "the address this data directory's peer certificate names"); err != nil {
		return false, err
	}
	if joined {
		r.joinPeer = joinPeer
	}
	switch {
	case hasCert:
		if err := checkPeerLeaf(chain[0], id, r.host); err != nil {
			return false, refuse("the peer certificate in %s: %w", r.dir.Root, err)
		}
		if !hasStore && !joined {
			return false, refuse("%s holds a peer certificate but no Control Store", r.dir.Root)
		}
		return false, nil
	case joined:
		return false, refuse("%s holds a join but no peer certificate", r.dir.Root)
	}
	// A first serve that stopped before it issued its own peer certificate,
	// whether or not its Control Store was written, starts again as one: no
	// replica can have joined it, which openStore checks.
	return true, nil
}

// newIdentity gives an empty data directory a new server ID and the address of
// RURALZ_ADVERTISE, which it takes.
func (r *replica) newIdentity() error {
	if r.s.advertise == "" {
		return refuse("%s is required on the first serve of an empty data directory: this replica's peer address, HOST:%d", EnvAdvertise, PortPeer)
	}
	host, err := pki.CheckAdvertise(r.s.advertise)
	if err != nil {
		return refuse("%s: %w", EnvAdvertise, err)
	}
	u, err := ulid.New(r.clk.Now(), rand.Reader)
	if err != nil {
		return err
	}
	if err := r.dir.Init(u.String(), r.s.advertise); err != nil {
		return refuse("%w", err)
	}
	r.id, r.advertise, r.host = u.String(), r.s.advertise, host
	return nil
}

// heldIdentity takes the server ID id and the address of the data directory,
// which is what the refusal of another RURALZ_ADVERTISE calls it.
func (r *replica) heldIdentity(id, called string) error {
	advertise, ok, err := r.dir.Advertise()
	if err != nil || !ok {
		return refuse("%s holds a server ID but no advertised address: %v", r.dir.Root, err)
	}
	if r.s.advertise != "" && r.s.advertise != advertise {
		return refuse("%s %s is not %s, %s", EnvAdvertise, r.s.advertise, advertise, called)
	}
	host, err := pki.CheckAdvertise(advertise)
	if err != nil {
		return refuse("%s: %w", replicadir.AdvertiseFile, err)
	}
	r.id, r.advertise, r.host = id, advertise, host
	return nil
}

// ports returns the ports that the replica opens, beside 8093 for a conversion
// webhook. Under the postgres driver, whose replicas meet in the database, 8092
// is for regional relays alone, which dial it and have none themselves.
func (r *replica) ports() []int {
	if r.isRelay() {
		return []int{PortStream, PortAdmin}
	}
	return []int{PortAPI, PortStream, PortPeer, PortAdmin}
}

// bind binds the ports, each within its limits, and returns the 8092
// listener, which the Control Store serves, nil on a relay.
func (r *replica) bind(ctx context.Context) (net.Listener, error) {
	ports := r.ports()
	if r.webhook != nil {
		ports = append(ports, PortWebhook)
	}
	var peer net.Listener
	bound := map[int]*portlimit.Listener{}
	fail := func(err error) (net.Listener, error) {
		if peer != nil {
			_ = peer.Close()
		}
		return nil, err
	}
	for _, port := range ports {
		raw, err := r.o.listen(ctx, port, r.s.loopback)
		if err != nil {
			return fail(refuse("bind port %d: %w", port, err))
		}
		ln := r.guard(port, raw)
		bound[port] = ln
		switch port {
		case PortPeer:
			peer = ln
		case PortWebhook:
			r.webhook.ln = ln
		default:
			r.lns[port] = ln
		}
	}
	if err := r.met.watchConnections(bound); err != nil {
		return fail(err)
	}
	return peer, nil
}

// openStore opens the Control Store with the driver controlStore.driver
// names: over the 8092 listener peer, or in a database, where kek, or the one
// it replaces, seals what the replicas tell each other, and where peer is for
// regional relays alone.
func (r *replica) openStore(peer net.Listener, kek, previous *keys.KEK) error {
	var err error
	if r.onPostgres() {
		r.store, err = r.openPostgres(peer, kek, previous)
	} else {
		r.store, err = r.openRaft(peer)
	}
	if err != nil {
		return err
	}
	if r.o.store != nil {
		r.store = r.o.store(r.store)
	}
	r.run("Control Store", func() { r.store.Run(r.ctx) })
	if r.first && !r.onPostgres() {
		if err := r.checkAlone(); err != nil {
			return err
		}
	}
	r.hub = regional.NewHub(regional.HubConfig{Store: r.store, Logger: r.rt.Logger(componentStore)})
	if err := r.met.watchRelays(r.hub.Relays, func() int64 { return regional.Silent(r.store, r.clk.Now()) }); err != nil {
		return err
	}
	return r.met.watchStore(r.store)
}

// openRaft opens the Control Store that the replicas keep over Raft.
func (r *replica) openRaft(peer net.Listener) (controlstore.Replica, error) {
	cfg := r.cfg.Load()
	rc := raft.Config{
		DataDir: r.dir.Root, ServerID: controlstore.ServerID(r.id), Address: r.advertise, Listener: peer, TLS: r.creds.peerSource(),
		Bootstrap: r.first, BinaryVersion: buildinfo.Get().Version, Clock: r.clk, Logger: r.rt.Logger(componentStore),
		AuditRetention:     time.Duration(cfg.AuditRetentionDays()) * 24 * time.Hour,
		TimedSoak:          time.Duration(cfg.ControlStore.FinalizeAfter),
		TimedFinalizeAudit: r.finalizeAudit,
		ConfigDigest:       func() string { return r.cfg.Load().Digest },
		JoinHandler:        r.serveJoin, RelayHandlers: r.relayHandlers(), ClusterOf: regional.ClusterOf,
		ForwardHandler: r.serveForwarded, StatusHandler: r.handleStatus, OnHalt: r.halted,
	}
	if r.joinPeer != "" {
		rc.Peers = []string{r.joinPeer}
	}
	if r.o.Raft != nil {
		r.o.Raft(&rc)
	}
	r.version = rc.BinaryVersion
	if !r.o.Embedded {
		if err := raft.InstallMetricSink(raft.NewMetricSink(r.met.commit)); err != nil {
			return nil, err
		}
	}
	store, err := raft.Open(rc)
	if err != nil {
		if isHalt(err) || errors.Is(err, controlstore.ErrInvalid) {
			return nil, refuse("the Control Store: %w", err)
		}
		return nil, fmt.Errorf("the Control Store: %w", err)
	}
	return store, nil
}

// serveJoin serves whoever joins the deployment on 8092.
func (r *replica) serveJoin(ctx context.Context, c *controlstore.PeerConn) {
	if c.Certificate == nil && portlimit.Uncertified(c.Conn) != nil {
		return
	}
	if r.up.Load() && !r.retirement.over.Load() {
		r.joiner.Serve(ctx, c, c.RemoteAddr().String())
	}
}

// relayHandlers serve what a regional relay opens on 8092. A build that serves no
// relays refuses it.
func (r *replica) relayHandlers() map[controlstore.Class]controlstore.Handler {
	serve := r.serveRelay
	if !r.servesRelays() {
		serve = func(ctx context.Context, c *controlstore.PeerConn) {
			r.log.WarnContext(ctx, "8092 connection refused", slog.String(catalog.KeyServerID, string(c.Peer.ServerID)),
				slog.String(catalog.KeyReason, fmt.Sprintf("class %s for a regional relay is %s", c.Class, controlstore.RelayMilestone().Tag())))
		}
	}
	out := map[controlstore.Class]controlstore.Handler{}
	for _, class := range regional.Classes() {
		out[class] = serve
	}
	return out
}

// serveRelay serves a connection of a regional relay. A retired replica does so
// too: its relays then learn that the deployment is over.
func (r *replica) serveRelay(ctx context.Context, c *controlstore.PeerConn) {
	if r.up.Load() {
		r.hub.Serve(ctx, c)
	}
}

// servesRelays reports whether this build serves regional relays.
func (r *replica) servesRelays() bool { return r.o.serving().Serves(controlstore.RelayMilestone()) }

// serveForwarded serves, on the leader, the requests of the REST API that
// another replica forwards.
func (r *replica) serveForwarded(ctx context.Context, c *controlstore.PeerConn) {
	if r.up.Load() && !r.retirement.over.Load() {
		r.rest.ForwardHandler()(ctx, c)
	}
}

// halted stops the replica, whose Control Store halted.
func (r *replica) halted(h *controlstore.HaltError) { r.failWith(h) }

// isHalt reports whether err is a *controlstore.HaltError.
func isHalt(err error) bool {
	var h *controlstore.HaltError
	return errors.As(err, &h)
}

// checkAlone refuses a first serve over a Control Store that names other
// replicas: the replica then lost its peer certificate, without which it
// reaches none of them, and joins again on an empty data directory.
func (r *replica) checkAlone() error {
	alone := true
	if err := r.store.View(func(v controlstore.View) {
		alone = len(v.Pending()) == 0
		for _, m := range v.Members() {
			alone = alone && string(m.ServerID) == r.id
		}
	}); err != nil {
		return err
	}
	if !alone {
		return refuse("%s holds a Control Store with other replicas but no peer certificate", r.dir.Root)
	}
	return nil
}

// joins says who joins the deployment: replicas, but under the postgres driver,
// where the database and the key-encryption key admit one, and regional relays,
// in a build that serves them.
func (r *replica) joins() []join.Option {
	var who []join.Option
	if r.onPostgres() {
		who = append(who, join.WithoutReplicas())
	}
	if r.servesRelays() {
		who = append(who, join.WithRelays(r.store.SendStatus))
	}
	return who
}

// finalizeAudit is the audit entry of a version advance the timed soak
// commits.
func (r *replica) finalizeAudit(st controlstore.FinalizeStatus) []byte {
	b, err := audit.Entry{
		Time: r.clk.Now(), Actor: audit.Actor{Kind: audit.ActorSystem, Name: r.id}, Action: audit.ActionFinalized,
		Target: "control store version " + st.Target.String(), Result: audit.ResultSuccess,
	}.Encode()
	if err != nil {
		r.log.Error("finalize audit entry", slog.String(catalog.KeyError, err.Error()))
		return nil
	}
	return b
}

// serverCAFingerprint returns the 8091 server CA's fingerprint, which
// anchor sets must name.
func (r *replica) serverCAFingerprint() (string, bool) {
	ca, err := r.ca.CA(pki.KindServer)
	if err != nil {
		return "", false
	}
	return pki.Fingerprint(ca), true
}

// leadership adapts the Control Store to join.Leadership.
type leadership struct{ s controlstore.Replica }

// Leads reports whether this replica leads past its Barrier, so it may
// propose.
func (l leadership) Leads() bool { return l.s.LeaderInfo() == 1 }

// LeaderAddress returns the leader's peer address.
func (l leadership) LeaderAddress() string {
	_, addr := l.s.Leader()
	return addr
}

// serve runs until a stop signal, the end of ctx or a failure, and
// returns the exit code. SIGHUP reloads the process configuration. A replica
// whose start found a Control Store that was not loaded begins once it is.
func (r *replica) serve(ctx context.Context, sigs <-chan os.Signal) int {
	var loaded <-chan struct{}
	if !r.up.Load() {
		loaded = r.store.Ready()
	}
	for {
		select {
		case <-loaded:
			loaded = nil
			var err error
			// A panic here stops the replica in order, as one of its parts does.
			r.guarded("start", func() { err = r.begin(ctx) })
			if err != nil {
				return r.fail(ctx, err)
			}
		case s := <-sigs:
			if !isStop(s) {
				wake(r.reloadKick)
				continue
			}
			return r.stop(ctx, sigs, ExitOK)
		case <-ctx.Done():
			return r.stop(ctx, nil, ExitOK)
		case err := <-r.failed:
			return r.fail(ctx, err)
		}
	}
}

// fail stops a replica that cannot go on because of err, and returns its exit
// code. One whose Control Store halts before the replica began to serve from
// it never started, as one whose start meets the halt: ExitRefused.
func (r *replica) fail(ctx context.Context, err error) int {
	r.log.ErrorContext(ctx, "replica failed", slog.String(catalog.KeyError, err.Error()))
	r.deliver(ctx, "STATUS=", r.notifier.Failed)
	code := exitOf(err)
	if isHalt(err) && !r.up.Load() {
		code = ExitRefused
	}
	return r.stop(ctx, nil, code)
}

// stop drains the replica: /readyz fails at once, a leader transfers
// leadership for up to the transfer wait, which a second SIGTERM or
// SIGINT cuts short, then the listeners close and telemetry flushes. The
// Control Store serves until the requests in flight ended, as the leader may
// have to answer one that this replica forwarded, such as the one that removed
// this replica. Only a stop that was asked for sends STOPPING=1: a replica that
// failed keeps its STATUS=, and the service manager restarts it. A part or a
// step that panics meanwhile makes the code ExitFailure.
func (r *replica) stop(parent context.Context, sigs <-chan os.Signal, code int) int {
	r.draining.Store(true)
	// The Nodes go to other replicas at once, not after the transfer.
	r.drainServices()
	r.log.InfoContext(parent, "replica stopping")
	if code == ExitOK {
		r.deliver(parent, "STOPPING=1", r.notifier.Stopping)
	}
	r.guarded("Control Store", func() {
		ctx, release := r.stopContext(parent, sigs)
		defer release()
		if err := r.store.StepDown(ctx); err != nil && !errors.Is(err, context.Canceled) {
			r.log.WarnContext(ctx, "leadership transfer at shutdown failed", slog.String(catalog.KeyError, err.Error()))
		}
	})
	r.guarded("HTTP servers", func() {
		bounded, cancel := context.WithTimeout(context.WithoutCancel(parent), stopBound)
		defer cancel()
		closeServers(bounded, r.api, r.stream)
	})
	r.abort(parent)
	if r.faulted() {
		return ExitFailure
	}
	return code
}

// closeServers closes the listeners of srvs, whose requests in flight have
// until the end of ctx to end.
func closeServers(ctx context.Context, srvs ...*http.Server) {
	var closing goroutine.Group
	for _, srv := range srvs {
		if srv == nil {
			continue
		}
		closing.Go(func() {
			if err := srv.Shutdown(ctx); errors.Is(err, context.DeadlineExceeded) {
				_ = srv.Close()
			}
		})
	}
	closing.Wait()
}

// stopContext returns the context of a stop's leadership transfer, which
// outlives parent and which a further SIGTERM or SIGINT on sigs cancels;
// release stops watching and cancels it.
func (r *replica) stopContext(parent context.Context, sigs <-chan os.Signal) (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	if sigs == nil {
		return ctx, cancel
	}
	done := make(chan struct{})
	var watch goroutine.Group
	watch.Go(func() {
		for {
			select {
			case s := <-sigs:
				if isStop(s) {
					r.log.InfoContext(ctx, "second stop signal: skipping the leadership transfer wait")
					cancel()
					return
				}
			case <-done:
				return
			}
		}
	})
	return ctx, func() {
		defer cancel()
		close(done)
		watch.Wait()
	}
}

// abort stops everything started, in reverse order, within stopBound
// even when ctx has ended; it is idempotent. The loops end with the
// replica's context and the servers with Shutdown before the wait for
// their goroutines, the conversion webhook last, as the Kubernetes API server
// may still call it, and the Control Store after all that reads it. A step that
// panics keeps none of the others from running, but the last, which stops the
// log that tells of it, panics in the caller.
func (r *replica) abort(ctx context.Context) {
	if r.cancel != nil {
		r.cancel()
	}
	sctx, scancel := context.WithTimeout(context.WithoutCancel(ctx), stopBound)
	defer scancel()
	r.guarded("HTTP servers", func() { closeServers(sctx, r.api, r.stream, r.admin) })
	for _, ln := range r.lns {
		r.guarded("HTTP servers", func() { _ = ln.Close() })
	}
	r.guarded(componentConversion, func() { r.webhook.shutdown(sctx) })
	r.guarded("parts", func() { r.awaitParts(ctx) })
	if r.rest != nil {
		r.guarded("forwarded requests", r.rest.Close)
	}
	if r.exporter != nil {
		r.guarded("audit export", func() { _ = r.exporter.Close() })
	}
	if r.store != nil {
		r.guarded("Control Store", func() {
			if err := r.store.Shutdown(sctx); err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, controlstore.ErrClosed) {
				r.log.WarnContext(sctx, "Control Store shutdown", slog.String(catalog.KeyError, err.Error()))
			}
		})
	}
	if r.rt != nil {
		_ = r.rt.Shutdown(sctx)
	}
}

// digestOf returns sha256: and the hex SHA-256 of b.
func digestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// wake wakes a loop without blocking.
func wake(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}
