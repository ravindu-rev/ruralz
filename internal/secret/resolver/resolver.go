// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package resolver implements secret.Resolver for ruralzd: the env and file
// secretRef providers, the remote providers kubernetes and vault through
// their secret.Remote clients, the RURALZ_SECRET_ROOT and RURALZ_SECRET_
// rules, per-kind size caps and checks, the Node-wide watch table, the 2 s
// file poller and the followers of remote secrets. Beside ruralzd, only
// ruralz ai calibrate links it (depguard secretresolver): it resolves the
// credentials of the providers it calls by the Node's rules, once, or reads
// them from the operator's own files (FromFile), and never polls or follows
// one.
//
// A remote reference names a key of one remote secret, a Kubernetes Secret
// or a Vault path, which every reference to it shares: Resolve reads each
// secret once, and its keys' values come from that one read, so the
// username and password of a dynamic Vault secret always pair. While the
// active Store references a secret, Run follows it, and each state the
// provider observes is applied to its references as a poll applies a
// file.
//
// Values live only in memory, in cells: one cell holds the current value
// of one Ref. A Store resolved for a Revision points at its cells; a
// reference the active Store already holds keeps its cell (no re-read
// across Hot Reloads), so a rotation polled through the active Store also
// reaches every older Store sharing the cell, including one kept by a
// carried-over Filter or a retired snapshot. A file reference whose last
// rotation the active Store refused keeps its cell too: Resolve reads the
// file again and, when the new uses accept its value, holds it as a
// pending value of the new Store, which Activate applies to the shared
// cell. Watch registrations are Node-wide by Ref and survive Activate:
// every poll cycle delivers the active cell's value to each registration
// that has not seen its version, whichever Store the registration was
// made on.
//
// Nothing this package returns, logs or records contains a resolved value:
// diagnostics, errors and log records carry the reference (provider, name,
// key) and fixed reasons only; reasons produced by consumer checks and
// watchers are withheld when they repeat part of the value, and a
// consumer check or watcher that panics is reported by a fixed reason.
// Clearing is best effort: the package clears the buffers it allocates for
// file content and values once done with them, but copies made by the
// standard library (the JSON decoder, URL and certificate parsing, the encoded
// forms the leak check builds) and Go strings are left to the garbage
// collector.
package resolver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Defaults and limits.
const (
	// DefaultRoot is RURALZ_SECRET_ROOT when the setting is unset.
	DefaultRoot = "/etc/ruralz"
	// DefaultPollInterval is how often file references are polled.
	DefaultPollInterval = 2 * time.Second
	// MaxValueBytes caps a file (and a value) of every kind but KindPEMCRL.
	MaxValueBytes = 4 << 20
	// MaxCRLBytes caps a file (and a value) of KindPEMCRL.
	MaxCRLBytes = 16 << 20
	// MinAPIKeyBytes is the shortest KindAPIKey value after trimming
	// (RZ-CFG-026 interim).
	MinAPIKeyBytes = 22
	// DefaultRetryInitial is the first delay of ResolveWithRetry (proposed).
	DefaultRetryInitial = 500 * time.Millisecond
	// DefaultRetryMax caps the doubling delay of ResolveWithRetry (proposed).
	DefaultRetryMax = 10 * time.Second
)

// CodeUnresolvable is the diagnostic code of every failing use: an
// unresolvable reference, or a value that fails its check, except a State
// Store URL without credentials (CodeStateStoreURL).
const CodeUnresolvable = "RZ-CFG-026"

// CodeStateStoreURL is the diagnostic code of a State Store URL that names
// a non-loopback host and carries no credentials (TB-4); the redis driver
// refuses the URL's other transport faults with it at activation.
const CodeStateStoreURL = "RZ-CFG-042"

// Environment variable rules of the env provider.
const (
	// EnvStateStoreURL is the one env name outside the prefix that resolves.
	EnvStateStoreURL = "RURALZ_STATE_STORE_URL"
	// EnvSecretPrefix starts every other env name that resolves.
	EnvSecretPrefix = "RURALZ_SECRET_"
)

