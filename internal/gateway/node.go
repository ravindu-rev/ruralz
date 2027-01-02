// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime"
	"slices"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/adminauth"
	"github.com/ravindu-rev/ruralz/internal/buildinfo"
	"github.com/ravindu-rev/ruralz/internal/cel"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/subst"
	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/checks"
	"github.com/ravindu-rev/ruralz/internal/gateway/admin"
	"github.com/ravindu-rev/ruralz/internal/gateway/admission"
	"github.com/ravindu-rev/ruralz/internal/gateway/artifact"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/compile"
	"github.com/ravindu-rev/ruralz/internal/gateway/composition"
	"github.com/ravindu-rev/ruralz/internal/gateway/device"
	"github.com/ravindu-rev/ruralz/internal/gateway/drain"
	"github.com/ravindu-rev/ruralz/internal/gateway/eventsource"
	"github.com/ravindu-rev/ruralz/internal/gateway/exchange"
	"github.com/ravindu-rev/ruralz/internal/gateway/executor"
	"github.com/ravindu-rev/ruralz/internal/gateway/graphql"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler"
	"github.com/ravindu-rev/ruralz/internal/gateway/handover"
	"github.com/ravindu-rev/ruralz/internal/gateway/listener"
	"github.com/ravindu-rev/ruralz/internal/gateway/lkg"
	"github.com/ravindu-rev/ruralz/internal/gateway/readiness"
	"github.com/ravindu-rev/ruralz/internal/gateway/reload"
	"github.com/ravindu-rev/ruralz/internal/gateway/replay"
	"github.com/ravindu-rev/ruralz/internal/gateway/retire"
	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/source"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/tap"
	"github.com/ravindu-rev/ruralz/internal/gateway/testmessage"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/forward"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/mirror"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/pluginhost"
	"github.com/ravindu-rev/ruralz/internal/revocation"
	"github.com/ravindu-rev/ruralz/internal/sdnotify"
	"github.com/ravindu-rev/ruralz/internal/secret/resolver"
	"github.com/ravindu-rev/ruralz/internal/secret/vault"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/manager"
	"github.com/ravindu-rev/ruralz/internal/statestore/memory"
	"github.com/ravindu-rev/ruralz/internal/statestore/redis"
	"github.com/ravindu-rev/ruralz/internal/telemetry"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// Process log components of the Node's parts.
const (
	componentNode        = "ruralzd"
	componentAdmin       = "admin"
	componentSecret      = "secret"
	componentFilter      = "filter"
	componentStateStore  = "statestore"
	componentComposition = "composition"
	componentGraphQL     = "graphql"
	componentRetire      = "retire"
	componentCompile     = "compile"
	componentHandler     = "handler"
	componentDevice      = "device"
	componentListener    = "listener"
	componentLKG         = "lkg"
	componentSource      = "source"
	componentReload      = "reload"
	componentDrain       = "drain"
	componentHandover    = "handover"
	componentWatchdog    = "watchdog"
	componentMirror      = "mirror"
	componentUpstream    = "upstream"
	componentEventSource = "event_source"
	componentRevocation  = "revocation"
	componentKube        = "kube"
	// In Control mode only.
	componentEnrollment    = "enrollment"
	componentControlStream = "control_stream"
	componentNodeCount     = "node_count"
)

// handoverSupported reports whether a process that finds a live lock
// holder runs the in-place handover: Linux only, since elsewhere
// SO_PEERCRED is missing and the holder refuses every peer; such a process
// exits 1 at once instead (internal/nodedir).
func handoverSupported() bool { return runtime.GOOS == "linux" }

