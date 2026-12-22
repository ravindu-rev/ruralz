// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package topology

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// The ports of a Ruralz Control replica, which are fixed
// (docs/_meta/foundation-pack.md section 2).
const (
	// PortAPI serves the REST API and Ruralz Console.
	PortAPI = 8090
	// PortStream is what Nodes dial.
	PortStream = 8091
	// PortPeer is what the other replicas dial.
	PortPeer = 8092
	// PortControlAdmin is the replica's admin port.
	PortControlAdmin = 9902
)

// bootstrapFile is where the first serve writes the bootstrap credential, in
// RURALZ_DATA_DIR, and bootstrapSecret its name in a finding. The file is the
// credential's designated place.
const (
	bootstrapFile   = "bootstrap-credential" //nolint:gosec // G101: a file name, not a credential.
	bootstrapSecret = "the bootstrap credential"
)

// ReplicaOptions configure a Ruralz Control replica.
type ReplicaOptions struct {
	// Host is the host of a Network it runs on, on every interface, since
	// its ports are fixed. Required.
	Host *Host
	// Config is its process configuration, the YAML file RURALZ_CONFIG
	// names. The files that names are the test's (Topology.File), each
	// secret in them a canary. Required.
	Config []byte
	// Advertise sets RURALZ_ADVERTISE to the host's address and port 8092,
	// as the first serve on an empty Control Store needs; a replica that
	// joins one, or that a backup was restored to, finds its address in the
	// data directory.
	Advertise bool
	// Env is added to the process's environment after Config.Env.
	Env []string
}

// Replica is one Ruralz Control replica of the topology, which ruralz control
// serve runs: its private directory, its process configuration and its
// processes. Its methods are safe for concurrent use.
type Replica struct {
	server
	opts       ReplicaOptions
	configPath string
}

// AddReplica adds a Ruralz Control replica, named control-1, control-2 and so
// on in creation order, with an empty data directory. It does not start it:
// a joining replica runs ruralz control join first, and a restored one ruralz
// control restore, each a Ruralz command with the replica's Env on its Host.
func (t *Topology) AddReplica(o ReplicaOptions) (*Replica, error) {
	switch {
	case t.cfg.CLI == "":
		return nil, errNoCLI
	case o.Host == nil:
		return nil, errors.New("topology: ReplicaOptions.Host is nil: the ports of ruralz-control are fixed, so a replica runs on a host of its own")
	case len(o.Config) == 0:
		return nil, errors.New("topology: ReplicaOptions.Config is empty")
	}
	if err := t.checkSecretEnv(o.Env); err != nil {
		return nil, err
	}
	t.mu.Lock()
	if t.torn {
		t.mu.Unlock()
		return nil, errTorn
	}
	r := &Replica{server: server{t: t, name: "control-" + strconv.Itoa(len(t.replicas)+1), host: o.Host, adminPort: PortControlAdmin}, opts: o}
	t.replicas = append(t.replicas, r)
	r.gomaxprocs = share(len(t.replicas) + len(t.nodes))
	t.mu.Unlock()
	if err := r.makeDirs(); err != nil {
		return nil, err
	}
	if err := r.writeAdmin(); err != nil {
		return nil, err
	}
	r.configPath = filepath.Join(r.dir, "ruralz-control.yaml")
	return r, r.SetConfig(o.Config)
}

// SetConfig replaces the replica's process configuration, which a running one
// reads again within a second of its clock, or at once on SIGHUP.
func (r *Replica) SetConfig(config []byte) error {
	if err := replaceFile(r.configPath, config); err != nil {
		return fmt.Errorf("topology: %s: %w", r.name, err)
	}
	return nil
}

// Env returns the environment of the replica's process, for the ruralz
// control commands that run on its host before its first serve too.
func (r *Replica) Env() []string {
	env := append(r.server.env(), envConfig+"="+r.configPath)
	if r.opts.Advertise {
		env = append(env, envAdvertise+"="+r.PeerAddr())
	}
	return slices.Concat(env, r.t.cfg.Env, r.opts.Env)
}

// Start starts the replica with ruralz control serve, as an operator without
// a service manager does. It returns once the process started; WaitReady
// waits for its admin port.
func (r *Replica) Start(ctx context.Context) error {
	return r.start(ctx, Program{Path: r.t.cfg.CLI, Args: []string{"control", "serve"}, Env: r.Env()})
}

// Kill ends the replica's ruralz-control with SIGKILL, as a host that loses
// its power does, and returns once ruralz control serve has exited too.
func (r *Replica) Kill() error {
	p := r.Process()
	if p == nil || p.State() != nil {
		return ErrNotRunning
	}
	children, err := p.Children()
	if err != nil {
		return fmt.Errorf("topology: %s: %w", r.name, err)
	}
	if len(children) == 0 {
		return fmt.Errorf("topology: %s: ruralz control serve runs no ruralz-control%s", r.name, outputTail(p))
	}
	for _, pid := range children {
		child, err := os.FindProcess(pid)
		if err == nil {
			err = child.Kill()
		}
		if err != nil && !errors.Is(err, os.ErrProcessDone) {
			return fmt.Errorf("topology: %s: %w", r.name, err)
		}
	}
	<-p.Done()
	return nil
}

// API returns the base URL of the replica's REST API.
func (r *Replica) API() string { return "https://" + r.host.Port(PortAPI) }

// StreamAddr returns the address Nodes dial.
func (r *Replica) StreamAddr() string { return r.host.Port(PortStream) }

// PeerAddr returns the address the other replicas dial, its RURALZ_ADVERTISE.
func (r *Replica) PeerAddr() string { return r.host.Port(PortPeer) }

// CAFile returns the file with the server CA's certificate that the replica
// keeps beside its port 8090 certificate, for a ruralz command's --ca-file.
func (r *Replica) CAFile() string { return filepath.Join(r.dataDir, "api", "chain.pem") }

// BootstrapCredential returns the bootstrap credential that the first serve
// wrote into the data directory, its designated place.
func (r *Replica) BootstrapCredential() (string, error) {
	b, err := os.ReadFile(filepath.Join(r.dataDir, bootstrapFile))
	if err != nil {
		return "", fmt.Errorf("topology: %s: %w", r.name, err)
	}
	c := strings.TrimSpace(string(b))
	r.t.Secret(bootstrapSecret, c)
	return c, nil
}
