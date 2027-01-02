// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Outcomes of volume.
const (
	// outcomeServe: the replica serves the data directory as it is, or as
	// the first replica of a new deployment.
	outcomeServe = "serve"
	// outcomeJoin: the replica joins the deployment before it serves.
	outcomeJoin = "join"
)

// driverPostgres is controlStore.driver of a Control Store in PostgreSQL.
const driverPostgres = "postgres"

// outcomeFile is where volume leaves its outcome for join, in the
// directory the pod's init containers share.
const outcomeFile = "outcome"

// volumeReport is volume's termination message, which the Jobs read in the
// pod's status.
type volumeReport struct {
	Outcome string `json:"outcome"`
	// APIKey is the fingerprint of the public key the replica's port 8090
	// serves: sha256: and the hex SHA-256 of its SubjectPublicKeyInfo. A relay
	// has none.
	APIKey string `json:"apiKey,omitempty"`
	// ServerID is that of the relay on the volume.
	ServerID string `json:"serverId,omitempty"`
}

// volume decides what the pod's replica does with its data directory and
// reports it. A directory that holds a replica serves; an empty one serves
// only as the first replica of a new deployment: ordinal 0, while the
// install marker is absent and no other replica answers. Any other joins.
// With the Control Store in PostgreSQL every one serves. A relay serves the
// directory it joined with, and joins on any other, for the deployment is the
// home Region's. A directory of the other role is refused and stays as it is.
// volume ends once every file exists without which ruralz-control refuses to
// start, so a pod waits for an operator's Secret instead of failing.
func (p *program) volume(ctx context.Context, args []string) error {
	var runs role
	var marker, peers, state, message string
	if err := parse(args, func(fs *flag.FlagSet) {
		runs.define(fs)
		fs.StringVar(&marker, "marker", "", "directory the install marker is mounted at; none for a relay")
		fs.StringVar(&peers, "peers", "", "host name of the headless Service; none for a relay")
		fs.StringVar(&state, "state", "", "directory the init containers share")
		fs.StringVar(&message, "termination-log", terminationLog, "termination message file")
	}, func() []string {
		if runs == roleRelay {
			return []string{"marker", "peers"}
		}
		return nil
	}); err != nil {
		return err
	}
	pod, err := p.need(envPodName)
	if err != nil {
		return err
	}
	ordinal, err := ordinalOf(pod)
	if err != nil {
		return usagef("%s: %w", envPodName, err)
	}
	var own []netip.Addr
	if runs == roleReplica {
		if own, err = p.ownAddresses(); err != nil {
			return err
		}
	}
	configFile, err := p.need(envConfig)
	if err != nil {
		return err
	}
	root, err := p.need(envDataDir)
	if err != nil {
		return err
	}
	v := &volumeRun{
		p: p, runs: runs, dir: replicadir.Dir{Root: root}, configFile: configFile, ordinal: ordinal,
		marker: marker, peers: peers, own: own,
	}
	// Before it waits for a file: the settings of one role name other files than
	// those of the other. What makes a replica's directory unreadable, settle or
	// ruralz-control says.
	switch has, err := roleOf(v.dir); {
	case err != nil && runs == roleRelay:
		return failed(message, err)
	case err == nil && has != "" && has != runs:
		return failed(message, otherRole(pod, runs, has))
	}
	outcome, cfg, err := v.settle(ctx)
	if err != nil {
		return failed(message, err)
	}
	rep := volumeReport{Outcome: outcome}
	switch {
	case runs == roleReplica:
		rep.APIKey, err = apiKey(v.dir, cfg)
	case outcome == outcomeServe:
		rep.ServerID, _, err = v.dir.ServerID()
	}
	if err != nil {
		return failed(message, err)
	}
	if err := nodedir.WriteFileAtomic(state, outcomeFile, []byte(outcome+"\n"), nodedir.FilePerm); err != nil {
		return failed(message, err)
	}
	p.log.InfoContext(ctx, "volume checked", slog.String(catalog.KeyReason, v.why), slog.String(catalog.KeyPhase, outcome))
	return report(message, rep)
}

// ownAddresses returns the pod's own addresses, which the headless Service
// lists beside the other replicas'.
func (p *program) ownAddresses() ([]netip.Addr, error) {
	v, err := p.need(envPodIPs)
	if err != nil {
		return nil, err
	}
	var out []netip.Addr
	for s := range strings.SplitSeq(v, ",") {
		a, err := netip.ParseAddr(strings.TrimSpace(s))
		if err != nil {
			return nil, usagef("%s: %w", envPodIPs, err)
		}
		out = append(out, a.Unmap())
	}
	return out, nil
}