// node is one running Node: its parts and the goroutines it owns.
type node struct {
	p       process
	clk     clock.Clock
	s       setting.Settings
	vars    subst.Source
	version string
	log     *slog.Logger
	rt      *telemetry.Runtime
	dir     *nodedir.Dir
	// stderr gets what the process log no longer takes: a panic after the
	// Drain's last step.
	stderr io.Writer
	// nodeID is the node.id of the data directory at start; id returns the
	// one the Node has now.
	nodeID ulid.ULID

	// successor is set for a process that found a live lock holder at
	// start: a handover's new process.
	successor bool
	// lock is the data-directory lock as the Drain releases it.
	lock *handover.Lock
	// hosts are the hosts every listener and the admin port bind: none
	// for every interface, LoopbackHosts under RURALZ_BIND_LOOPBACK, else
	// the process's own.
	hosts []string
	// kube is the API client of the Pod the Node runs in, which kubernetes
	// secretRefs and discovery share; without one, noKube says why.
	kube   *kube.Client
	noKube error

	// revocations is the Node's revocation list, nil for a Node in file mode
	// without RURALZ_REVOCATION_FILE; feed is the same list in Control mode,
	// which the Control Stream session feeds, and nil in file mode.
	revocations revocationList
	feed        *revocation.Feed

	// control is set in Control mode.
	control   *controlMode
	pipe      *pipeline.Pipeline
	res       *resolver.Resolver
	artifacts *artifact.Store
	filters   *filter.Registry
	plugins   *pluginhost.Engine // the Plugin host among the Components of filters
	stores    *manager.Manager
	ups       *upstream.Manager
	units     *admission.Units
	conns     *admission.ConnLimiter
	budget    *body.Budget
	graphs    *graphql.Engine // what the supergraphs of every Revision share
	streams   *stream.Registry
	retirer   *retire.Holder
	sources   *eventsource.Engine // the event sources of the active snapshot
	desk      *testmessage.Desk   // has their messages with RURALZ_TEST_MESSAGES=true, else nil
	mirrors   *mirror.Runner
	tracker   *readiness.Tracker
	devices   *device.Server // the connections of the MQTT listeners
	set       *listener.Set
	auth      *adminauth.Authenticator
	adminTLS  *tls.Config
	adminSrv  *admin.Server
	adminSock *reload.AdminSocket
	store     *lkg.Store
	watcher   configSource
	loader    *reload.Loader
	notifier  *sdnotify.Notifier
	interval  sdnotifyInterval
	drainer   *drain.Drainer

	// loops are the background goroutines: they end with loopCtx.
	loops   *supervisor
	loopCtx context.Context
	stop    context.CancelFunc
	// components are the Filter Components: they end at the Drain's
	// components step, once the last snapshot retired.
	components *supervisor
	stopComps  context.CancelFunc

	// recording is held by a recordAdmin, from reading the addresses of the
	// admin sockets to writing them.
	recording sync.Mutex

	mu sync.Mutex
	// holderSrv serves the handover socket while the process holds the
	// lock; successorRun is a successor's handover.
	holderSrv *handover.Holder
	succ      *handover.Successor
	// closers run in reverse order when the Node ends.
	closers []closer
}

// closer closes one part of the Node that the build opened.
type closer struct {
	part  string
	close func()
}

// sdnotifyInterval is the watchdog interval the service manager asks for
// in the environment, and why it has none. A handover successor without
// one runs its watchdog with its holder's interval once it takes the lock.
type sdnotifyInterval struct {
	env sdnotify.Env
	err error
}

// refusal is a start the Node refuses: its exit code and the message
// standard error and the process log get.
type refusal struct {
	code int
	err  error
}

// refuse returns a refusal with exit 2.
func refuse(format string, args ...any) *refusal {
	return &refusal{code: ExitUsage, err: fmt.Errorf(format, args...)}
}

// fail returns a refusal with exit 1.
func fail(format string, args ...any) *refusal {
	return &refusal{code: ExitRuntime, err: fmt.Errorf(format, args...)}
}

// start builds a Node from its settings and starts it, up to the boot: it
// returns the Node, or nil and the exit code after writing why to stderr.
func start(ctx context.Context, p process, clk clock.Clock, s setting.Settings, vars subst.Source, stdout, stderr io.Writer) (*node, int) {
	n := &node{p: p, clk: clk, s: s, vars: vars, version: buildinfo.Get().Version, stderr: stderr}
	if r := n.build(ctx, stdout); r != nil {
		_, _ = fmt.Fprintf(stderr, "ruralzd: %v\n", r.err)
		if n.log != nil {
			n.log.ErrorContext(ctx, "ruralzd refused to start", catalog.KeyError, r.err.Error(), "exit_code", r.code)
		}
		n.close(ctx)
		return nil, r.code
	}
	return n, ExitOK
}

