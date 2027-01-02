// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/buildinfo"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/auditexport"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// leaderLoop runs the leader's own work for each term this replica leads,
// until ctx ends. The replica may lead then still: only a stop hands the
// leadership over first, and a start that fails does not. The leader series
// restart with a term and stop with it.
func (r *replica) leaderLoop(ctx context.Context) {
	for ctx.Err() == nil {
		lead, err := r.store.AwaitLeadership(ctx)
		if err != nil {
			return
		}
		r.leadTerm(ctx, lead.Lost())
	}
}

// leadTerm runs the leader's own work until ctx ends or lost is closed, and
// returns once all of it ended.
func (r *replica) leadTerm(ctx context.Context, lost <-chan struct{}) {
	// They restart before the work that records into them.
	if err := r.rt.Meter().Lead(catalog.ControlLeaderFamilies()...); err != nil {
		r.log.ErrorContext(ctx, "leader series", slog.String(catalog.KeyError, err.Error()))
	}
	defer func() { _ = r.rt.Meter().Unlead(catalog.ControlLeaderFamilies()...) }()
	work, term := goroutine.NewGroup(ctx)
	defer work.Stop()
	work.Go(func() { r.leaderWork(term) })
	work.Go(func() { r.auditServices(term) })
	work.Go(func() { r.leadUntilRetired(term) })
	select {
	case <-lost:
	case <-term.Done():
	}
}

// leaderStep is one idempotent step of a new leader.
type leaderStep struct {
	name string
	run  func(context.Context) error
}

// leaderWork runs the steps of a new leader until each succeeded or the
// term ends, retrying the failed ones at the status report cadence. The
// trust root and the CAs come into being in an empty Control Store: a leader
// finds them missing only on the first serve of a deployment, or, after that
// one stopped before they committed, on its restart or, under the postgres
// driver, on the next replica that leads. The bootstrap credential comes
// before the CAs, which wait for it, as a deployment is new until it has them
// (newDeployment): whenever the first serve stops, a later leader still
// creates the credential.
func (r *replica) leaderWork(ctx context.Context) {
	steps := []leaderStep{
		{"pin the trust root", r.pinRoot},
		{"create the bootstrap credential", r.bootstrapCredential},
		{"create the CAs", r.bootstrapCAs},
		{"keep an online key", r.ensureOnlineKey},
		{"rewrap under the key-encryption key", r.rewrap},
		{"commit the process configuration audit entry", r.flushConfigAudit},
	}
	for {
		var failed []leaderStep
		for _, s := range steps {
			if err := s.run(ctx); err != nil {
				if ctx.Err() != nil {
					return
				}
				r.log.WarnContext(ctx, "leader step failed", slog.String(catalog.KeyReason, s.name), slog.String(catalog.KeyError, err.Error()))
				failed = append(failed, s)
			}
		}
		if len(failed) == 0 {
			return
		}
		steps = failed
		t := r.clk.NewTimer(renewRetry)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C():
		}
	}
}

// trustAudit returns the audit entry of a trust change this leader makes.
func (r *replica) trustAudit(target string) ([]byte, error) {
	return audit.Entry{
		Time: r.clk.Now(), Actor: audit.Actor{Kind: audit.ActorReplica, Name: r.id}, Action: audit.ActionTrustPolicyChanged,
		Target: target, Result: audit.ResultSuccess,
	}.Encode()
}

// pinRoot pins trust.rootKeyFile while the Control Store holds no trust
// root; a held chain stays, whatever the file says.
func (r *replica) pinRoot(ctx context.Context) error {
	path := r.start.Trust.RootKeyFile
	if path == "" {
		return nil
	}
	if _, _, ok, err := r.keys.RootChain(); err != nil || ok {
		return err
	}
	b, err := os.ReadFile(path) //nolint:gosec // G304: the operator's trust.rootKeyFile.
	if err != nil {
		return fmt.Errorf("trust.rootKeyFile: %w", err)
	}
	root, err := signed.ParsePublicKeyPEM(b)
	if err != nil {
		return fmt.Errorf("trust.rootKeyFile: %w", err)
	}
	entry, err := r.trustAudit("trust root")
	if err != nil {
		return err
	}
	return r.keys.PinRoot(ctx, root, entry)
}