// volumeRun is one run of volume.
type volumeRun struct {
	p          *program
	runs       role
	dir        replicadir.Dir
	configFile string
	ordinal    int
	marker     string
	peers      string
	own        []netip.Addr
	waits      condition
	// why explains the last decision in the log.
	why string
}

// settle returns the outcome and the process configuration once every file
// the replica's start needs exists. It decides again on each look, so an
// outcome that waited is never older than the files that ended the wait.
func (v *volumeRun) settle(ctx context.Context) (string, map[string]any, error) {
	retry := backoff{}
	for {
		b, err := os.ReadFile(v.configFile)
		if err != nil {
			return "", nil, fmt.Errorf("%s: %w", envConfig, err)
		}
		var cfg map[string]any
		if err := json.Unmarshal(b, &cfg); err != nil {
			return "", nil, fmt.Errorf("%s: %w", v.configFile, err)
		}
		settings := settingsOfStart(onPostgres(cfg))
		if v.runs == roleRelay {
			settings = settingsOfRelay()
		}
		missing := absent(filesOf(cfg, settings))
		if len(missing) == 0 {
			outcome, first, err := v.decide(ctx, onPostgres(cfg))
			var de *net.DNSError
			if errors.As(err, &de) {
				if v.waits.changed(err.Error()) {
					v.p.log.WarnContext(ctx, "the replicas' host name does not resolve; trying again", slog.String(catalog.KeyError, err.Error()))
				}
				if err := retry.wait(ctx, v.p.clock); err != nil {
					return "", nil, err
				}
				continue
			}
			if err != nil {
				return "", nil, err
			}
			if first {
				missing = absent(filesOf(cfg, settingsOfFirstServe()))
			}
			if len(missing) == 0 {
				return outcome, cfg, nil
			}
		}
		files := strings.Join(missing, ", ")
		if v.waits.changed(files) {
			v.p.log.WarnContext(ctx, "waiting for the files the process configuration names", slog.String(catalog.KeyPath, files))
		}
		if err := v.p.clock.Sleep(ctx, pollInterval); err != nil {
			return "", nil, fmt.Errorf("waiting for %s, which the process configuration names: %w", files, err)
		}
	}
}

// onPostgres reports whether the process configuration cfg has the Control
// Store in PostgreSQL.
func onPostgres(cfg map[string]any) bool {
	store, _ := cfg["controlStore"].(map[string]any)
	return store["driver"] == driverPostgres
}

// decide returns the outcome for the data directory, and whether it is to
// serve as the first replica of a new deployment.
func (v *volumeRun) decide(ctx context.Context, postgres bool) (outcome string, first bool, err error) {
	if v.runs == roleRelay {
		joined, err := v.dir.Joined()
		if err != nil {
			return "", false, err
		}
		if joined {
			v.why = "the data directory holds a relay"
			return outcomeServe, false, nil
		}
		v.why = "the data directory holds no relay"
		return outcomeJoin, false, nil
	}
	if postgres {
		// Before the marker any replica may be the one that begins the
		// deployment: the database says which.
		installed, err := holdsKey(v.marker)
		if err != nil {
			return "", false, err
		}
		v.why = "a replica whose Control Store is in PostgreSQL joins nothing"
		return outcomeServe, !installed, nil
	}
	if other, err := v.dir.OnPostgres(); err != nil {
		return "", false, err
	} else if other {
		// ruralz-control refuses the directory and says what to do; a join
		// would wait for a token that helps nothing.
		v.why = "the data directory is of a replica whose Control Store is in PostgreSQL"
		return outcomeServe, false, nil
	}
	_, hasID, err := v.dir.ServerID()
	if err != nil {
		return "", false, err
	}
	hasStore, err := v.dir.HasControlStore()
	if err != nil {
		return "", false, err
	}
	_, joining, err := v.dir.JoinPeer()
	if err != nil {
		return "", false, err
	}
	hasCert := true
	if _, err := v.dir.Chain(replicadir.Peer); errors.Is(err, replicadir.ErrNoCertificate) {
		hasCert = false
	} else if err != nil {
		return "", false, err
	}
	switch {
	case hasID && (hasCert || hasStore):
		v.why = "the data directory holds a replica"
		return outcomeServe, false, nil
	case hasStore:
		return "", false, fmt.Errorf("%s holds a Control Store but no %s", v.dir.Root, replicadir.ServerIDFile)
	case hasCert || joining:
		v.why = "the data directory holds a join that did not complete"
		return outcomeJoin, false, nil
	case v.ordinal != 0:
		v.why = "the data directory is empty and only ordinal 0 may start a deployment"
		return outcomeJoin, false, nil
	}
	if installed, err := holdsKey(v.marker); err != nil {
		return "", false, err
	} else if installed {
		v.why = "the data directory is empty and the install marker exists"
		return outcomeJoin, false, nil
	}
	peer, err := v.answering(ctx)
	if err != nil {
		return "", false, err
	}
	if peer != "" {
		v.why = "the data directory is empty and the replica at " + peer + " answers"
		return outcomeJoin, false, nil
	}
	v.why = "the data directory is empty, no install marker exists and no replica answers"
	return outcomeServe, true, nil
}