// onClose adds f, which closes part, to what the Node runs when it ends, in
// reverse order.
func (n *node) onClose(part string, f func()) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.closers = append(n.closers, closer{part: part, close: f})
}

// close runs the closers, last added first, once, and reports whether each
// returned: one that panics keeps none of the others from closing.
func (n *node) close(ctx context.Context) bool {
	n.mu.Lock()
	cs := n.closers
	n.closers = nil
	n.mu.Unlock()
	closed := true
	for _, c := range slices.Backward(cs) {
		closed = n.end(ctx, c.part, c.close) && closed
	}
	if n.rt != nil {
		// Flush what the process logged; a Drain already did.
		closed = n.end(ctx, "telemetry", func() { _ = n.rt.Shutdown(context.WithoutCancel(ctx)) }) && closed
	}
	return closed
}

// end runs f, a step of the Node's end that stops part, on the goroutine that
// calls it, and reports whether f returned. A panic goes to the process log,
// which ends with the Drain, and to standard error.
func (n *node) end(ctx context.Context, part string, f func()) (returned bool) {
	defer goroutine.Catch(func(f goroutine.Fault) {
		if n.log != nil {
			logPanic(ctx, n.log, part, f)
		}
		_, _ = fmt.Fprintf(n.stderr, "ruralzd: %s: %v\n", part, f)
	})
	f()
	return true
}

// build constructs every part of the Node; on a refusal what it opened is
// left in the closers.
func (n *node) build(ctx context.Context, stdout io.Writer) *refusal {
	s, clk := n.s, n.clk
	dir, err := nodedir.Open(s.DataDir)
	if err != nil {
		return refuse("%s: %w", setting.EnvDataDir, err)
	}
	n.dir = dir
	n.nodeID, err = dir.NodeID(func() (ulid.ULID, error) { return ulid.New(clk.Now(), nil) })
	if err != nil {
		return refuse("%s: node.id: %w", setting.EnvDataDir, err)
	}
	n.rt, err = telemetry.New(telemetry.Options{ //nolint:contextcheck // the runtime's workers run on their own contexts until Shutdown, past the start.
		Service: telemetry.ServiceGateway, NodeID: n.nodeID.String(), Version: n.version,
		Stdout: stdout, Level: s.LogLevel.Slog(), Clock: clk,
	})
	if err != nil {
		return fail("telemetry: %w", err)
	}
	if n.p.libraryErrors {
		n.rt.RouteLibraryErrors()
	}
	n.log = n.rt.Logger(componentNode)
	info := buildinfo.Get()
	n.log.InfoContext(ctx, "ruralzd starting", "version", info.Version, "commit", info.Commit, "flavor", info.Flavor,
		catalog.KeyNodeID, n.nodeID.String(), "mode", s.Mode.String(), catalog.KeyPath, sourceName(s), "pid", n.p.pid)
	for _, name := range s.Unused {
		n.log.WarnContext(ctx, "process setting unused in this mode", "setting", name, "mode", s.Mode.String())
	}
	n.logTestMessages(ctx)
	n.limitMemory(ctx)
	if r := n.buildIdentity(ctx); r != nil {
		return r
	}
	if r := n.takeLock(ctx); r != nil {
		return r
	}
	return n.buildParts(ctx)
}