// newDeployment reports whether the Control Store still waits for the first
// serve of its deployment to set it up: it lacks a CA, which comes last, and no
// restore made it.
func (r *replica) newDeployment() (bool, error) {
	var isNew bool
	var readErr error
	if err := r.store.View(func(v controlstore.View) {
		for _, kind := range pki.Kinds() {
			if _, err := pki.CAOf(v, kind); errors.Is(err, pki.ErrNoCA) {
				isNew = true
			} else if err != nil {
				readErr = err
				return
			}
		}
		if isNew {
			var rec backup.Recovery
			rec, readErr = backup.RecoveryOf(v)
			isNew = rec.Restore == nil
		}
	}); err != nil {
		return false, err
	}
	return isNew && readErr == nil, readErr
}

// bootstrapCredential stores, on the first serve of an empty Control
// Store, the bootstrap credential's hash: the one
// bootstrap.adminCredentialFile holds, else a new one written readable
// only by its user to ${RURALZ_DATA_DIR}/bootstrap-credential. Under
// bootstrap.restoreHold the same entry starts the restore hold. A restore
// or a later serve never creates either.
func (r *replica) bootstrapCredential(ctx context.Context) error {
	if isNew, err := r.newDeployment(); err != nil || !isNew {
		return err
	}
	if has, err := r.access.HasBootstrap(); err != nil || has {
		return err
	}
	if path := r.start.Bootstrap.AdminCredentialFile; path != "" {
		cred, err := readBootstrapCredential(path)
		if err != nil {
			return err
		}
		return r.storeBootstrapCredential(ctx, cred)
	}
	cred, err := access.NewBootstrapCredential(rand.Reader)
	if err != nil {
		return err
	}
	// The file comes first: nobody finds a credential again that only its hash
	// is left of.
	if err := nodedir.WriteFileAtomic(r.dir.Root, bootstrapCredentialFile, []byte(cred+"\n"), nodedir.FilePerm); err != nil {
		return err
	}
	err = r.storeBootstrapCredential(ctx, cred)
	ours, settleErr := r.settleBootstrapCredential(ctx)
	if ours {
		r.log.InfoContext(ctx, "bootstrap credential written", slog.String(catalog.KeyFile, filepath.Join(r.dir.Root, bootstrapCredentialFile)))
	}
	return errors.Join(err, settleErr)
}

// storeBootstrapCredential commits the hash of cred, unless the Control Store
// holds one already, with the restore hold of bootstrap.restoreHold.
func (r *replica) storeBootstrapCredential(ctx context.Context, cred string) error {
	var with []controlstore.Op
	if r.start.Bootstrap.RestoreHold {
		hold, err := backup.RebuildHoldOp(r.clk.Now())
		if err != nil {
			return err
		}
		with = append(with, hold)
	}
	return r.access.CreateBootstrap(ctx, cred, access.Who{Actor: audit.Actor{Kind: audit.ActorReplica, Name: r.id}}, with...)
}

// bootstrapCredentialFile is where the first serve writes the bootstrap
// credential without bootstrap.adminCredentialFile.
const bootstrapCredentialFile = "bootstrap-credential" //nolint:gosec // G101: a file name, not a credential.