// Process setting names used in Config.Protected and in NewResolver errors
// .
const (
	// SettingSecretRoot is the secret root setting.
	SettingSecretRoot = "RURALZ_SECRET_ROOT" //nolint:gosec // G101: a setting name, not a credential.
	// SettingDataDir is the data directory setting.
	SettingDataDir = "RURALZ_DATA_DIR"
	// SettingAdminTLSDir is the admin server TLS directory setting.
	SettingAdminTLSDir = "RURALZ_ADMIN_TLS_DIR"
	// SettingAdminTokenFile is the admin operator token file setting.
	SettingAdminTokenFile = "RURALZ_ADMIN_TOKEN_FILE" //nolint:gosec // G101: a setting name, not a credential.
	// SettingAdminMetricsTokenFile is the admin metrics token file setting.
	SettingAdminMetricsTokenFile = "RURALZ_ADMIN_METRICS_TOKEN_FILE" //nolint:gosec // G101: a setting name, not a credential.
	// SettingMACKeyFile is the State Store entry MAC key file setting.
	SettingMACKeyFile = "RURALZ_STATE_STORE_MAC_KEY_FILE"
	// SettingEnrollmentTokenFile is the Enrollment token file setting.
	SettingEnrollmentTokenFile = "RURALZ_ENROLLMENT_TOKEN_FILE" //nolint:gosec // G101: a setting name, not a credential.
)

// Provider names (v1alpha1.SecretProvider values; the package imports no
// configuration types).
const (
	providerEnv        = "env"
	providerFile       = "file"
	providerKubernetes = "kubernetes"
	providerVault      = "vault"
)

// Startup refusal errors. They carry no RZ code: ruralzd exits 2 with the
// message, which names the setting.
var (
	// ErrRelativeRoot reports a relative RURALZ_SECRET_ROOT.
	ErrRelativeRoot = errors.New("resolver: " + SettingSecretRoot + " is not an absolute path")
	// ErrProtectedInRoot reports a protected path that is the secret root
	// or lies inside it.
	ErrProtectedInRoot = errors.New("resolver: a protected path is " + SettingSecretRoot + " or inside it")
	// ErrRunning reports a second concurrent Run.
	ErrRunning = errors.New("resolver: Run is already running")
)

// Protected is a process setting whose path must not be the secret root
// or lie inside it.
type Protected struct {
	// Setting is the setting name, such as RURALZ_DATA_DIR.
	Setting string
	// Path is the effective path; empty when the setting is unset.
	Path string
}

// Config configures a Resolver. The zero value of every field selects the
// documented default; an empty Protected protects nothing.
type Config struct {
	// Root is RURALZ_SECRET_ROOT; empty selects DefaultRoot. It must be
	// absolute; it need not exist (file references then fail).
	Root string
	// Protected lists the paths the root must not contain: the effective
	// RURALZ_DATA_DIR, RURALZ_ADMIN_TLS_DIR, both admin token files, the
	// State Store MAC key file and the Enrollment token file.
	Protected []Protected
	// LookupEnv reads the process environment; nil selects os.LookupEnv.
	LookupEnv func(string) (string, bool)
	// Clock drives the poller and retries; nil selects clock.Real().
	Clock clock.Clock
	// PollInterval is the file poll period; 0 selects DefaultPollInterval.
	PollInterval time.Duration
	// RetryInitial and RetryMax bound the ResolveWithRetry backoff; 0
	// selects DefaultRetryInitial and DefaultRetryMax.
	RetryInitial, RetryMax time.Duration
	// Logger comes from internal/telemetry; nil discards.
	Logger *slog.Logger
	// RotationFailures returns the ruralz_config_secret_rotation_failures_total
	// counter of a provider (emit.ConfigMetrics.SecretRotationFail). It is
	// called once for each of env, file, kubernetes and vault in
	// NewResolver, so every series exists from the start; nil counts
	// nothing.
	RotationFailures func(provider string) emit.Counter
	// Status raises and clears the secret_rotation_failed degraded reason;
	// nil records nothing.
	Status emit.NodeStatus
	// FileOwners lists the user IDs allowed to own a secret file; empty
	// allows any owner. Unix only. Whatever the owner, a file writable by
	// group or others is refused. The default accepts files that keep
	// their host owner, such as Docker Compose bind-mounted secrets.
	FileOwners []int
	// Kubernetes and Vault are the remote providers kubernetes and vault;
	// nil leaves the Node without one, and each reference to it fails
	// RZ-CFG-026 with KubernetesUnavailable or VaultUnavailable as reason.
	Kubernetes, Vault secret.Remote
	// KubernetesUnavailable and VaultUnavailable say why the Node has no
	// such provider; nil gives the default reason.
	KubernetesUnavailable, VaultUnavailable error
}