// buildIdentity reads the admin credentials and the secret root, each of
// which refuses start when unusable.
func (n *node) buildIdentity(ctx context.Context) *refusal {
	s := n.s
	var err error
	n.auth, err = adminauth.New(adminauth.Settings{
		TokenFile: s.AdminTokenFile, MetricsTokenFile: s.AdminMetricsTokenFile, TLSDir: s.AdminTLSDir,
	}, adminauth.Options{Logger: n.rt.Logger(componentAdmin), RequestID: admin.RequestID(n.rt.Tracer())})
	if err != nil {
		return refuse("admin credentials: %w", err)
	}
	if s.AdminTLSDir != "" {
		if n.adminTLS, err = tlsconf.Admin(s.AdminTLSDir); err != nil {
			return refuse("%s: %w", setting.EnvAdminTLSDir, err)
		}
	}
	protected := make([]resolver.Protected, 0, 6)
	for _, pp := range s.Protected() {
		protected = append(protected, resolver.Protected{Setting: pp.Setting, Path: pp.Path})
	}
	meter := n.rt.Meter()
	rcfg := resolver.Config{
		Root: s.SecretRoot, Protected: protected, LookupEnv: n.p.lookupEnv, Clock: n.clk,
		Logger: n.rt.Logger(componentSecret), RotationFailures: meter.Node().Config.SecretRotationFail, Status: n.rt,
	}
	n.kube, n.noKube = kube.NewInCluster(kube.Options{
		LookupEnv: n.p.lookupEnv, ServiceAccountDir: n.p.serviceAccountDir, Clock: n.clk, Logger: n.rt.Logger(componentKube),
	})
	if err := n.remoteProviders(&rcfg); err != nil {
		return refuse("%s: %w", setting.EnvVaultAddr, err)
	}
	n.res, err = resolver.NewResolver(rcfg)
	if err != nil {
		return refuse("%s: %w", setting.EnvSecretRoot, err)
	}
	switch {
	case len(n.p.hosts) > 0:
		n.hosts = n.p.hosts
	case s.BindLoopback:
		n.hosts = listener.LoopbackHosts(ctx)
	}
	return nil
}

// remoteProviders sets the remote secretRef providers of cfg
// (docs/architecture/08-security-and-identity.md "Secrets"): kubernetes
// on the in-cluster API client of the Pod the Node runs in, and vault on
// the client the RURALZ_VAULT_* settings configure. Outside a Pod, or
// without RURALZ_VAULT_ADDR, the provider is absent and its references
// fail RZ-CFG-026 with the reason; an in-cluster configuration that
// cannot be read is that reason too. A Vault client the settings cannot
// build is an error.
func (n *node) remoteProviders(cfg *resolver.Config) error {
	err := n.noKube
	if err == nil {
		var secrets *kube.Secrets
		if secrets, err = n.kube.Secrets(); err == nil {
			cfg.Kubernetes = secrets
		}
	}
	if err != nil && !errors.Is(err, kube.ErrNotInCluster) {
		cfg.KubernetesUnavailable = err
	}
	v := n.s.Vault
	if v == nil {
		return nil
	}
	vc, err := vault.New(vault.Config{
		Addr: v.Addr, AllowedPrefixes: v.AllowedPrefixes, Roots: v.Roots, Method: vault.Method(v.Auth), AuthPath: v.AuthPath, Role: v.Role,
		RoleIDFile: v.RoleIDFile, SecretIDFile: v.SecretIDFile, TokenFile: v.TokenFile,
		Clock: n.clk, Logger: n.rt.Logger(componentSecret),
	})
	if err != nil {
		return err
	}
	cfg.Vault = vc
	return nil
}

// upstreamOptions are what the Upstream manager takes of the Node. Its dials go
// through guard.
//
// Service discovery
// (docs/architecture/09-traffic-management-and-resilience.md) of type
// kubernetes watches EndpointSlices on the in-cluster API client of the Pod
// the Node runs in; without one, as outside a Pod, its Upstreams are empty
// and stale with the reason.
//
// The clients of message brokers sign in with what the registry of the
// auth.upstream-* Policies fetches, and name the Node to the broker. One that
// takes no more messages has the grace period of a retired snapshot to end
// (docs/architecture/07-multi-protocol.md "Connections to brokers"). dec decodes the
// bodies that the expressions of their messages read.
func (n *node) upstreamOptions(guard *egress.Guard, dec upstream.Decoder) upstream.Options {
	o := upstream.Options{
		Clock: n.clk, Guard: guard, Status: n.rt, Tracer: n.rt.Tracer(), Bodies: n.budget, Decoder: dec, EndpointSlicesUnavailable: n.noKube,
		Brokers: n.p.brokers, Credentials: n.credentials(), NodeID: func() string { return n.id().String() },
		Log: n.rt.Logger(componentUpstream), Grace: retire.DefaultGrace,
	}
	if n.p.roots != nil {
		o.CredentialTLS = tlsconf.Client(n.p.roots)
	}
	if n.kube != nil {
		slices, err := n.kube.EndpointSlices()
		if err != nil {
			o.EndpointSlicesUnavailable = err
		} else {
			o.EndpointSlices = slices
		}
	}
	return o
}