// answering returns the address of another replica that accepts a
// connection on 8092, "" without one.
func (v *volumeRun) answering(ctx context.Context) (string, error) {
	addrs, err := v.p.lookup(ctx, v.peers)
	var de *net.DNSError
	if errors.As(err, &de) && de.IsNotFound {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("%s: %w", v.peers, err)
	}
	for _, a := range addrs {
		if slices.Contains(v.own, a.Unmap()) {
			continue
		}
		addr := net.JoinHostPort(a.Unmap().String(), portPeer)
		conn, err := v.p.dialReplica(ctx, "tcp", addr)
		if err == nil {
			_ = conn.Close()
			return addr, nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
	}
	return "", nil
}

// holdsKey reports whether dir, where an optional ConfigMap or Secret is
// mounted, holds a key: the kubelet mounts an absent one as an empty
// directory, and one that exists with its own entries, whose names start
// with two dots, beside the keys.
func holdsKey(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(entries, func(e os.DirEntry) bool { return !strings.HasPrefix(e.Name(), "..") }), nil
}

// settingsOfStart are the settings of the process configuration whose
// files every start of ruralz-control reads, refusing it without them
// (docs/architecture/04-control-plane-and-gitops.md "Process
// configuration"): those of the Control Store, its connection string, only
// where that is in PostgreSQL.
func settingsOfStart(postgres bool) []string {
	settings := []string{"keyEncryptionKeyFile", "previousKeyEncryptionKeyFile", "signer", "api", "telemetry", "audit"}
	if postgres {
		settings = append(settings, "controlStore")
	}
	return settings
}

// settingsOfRelay are those of a relay's start.
func settingsOfRelay() []string { return []string{"telemetry"} }

// settingsOfFirstServe are those only the first serve of a deployment
// reads.
func settingsOfFirstServe() []string { return []string{"bootstrap", "trust", "ca"} }

// filesOf returns the files that settings of the process configuration
// cfg name, sorted: the values of the keys that end in File and Files at
// any depth.
func filesOf(cfg map[string]any, settings []string) []string {
	found := map[string]bool{}
	var walk func(key string, v any)
	walk = func(key string, v any) {
		switch v := v.(type) {
		case string:
			if v != "" && (strings.HasSuffix(key, "File") || strings.HasSuffix(key, "Files")) {
				found[v] = true
			}
		case []any:
			for _, e := range v {
				walk(key, e)
			}
		case map[string]any:
			for k, e := range v {
				walk(k, e)
			}
		}
	}
	for _, s := range settings {
		walk(s, cfg[s])
	}
	return slices.Sorted(maps.Keys(found))
}

// absent returns the files that do not exist yet.
func absent(files []string) []string {
	return slices.DeleteFunc(files, func(f string) bool {
		_, err := os.Stat(f)
		return !errors.Is(err, fs.ErrNotExist)
	})
}

// apiKey returns the fingerprint of the public key the replica's port 8090
// serves: api.tlsCertFile's, or that of the replica's own key, which this
// makes when the data directory has none.
func apiKey(dir replicadir.Dir, cfg map[string]any) (string, error) {
	api, _ := cfg["api"].(map[string]any)
	if file, _ := api["tlsCertFile"].(string); file != "" {
		b, err := os.ReadFile(filepath.Clean(file))
		if err != nil {
			return "", fmt.Errorf("api.tlsCertFile: %w", err)
		}
		// The first certificate is the leaf; other blocks may precede it.
		for {
			block, rest := pem.Decode(b)
			if block == nil {
				return "", fmt.Errorf("api.tlsCertFile: %s holds no PEM certificate", file)
			}
			if b = rest; block.Type != "CERTIFICATE" {
				continue
			}
			cert, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				return "", fmt.Errorf("api.tlsCertFile: %w", err)
			}
			return fingerprint(cert.RawSubjectPublicKeyInfo), nil
		}
	}
	key, err := dir.EnsureKey(replicadir.API)
	if err != nil {
		return "", err
	}
	spki, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return "", err
	}
	return fingerprint(spki), nil
}