// Default reasons of a missing remote provider.
var (
	errNoKubernetes = errors.New("the Node runs in no Kubernetes Pod, so it has no kubernetes provider")
	errNoVault      = errors.New("RURALZ_VAULT_ADDR is unset, so the Node has no vault provider")
)

// Resolver resolves the secretRef uses of Revisions and polls the file
// references of the active one. It implements secret.Resolver.
type Resolver struct {
	root         string
	lookupEnv    func(string) (string, bool)
	clock        clock.Clock
	interval     time.Duration
	retryInitial time.Duration
	retryMax     time.Duration
	log          *slog.Logger
	failures     map[string]emit.Counter // by provider; immutable after NewResolver
	status       emit.NodeStatus
	owners       []int
	remotes      map[string]secret.Remote // by provider; immutable after NewResolver
	unavailable  map[string]error         // why a provider has no client; immutable

	// resolveMu serializes Resolve calls, whose remote reads run without
	// mu; it is taken before mu.
	resolveMu sync.Mutex

	// mu serializes Resolve, Activate and the poll part of a cycle; it
	// guards version, raised and the poll fields of every cell.
	mu      sync.Mutex
	version uint64              // last value version handed out
	raised  map[secret.Ref]bool // references whose poll failure is raised
	// groups are the remote secrets the active Store references, each
	// followed while Run runs.
	groups map[groupKey]*remoteGroup
	// followers are the follower goroutines; Run owns and waits for them.
	followers goroutine.Group

	active atomic.Pointer[store]
	empty  *store

	watchMu   sync.Mutex
	watches   map[secret.Ref][]*watcher // copy-on-write slices
	watcherID uint64                    // guarded by watchMu

	kick    chan struct{}
	running atomic.Bool

	// cycleHook, when set before Run starts, is called after every poll
	// cycle (tests).
	cycleHook func()
}

var _ secret.Resolver = (*Resolver)(nil)

// NewResolver validates cfg and returns a Resolver. It refuses a relative
// root and a root that is, or contains, a protected path (compared after
// filepath.Clean and filepath.EvalSymlinks where the path exists); the
// error names the settings and ruralzd exits 2 with it.
func NewResolver(cfg Config) (*Resolver, error) {
	root := cfg.Root
	if root == "" {
		root = DefaultRoot
	}
	if !filepath.IsAbs(root) {
		return nil, fmt.Errorf("%w: %q", ErrRelativeRoot, root)
	}
	root = filepath.Clean(root)
	if err := checkProtected(root, cfg.Protected); err != nil {
		return nil, err
	}
	r := &Resolver{
		root:         root,
		lookupEnv:    cfg.LookupEnv,
		clock:        cfg.Clock,
		interval:     cfg.PollInterval,
		retryInitial: cfg.RetryInitial,
		retryMax:     cfg.RetryMax,
		log:          cfg.Logger,
		status:       cfg.Status,
		owners:       cfg.FileOwners,
		failures:     map[string]emit.Counter{},
		raised:       map[secret.Ref]bool{},
		groups:       map[groupKey]*remoteGroup{},
		remotes:      map[string]secret.Remote{},
		unavailable: map[string]error{
			providerKubernetes: cmp.Or(cfg.KubernetesUnavailable, errNoKubernetes),
			providerVault:      cmp.Or(cfg.VaultUnavailable, errNoVault),
		},
		watches: map[secret.Ref][]*watcher{},
		kick:    make(chan struct{}, 1),
	}
	if r.lookupEnv == nil {
		r.lookupEnv = os.LookupEnv
	}
	if r.clock == nil {
		r.clock = clock.Real()
	}
	if r.interval <= 0 {
		r.interval = DefaultPollInterval
	}
	if r.retryInitial <= 0 {
		r.retryInitial = DefaultRetryInitial
	}
	if r.retryMax <= 0 {
		r.retryMax = DefaultRetryMax
	}
	r.retryMax = max(r.retryMax, r.retryInitial)
	if r.log == nil {
		r.log = slog.New(slog.DiscardHandler)
	}
	if cfg.Kubernetes != nil {
		r.remotes[providerKubernetes] = cfg.Kubernetes
	}
	if cfg.Vault != nil {
		r.remotes[providerVault] = cfg.Vault
	}
	for _, p := range []string{providerEnv, providerFile, providerKubernetes, providerVault} {
		var c emit.Counter
		if cfg.RotationFailures != nil {
			c = cfg.RotationFailures(p)
		}
		if c == nil {
			c = nopCounter{}
		}
		r.failures[p] = c
	}
	r.empty = &store{res: r}
	r.active.Store(r.empty)
	return r, nil
}