// takeLock takes the data-directory lock, or finds a live holder: then the
// process is a handover successor (Linux) or exits 1. The holder writes
// holder.json at once.
func (n *node) takeLock(ctx context.Context) *refusal {
	n.lock = handover.NewLock()
	nl, err := n.dir.TryLock()
	switch {
	case err == nil:
	case errors.Is(err, nodedir.ErrLocked) && handoverSupported():
		n.successor = true
		n.log.InfoContext(ctx, "a live process holds the data-directory lock: starting a handover", catalog.KeyPath, n.dir.Root())
		return nil
	default:
		return fail("%s: %w", setting.EnvDataDir, err)
	}
	if !n.lock.Take(nl) {
		return fail("%s: the data-directory lock could not be recorded", setting.EnvDataDir)
	}
	n.onClose("data-directory lock", func() { _ = n.lock.Release() })
	rec, err := nodedir.NewHolder(n.nodeID, n.version)
	if err != nil {
		n.log.WarnContext(ctx, "holder.json record incomplete", catalog.KeyError, err.Error())
	}
	if err := nl.WriteHolder(rec); err != nil {
		return fail("%s: holder.json: %w", setting.EnvDataDir, err)
	}
	return nil
}

// buildParts builds the Node-wide parts, the activation loader and the
// Drain.
func (n *node) buildParts(ctx context.Context) *refusal {
	s, clk, rt := n.s, n.clk, n.rt
	meter := rt.Meter()
	nm := meter.Node()
	guard, err := egress.ParseAllow(s.FetchAllow)
	if err != nil {
		return refuse("%s: %w", setting.EnvFetchAllow, err)
	}
	celc, err := cel.New()
	if err != nil {
		return fail("cel: %w", err)
	}
	pipe := pipeline.Options{
		Checks: checks.Table(), ConfigSchemas: checks.ConfigSchemas(), Engines: checks.Engines(), Pinned: checks.Pinned(), GRPCMethods: checks.GRPCMethods(), CEL: celc, Now: n.p.wall.Now,
		Serving: n.p.serving,
	}
	n.pipe, err = pipeline.New(pipe)
	if err != nil {
		return fail("configuration pipeline: %w", err)
	}
	if s.Mode == setting.ModeControl {
		if r := n.buildControl(ctx); r != nil {
			return r
		}
	}
	n.artifacts, err = n.artifactStore(ctx, guard)
	if err != nil {
		return refuse("artifact store: %w", err)
	}
	if r := n.buildRevocations(ctx); r != nil {
		return r
	}
	filterOpts := builtin.Options{
		Clock: clk, Logger: rt.Logger(componentFilter), Status: rt, Counter: meter.Counter, OnCollect: meter.OnCollect, Guard: guard,
		Revoker: n.revoker(), GeoIPDatabaseFile: s.GeoIPDatabaseFile, CEL: celc, PluginSource: n.artifacts.Plugins(),
		NodeID: func() string { return n.id().String() }, Environment: n.environment,
	}
	storeDeps := statestore.Deps{
		Clock: clk, Metrics: &nm.State, Status: rt, NodeID: n.id().String(), MACKey: s.MACKey.Bytes(),
		Logger: rt.Logger(componentStateStore), Zone: s.Zone,
	}
	if n.p.roots != nil {
		filterOpts.TLS = tlsconf.Client(n.p.roots)
	}
	if n.control != nil {
		n.trustPlugins(ctx, n.enrolled())
		filterOpts.NodeCount, storeDeps.NodeCount = n.control.count, n.control.count.Nodes
	}
	n.filters, err = builtin.New(filterOpts) //nolint:contextcheck // the GeoIP database reads its file here and only logs with its context.
	if err != nil {
		return fail("filters: %w", err)
	}
	for _, c := range n.filters.Components() {
		if e, ok := c.(*pluginhost.Engine); ok {
			n.plugins = e
		}
	}
	n.stores = manager.New(ctx, manager.Config{
		Deps: storeDeps, Openers: manager.Openers{Memory: memory.Open, Redis: redis.Open},
	})
	n.onClose("state stores", func() { _ = n.stores.Close(context.WithoutCancel(ctx)) })
	n.budget = body.NewBudget(body.DefaultMaxBufferedBytes, nm.BufferedBytes)
	n.ups = upstream.NewManager(n.upstreamOptions(guard, celc))
	n.units = admission.NewUnits(admission.DefaultUnits)
	n.conns = admission.NewConnLimiter(admission.DefaultConnections)
	engine := composition.New(composition.Deps{
		Clock: clk, Budget: n.budget, Units: n.units, Decoder: celc, Logger: rt.Logger(componentComposition),
	})
	exchanges := exchange.NewPool(n.exchangeDeps(celc))
	exec := executor.New(executor.Deps{Clock: n.p.wall, Tracer: rt.Tracer(), Logger: rt.Logger(componentFilter)})
	n.streams = stream.NewRegistry(clk, n.p.rand)
	n.streams.SetLogger(rt.Logger(componentHandler))
	n.retirer = retire.New(retire.Config{
		Clock: clk, Wall: n.p.wall, Logger: rt.Logger(componentRetire), Stripes: meter.Stripes(), NewStripe: meter.NewStripe,
		RetiredSnapshots: nm.Config.RetiredSnapshots, RetirementEnded: nm.Config.RetirementEnded, Status: rt,
		OnClosing: func(s *snapshot.Snapshot) { n.streams.Retire(&s.Streams) },
	})
	tracer := rt.Tracer()
	requestID := admin.RequestID(tracer)
	if n.takesTestMessages() {
		n.desk = testmessage.New(testmessage.Config{Active: n.retirer.Active, RequestID: requestID, Clock: clk})
	}
	replayer, err := replay.New(replay.Deps{
		Snapshots: n.retirer, Units: n.units, Exchanges: exchanges, Executor: exec, Tracer: tracer, Clock: clk,
	})
	if err != nil {
		return fail("replay: %w", err)
	}
	models, err := n.modelDeps(guard)
	if err != nil {
		return refuse("%s: %w", setting.EnvStateStoreMACKeyFile, err)
	}
	n.graphs = n.graphEngine(ctx)
	compiler, err := compile.New(n.compileDeps(celc, engine, replayer, models))
	if err != nil {
		return fail("snapshot compiler: %w", err)
	}
	hub := tap.New(tap.Config{Dropped: nm.TapEventsDropped, RequestID: requestID, Clock: n.p.wall})
	n.mirrors, err = mirror.New(mirror.Deps{
		Snapshots: n.retirer, Budget: n.budget, Rand: n.p.rand, Clock: clk, Logger: rt.Logger(componentMirror),
	})
	if err != nil {
		return fail("mirror legs: %w", err)
	}
	h, err := handler.New(handler.Deps{
		Snapshots: n.retirer, Units: n.units, PreRouting: admission.NewPreRouting(admission.DefaultPreRouting, n.p.wall),
		Exchanges: exchanges, Executor: exec, Tracer: tracer, AccessLog: rt.AccessLog(), Node: nm, Tap: hub,
		Mirrors: n.mirrors, Streams: n.streams, Clock: clk, Wall: n.p.wall, Logger: rt.Logger(componentHandler),
	})
	if err != nil {
		return fail("request handler: %w", err)
	}
	n.sources = n.eventSources(h)
	meter.OnCollect(n.sources.Measure)
	n.devices, err = device.New(device.Options{
		Gate: h, Runner: h, Snapshots: n.retirer, Budget: n.budget, Streams: n.streams, Clock: clk,
		Logger: rt.Logger(componentDevice),
	})
	if err != nil {
		return fail("devices: %w", err)
	}
	n.tracker = readiness.New()
	n.set, err = listener.New(listener.Options{ //nolint:contextcheck // the connections of devices run on the context of the Set, which Close ends.
		Handler: h, Devices: n.devices, Conns: n.conns, Clock: n.p.wall, ConnStripe: n.retirer.ConnStripe,
		ErrorLog: rt.ErrorLog(componentListener), Logger: rt.Logger(componentListener), Status: rt,
		Hosts: n.hosts, Steer: !n.successor,
	})
	if err != nil {
		return fail("listeners: %w", err)
	}
	n.onClose("listeners", func() { _ = n.set.Close() }) //nolint:contextcheck // a closer, run when the Node ends: Set.Close stops every listener at once.
	n.store, err = lkg.New(lkg.Config{
		Dir: n.dir, Version: n.version, MaxBytes: n.pipe.Limits().MaxSourceBytes, Clock: clk,
		Logger: rt.Logger(componentLKG), Status: rt,
	})
	if err != nil {
		return fail("last-known-good: %w", err)
	}
	if r := n.buildLoader(ctx, compiler, hub, requestID, guard); r != nil {
		return r
	}
	return n.buildDrain(ctx)
}