// settleBootstrapCredential removes the bootstrap credential that this replica
// wrote when the Control Store holds another one: of several replicas that
// start on one empty database, a leader may stop between the file and the
// entry, and the next one then sets the deployment up. It reports whether the
// Control Store holds the one of the file.
func (r *replica) settleBootstrapCredential(ctx context.Context) (bool, error) {
	if r.start.Bootstrap.AdminCredentialFile != "" {
		return false, nil
	}
	path := filepath.Join(r.dir.Root, bootstrapCredentialFile)
	cred, err := readBootstrapCredential(path)
	if err != nil {
		return false, nil //nolint:nilerr // without a credential in it, or a file, there is none to remove.
	}
	stored, same, err := r.access.IsStoredBootstrap(cred)
	if err != nil || same || !stored {
		return same, err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	r.log.WarnContext(ctx, "another replica set the deployment up: the bootstrap credential of this one is without effect and was removed", slog.String(catalog.KeyFile, path))
	return false, nil
}

// watchBootstrapCredential settles the bootstrap credential of this replica
// once the Control Store holds one, and returns; at once for a deployment that
// is set up, or that a restore made, which has none.
func (r *replica) watchBootstrapCredential(ctx context.Context) {
	for {
		// The next change is taken before the state is read, so none is missed.
		changed := r.store.Changed()
		isNew, err := r.newDeployment()
		has := false
		if err == nil {
			has, err = r.access.HasBootstrap()
		}
		if err == nil && (has || !isNew) {
			_, err = r.settleBootstrapCredential(ctx)
		}
		if err != nil {
			if !errors.Is(err, controlstore.ErrClosed) {
				r.log.WarnContext(ctx, "bootstrap credential", slog.String(catalog.KeyError, err.Error()))
			}
			return
		}
		if has || !isNew {
			return
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return
		}
	}
}

// checkBootstrapCredential refuses to set up a deployment with a
// bootstrap.adminCredentialFile that holds no bootstrap credential.
func (r *replica) checkBootstrapCredential() error {
	path := r.start.Bootstrap.AdminCredentialFile
	if path == "" {
		return nil
	}
	if _, err := readBootstrapCredential(path); err != nil {
		return refuse("bootstrap.adminCredentialFile: %w", err)
	}
	return nil
}

// readBootstrapCredential reads a bootstrap credential file.
func readBootstrapCredential(path string) (string, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: the operator's bootstrap.adminCredentialFile.
	if err != nil {
		return "", err
	}
	cred := strings.TrimSpace(string(b))
	if !access.IsBootstrapCredential(cred) {
		return "", fmt.Errorf("the credential is %s and the base64url of 32 bytes", access.BootstrapPrefix)
	}
	return cred, nil
}

// auditExporter builds the audit sink's exporter from audit.otlp, each
// setting defaulting to telemetry.otlp's; none without an endpoint.
func auditExporter(cfg *config.Config, serverID string) (*auditexport.Exporter, error) {
	endpoint, caFile := cfg.Audit.OTLP.Endpoint, cfg.Audit.OTLP.CAFile
	if endpoint == "" {
		endpoint = cfg.Telemetry.OTLP.Endpoint
	}
	if caFile == "" {
		caFile = cfg.Telemetry.OTLP.CAFile
	}
	if endpoint == "" {
		return nil, nil
	}
	return auditexport.New(auditexport.Options{Endpoint: endpoint, CAFile: caFile, ServerID: serverID, Version: buildinfo.Get().Version})
}

// supplied returns the CAs process configuration supplies.
func supplied(cfg *config.Config) map[string]pki.Supplied {
	out := map[string]pki.Supplied{}
	for kind, ca := range map[string]*config.CAFiles{pki.KindNode: cfg.CA.Node, pki.KindServer: cfg.CA.Server, pki.KindPeer: cfg.CA.Peer} {
		if ca != nil {
			out[kind] = pki.Supplied{CertFile: ca.CertFile, KeyFile: ca.KeyFile}
		}
	}
	return out
}

// bootstrapCAs creates or loads the CAs the Control Store lacks, then
// wakes the renewal loop, which issues this replica's certificates. In a new
// deployment it waits for the bootstrap credential.
func (r *replica) bootstrapCAs(ctx context.Context) error {
	if isNew, err := r.newDeployment(); err != nil {
		return err
	} else if isNew {
		if has, err := r.access.HasBootstrap(); err != nil {
			return err
		} else if !has {
			return errors.New("the bootstrap credential is not stored yet")
		}
	}
	if err := r.ca.Bootstrap(ctx, supplied(r.start)); err != nil {
		return err
	}
	r.creds.refreshPools(r.ca)
	wake(r.renewKick)
	return nil
}

// ensureOnlineKey keeps an online key for the first anchor set to list.
func (r *replica) ensureOnlineKey(ctx context.Context) error {
	entry, err := r.trustAudit("online key")
	if err != nil {
		return err
	}
	_, err = r.keys.EnsureOnlineKey(ctx, entry)
	return err
}

// rewrap moves every key the previous key-encryption key wrapped under
// the current one.
func (r *replica) rewrap(ctx context.Context) error {
	if r.start.PreviousKeyEncryptionKeyFile == "" {
		return nil
	}
	entry, err := r.trustAudit("key-encryption key")
	if err != nil {
		return err
	}
	n, err := r.keys.Rewrap(ctx, entry)
	if err == nil && n > 0 {
		r.log.InfoContext(ctx, "keys rewrapped", slog.Int(catalog.KeyCount, n))
	}
	return err
}