// Root returns the cleaned secret root.
func (r *Resolver) Root() string { return r.root }

// Current returns the active Store; before the first Activate it is an
// empty Store that holds no reference.
func (r *Resolver) Current() secret.Store { return r.active.Load() }

// Activate makes s current: its file references become the polled set.
// Watch registrations are kept; on the next cycle, which Activate starts
// at once when Run is running, every registration whose reference s holds
// receives the value it has not seen. Before s becomes current, Activate
// applies the refused rotations s's uses accept (its pending values) to
// the cells s shares with older Stores, so those Stores and their
// watchers follow, and checks against s's uses every value that changed
// since Resolve checked it; a value they refuse counts a rotation failure
// and raises secret_rotation_failed. The next cycle also reads again
// every file reference of s whose last examination failed and checks it
// against s's uses, so a value the previous uses refused is applied once
// s accepts it and secret_rotation_failed clears. A nil s activates the
// empty Store. s must come from r's Resolve; any other Store is a
// programming error and panics.
func (r *Resolver) Activate(s secret.Store) {
	st := r.empty
	if s != nil {
		var ok bool
		st, ok = s.(*store)
		if !ok || st == nil || st.res != r {
			panic("resolver: Activate of a Store this Resolver did not resolve")
		}
	}
	r.adopt(context.Background(), st) // Activate has no caller context; used for logging only
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

// adopt makes st current: the part of Activate under the lock.
func (r *Resolver) adopt(ctx context.Context, st *store) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.settleLocked(ctx, st)
	r.active.Store(st)
	now := r.clock.Now()
	r.recheckLocked(ctx, st, now)
	r.adoptLocked(ctx, st, now)
	for _, g := range st.files {
		for _, ref := range g.refs {
			if c := st.cells[ref]; c.failed {
				c.racy = true // examine again against st's uses
			}
		}
	}
	r.syncDegradedLocked(st)
}