// buildLoader builds the admin server and its sockets, the configuration
// source, which reaches an OCI registry through guard, sd_notify and the
// activation loader, which the admin server serves /config/dump and
// /debug/snapshots from, as it serves /debug/event-sources from the event sources.
func (n *node) buildLoader(ctx context.Context, compiler *compile.Compiler, hub *tap.Hub, requestID func(*http.Request) string, guard *egress.Guard) *refusal {
	clk, rt := n.clk, n.rt
	meter := rt.Meter()
	var err error
	// The loader is built below: the handlers reach it once the admin
	// server serves, after the boot started.
	var loader *reload.Loader
	n.adminSrv, err = admin.New(admin.Config{ //nolint:contextcheck // admin requests run on the server's base context, which Shutdown ends.
		Auth: n.auth, TLS: n.adminTLS, Readiness: n.tracker, Tap: hub, Metrics: rt.MetricsHandler(),
		ConfigDump:   http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { loader.ConfigDump().ServeHTTP(w, r) }),
		Upstreams:    forward.DebugHandler(n.ups),
		Snapshots:    func() adminapi.Snapshots { return loader.Snapshots() },
		EventSources: n.sources.View,
		TestMessages: n.testHandler(),
		RequestID:    requestID, Status: rt, ErrorLog: rt.ErrorLog(componentAdmin), Version: n.version, Clock: clk,
	})
	if err != nil {
		return fail("admin server: %w", err)
	}
	n.adminSock, err = reload.NewAdminSocket(reload.AdminSocketConfig{
		Server: n.adminSrv, Hosts: n.hosts, Steer: !n.successor, Listening: n.recordAdmin, Fail: n.failed,
		Logger: rt.Logger(componentAdmin),
	})
	if err != nil {
		return fail("admin socket: %w", err)
	}
	n.onClose("admin sockets", func() { _ = n.adminSock.Close() })
	n.watcher, err = n.buildSource(ctx, guard, func(ld source.Load) { loader.Offer(ld) }) //nolint:contextcheck // the source calls its Sink on its own goroutine, after the build.
	if err != nil {
		return refuse("configuration source: %w", err)
	}
	n.interval.env, n.interval.err = sdnotify.ReadEnv(func(k string) string { v, _ := n.p.lookupEnv(k); return v }, n.p.pid)
	if n.interval.err != nil {
		n.log.WarnContext(ctx, "watchdog settings unreadable: the environment enables no watchdog", catalog.KeyError, n.interval.err.Error())
	}
	n.notifier, err = sdnotify.New(sdnotify.Options{Socket: n.interval.env.Socket, Held: n.successor, Readiness: n.tracker.Readyz})
	if err != nil {
		n.log.WarnContext(ctx, "service manager socket unusable: no notifications", catalog.KeyError, err.Error())
		n.notifier, _ = sdnotify.New(sdnotify.Options{Held: n.successor})
		n.interval.env = sdnotify.Env{}
	}
	boot := reload.BootHolder
	if n.successor {
		boot = reload.BootSuccessor
	}
	loader, err = reload.New(reload.Config{ //nolint:contextcheck // the loader reads its pointers here and only logs with its context.
		Boot: boot, Source: n.watcher, Pipeline: n.pipe, Pinned: n.artifacts.Pinned(), Cache: n.artifacts,
		Compiler: reload.CompilerOf(compiler), Holder: n.retirer,
		Readiness: n.tracker, LKG: n.store, Lock: n.lock.Held,
		Parts: []reload.Part{
			reload.ListenerPart(n.set), n.adminSock, reload.TelemetryPart(rt),
			budgetPart{budget: n.budget},
			devicePart{devices: n.devices},
			sourcesPart{engine: n.sources, desk: n.desk},
		},
		Meter: meter, Metrics: &meter.Node().Config, Status: rt, Notifier: n.notifier, RequestID: requestID,
		Control: n.reloadControl(),
		Clock:   clk, Rand: n.p.rand, Logger: rt.Logger(componentReload), FileLimit: n.p.fileLimit,
	})
	if err != nil {
		return fail("activation loader: %w", err)
	}
	n.loader = loader
	if n.control != nil {
		n.control.session.Attach(loader)
	}
	return nil
}

// buildDrain builds the Drain and what it stops after the deadline, in this
// order: the Filter Components, the admin server, the event sources and the clients
// of message brokers with the open requests, then the State Store manager and the
// telemetry runtime, which have the last writes of the Node. An admin request may
// hang, so the admin server comes after the Components, which need a moment to end.
// The event sources have been leaving their brokers since the Drain began, and the
// clients of brokers close by themselves once the last snapshot is freed, each
// when its last message is confirmed: nothing but the wait for them is left to do,
// so it comes last. The State Store may be slow, so it has a share of its own and
// cannot take that of telemetry.
func (n *node) buildDrain(ctx context.Context) *refusal {
	loopCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	n.loopCtx, n.stop = loopCtx, stop
	n.loops = newSupervisor(loopCtx, n.log, n.failed)
	compCtx, stopComps := context.WithCancel(context.WithoutCancel(ctx))
	n.stopComps = stopComps
	n.components = newSupervisor(compCtx, n.log, n.failed)
	stops := []drain.Step{
		{Name: "filter components", Run: func(ctx context.Context) error {
			n.stopComps()
			return n.components.wait(ctx)
		}},
		{Name: "admin server", Run: n.stopAdmin},
		{Name: "event sources", Run: n.sources.Wait},
		{Name: "message brokers", Run: n.ups.AwaitBrokers},
	}
	steps := []drain.Step{
		{Name: "state store", Run: n.stores.Close, Bound: drain.StoreBound},
		{Name: "telemetry", Run: n.rt.Shutdown},
	}
	var sources drain.Sources = n.sources
	if n.desk != nil {
		sources = deskSources{Engine: n.sources, desk: n.desk}
	}
	var err error
	n.drainer, err = drain.New(drain.Config{
		Readiness: n.tracker, Listeners: n.set, Retirer: n.retirer, Notifier: n.notifier, Lock: n.lock,
		StopSource: n.loader.Stop, Sources: sources, GoAway: n.goAway,
		Connections: n.conns.Open, Stops: stops, Steps: steps, Clock: n.clk, Rand: n.p.rand,
		Logger: n.rt.Logger(componentDrain),
	})
	if err != nil {
		return fail("drain: %w", err)
	}
	return nil
}

// stopAdmin is the Drain's admin server step: every /tap stream and
// profile window ends, the sockets stop accepting, the remaining requests
// finish within ctx, and the Serve goroutines end.
func (n *node) stopAdmin(ctx context.Context) error {
	err := n.adminSrv.Shutdown(ctx)
	_ = n.adminSock.Close()
	return err
}

// failed reports a part of the Node that stopped after boot: a Drain on
// the stop-signal timeline that ends with exit 1. Before the Drain exists
// it is only logged.
func (n *node) failed(err error) {
	if n.drainer == nil {
		n.log.Error("a part of the Node stopped before the Drain exists", catalog.KeyError, err.Error())
		return
	}
	n.drainer.Fail(err)
}