// settleLocked applies the pending values of st to the cells st shares
// with older Stores and drops them, so Get on st reads its cells from then
// on. A pending value is applied when its cell still holds the value
// Resolve saw and its last examination still failed: every Store sharing
// the cell, and every watcher, then follows it (secret.Store), and the
// next poll re-reads the file if it changed since Resolve read it.
// Otherwise the cell moved since Resolve; when its value is older than the
// pending one, which st's Get and watchers may already have taken, it is
// published again at a new version so they converge on it, and
// recheckLocked checks it against st's uses.
//
// Applying a pending value clears the cell's failure record when the
// cell's last examination is the one Resolve saw, or is of the file state
// Resolve read (which failed only against the older Store's uses or size
// cap, and st's uses accept it). When a poll examined another file state
// after Resolve and that state failed too, the cell keeps the record, so
// secret_rotation_failed stays raised and the failure is not counted
// twice.
func (r *Resolver) settleLocked(ctx context.Context, st *store) {
	pm := st.pending.Load()
	if pm == nil {
		return
	}
	for _, ref := range st.refs {
		p, ok := (*pm)[ref]
		if !ok {
			continue
		}
		c := st.cells[ref]
		cur := c.load()
		switch {
		case cur.version == p.base && c.failed:
			c.cur.Store(p.cv)
			if c.fp == p.baseFP || c.fp == p.fp {
				c.examined(p.fp, p.at)
			}
			// Otherwise a poll of an older Store examined another file
			// state since Resolve, and it failed: the cell keeps that
			// record, so secret_rotation_failed stays raised, and the poll
			// Activate starts (c.racy, set for failed cells) re-reads that
			// state against st's uses without counting it again.
			r.log.InfoContext(ctx, msgRotated,
				slog.String(catalog.KeyProvider, string(ref.Provider)),
				slog.String(catalog.KeyReference, ref.String()))
		case cur.version < p.cv.version:
			b := cur.val.Reveal()
			c.set(b, r.nextVersionLocked())
			clear(b)
		}
	}
	st.pending.Store(nil)
}

// recheckLocked checks against st's uses every file and remote value of
// st that changed since st last checked it: a poll or an observation
// through the previously active Store between Resolve and Activate checked
// it only against that Store's uses. A refused value stays served, as the
// only value the reference has, but counts one rotation failure, is logged
// and raises secret_rotation_failed until a value st's uses accept is read.
// A cell whose last examination failed is left to the next poll or
// observation, and remote ones to adoptLocked.
func (r *Resolver) recheckLocked(ctx context.Context, st *store, now time.Time) {
	check := func(ref secret.Ref) {
		c := st.cells[ref]
		cv := c.load()
		if st.checked[ref] == cv.version {
			return
		}
		st.checked[ref] = cv.version
		if c.failed {
			return
		}
		b := cv.val.Reveal()
		err := st.check(ref, b)
		clear(b)
		if err != nil {
			r.failLocked(ctx, c, err, c.fp, now)
		}
	}
	for _, g := range st.files {
		for _, ref := range g.refs {
			check(ref)
		}
	}
	for _, g := range st.remotes {
		for _, ref := range g.refs {
			check(ref)
		}
	}
}

// Run polls the active Store's file references every poll interval, and
// at once after each Activate, follows its remote secrets on goroutines it
// owns, one per secret, and delivers changed values to watchers on its own
// goroutine. When ctx is done it stops the followers, waits for them and
// returns nil; its owner waits for it. A panic of a follower does the same
// and then goes on in Run (docs/architecture/03-data-plane.md
// "Goroutines"). Only one Run may be active at a time (ErrRunning).
func (r *Resolver) Run(ctx context.Context) error {
	if !r.running.CompareAndSwap(false, true) {
		return ErrRunning
	}
	defer r.running.Store(false)
	defer r.followers.Wait()
	defer r.stopFollowers()
	t := r.clock.NewTimer(r.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-r.followers.Faulted():
			return nil
		case <-t.C():
			r.cycle(ctx)
			t.Reset(r.interval)
		case <-r.kick:
			r.cycle(ctx)
		}
	}
}

// cycle polls the active Store, starts the followers its remote secrets
// lack and fans out values watchers have not seen.
func (r *Resolver) cycle(ctx context.Context) {
	st := r.poll(ctx)
	r.follow(ctx)
	r.fanout(ctx, st)
	if r.cycleHook != nil {
		r.cycleHook()
	}
}

// nextVersionLocked returns a new value version, unique Node-wide.
func (r *Resolver) nextVersionLocked() uint64 {
	r.version++
	return r.version
}

// failureCounter returns the rotation failure counter of provider.
func (r *Resolver) failureCounter(provider string) emit.Counter {
	if c, ok := r.failures[provider]; ok {
		return c
	}
	return nopCounter{}
}

// nopCounter counts nothing.
type nopCounter struct{}

func (nopCounter) Add(emit.Stripe, uint64) {}
