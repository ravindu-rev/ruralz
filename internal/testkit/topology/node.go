// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package topology

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest/respproxy"
	"github.com/ravindu-rev/ruralz/internal/testkit/faultproxy"
	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
)

// Process settings the harness gives Nodes and replicas (pack section 2).
//
//nolint:gosec // G101: environment variable names, not credentials.
const (
	envConfig           = "RURALZ_CONFIG"
	envDataDir          = "RURALZ_DATA_DIR"
	envSecretRoot       = "RURALZ_SECRET_ROOT"
	envAdminTokenFile   = "RURALZ_ADMIN_TOKEN_FILE"
	envMetricsTokenFile = "RURALZ_ADMIN_METRICS_TOKEN_FILE"
	envAdminTLSDir      = "RURALZ_ADMIN_TLS_DIR"
	envMACKeyFile       = "RURALZ_STATE_STORE_MAC_KEY_FILE"
	envBindLoopback     = "RURALZ_BIND_LOOPBACK"
	envFetchAllow       = "RURALZ_FETCH_ALLOW"
	envEnrollmentToken  = "RURALZ_ENROLLMENT_TOKEN_FILE"
	envStateStoreURL    = "RURALZ_STATE_STORE_URL"
	envAdvertise        = "RURALZ_ADVERTISE"
	// fetchAllowLoopback lets Nodes reach the loopback mocks, as ruralz
	// dev run sets it.
	fetchAllowLoopback = "127.0.0.0/8,::1"
)

// NodeOptions configure Nodes.
type NodeOptions struct {
	// Bundle is the rendered Bundle the Node serves, the YAML output of
	// ruralz bundle render, holding exactly one Gateway. Required without
	// Source.
	Bundle []byte
	// Pinned are the files that Bundle pins, by the paths of their pins:
	// they stand beside the test render, where a Node looks for those of a
	// one-file Bundle. Node.WritePinned changes them.
	Pinned map[string][]byte
	// Source is the Node's RURALZ_CONFIG in place of a test render of
	// Bundle: ruralz-control://HOST:PORT, the address of a replica or a
	// balancer, or an oci:// reference. The harness rewrites nothing that
	// Ruralz Control or a registry delivers, so such a Node is added by
	// itself and needs Host, where the ports of the Bundle are its own, and
	// the test supplies the values of the Bundle's secret references through
	// Env.
	Source string
	// Host is the host of a Network that a Node with Source runs on, on
	// every interface, as in production.
	Host *Host
	// EnrollmentToken is what the file RURALZ_ENROLLMENT_TOKEN_FILE names
	// holds at first, a secret Topology.Secret or a canary registered; a
	// Node in Control mode has the file named with or without one.
	EnrollmentToken string
	// StateStore names the State Store (StartStateStore) whose URL a Node
	// with Source gets in RURALZ_STATE_STORE_URL, through its own proxies.
	StateStore string
	// AdminPort is the admin.port of the Bundle that a Node with Source
	// gets; 0 is DefaultAdminPort.
	AdminPort int
	// Secrets maps secretRef references, "provider:name" or
	// "provider:name#key" as internal/secret.Ref prints them, to values,
	// each carrying a canary (Topology.Canary, WithCanary,
	// ServerCertificate). The value of "provider:name" is the whole file,
	// which keyed references read as a JSON object; otherwise the file is
	// a JSON object of the keyed references' values. A reference without a
	// value gets a fresh canary, kept across re-renders.
	Secrets map[string][]byte
	// AuthoredSecrets lists references the test render keeps as authored,
	// "provider:name#key" for one reference or "provider:name" for every
	// key of a name: the harness neither rewrites them to files under
	// RURALZ_SECRET_ROOT nor writes their values, so a case can exercise
	// the env provider and the secret root and file mode rules. The test
	// supplies their values, an environment variable through Env or a
	// file it writes, each carrying a canary.
	AuthoredSecrets []string
	// StateStoreURLs maps references to State Store names
	// (StartStateStore): each holds that State Store's URL through the
	// Node's own proxies, with the ACL user's password canary.
	StateStoreURLs map[string]string
	// MACKey, when set, is the content of the Node's
	// RURALZ_STATE_STORE_MAC_KEY_FILE; it must carry a canary (a
	// Topology.Canary alone is a 41-byte key).
	MACKey []byte
	// Env is added to the Node process's environment after Config.Env.
	Env []string
	// NoWait returns once the process started, without waiting for
	// /readyz.
	NoWait bool
}

// Node is one ruralzd of the topology: its private directory, its test
// render or the source of its configuration, and its processes, a handover
// successor beside the holder included. Its methods are safe for concurrent
// use.
type Node struct {
	server
	opts NodeOptions

	configPath, secretRoot, macKeyPath, enrollmentPath string

	// Guarded by server.mu.
	ports      map[string]int // listener name to port, kept across renders
	render     *Render
	secrets    map[string][]byte // reference to value
	storeURLs  map[string]string // reference to State Store URL
	links      map[string]*storeLink
	successors int
	snapshots  []byte // /debug/snapshots fetched at teardown
}

// AddNodes adds n Nodes on the same options, named node-1, node-2 and so
// on in creation order, starts them and, unless o.NoWait, waits until each
// is ready. With more than one Node or replica in the topology, each new
// Node runs with GOMAXPROCS max(1, CPUs / count).
func (t *Topology) AddNodes(ctx context.Context, n int, o NodeOptions) ([]*Node, error) {
	if n < 1 {
		return nil, fmt.Errorf("topology: AddNodes(%d)", n)
	}
	if err := t.checkNodeOptions(n, o); err != nil {
		return nil, err
	}
	t.mu.Lock()
	if t.torn {
		t.mu.Unlock()
		return nil, errTorn
	}
	first := len(t.nodes)
	nodes := make([]*Node, n)
	for i := range nodes {
		nodes[i] = &Node{
			server: server{t: t, name: "node-" + strconv.Itoa(first+i+1), host: o.Host}, opts: o,
			ports: map[string]int{}, secrets: map[string][]byte{}, storeURLs: map[string]string{}, links: map[string]*storeLink{},
		}
	}
	t.nodes = append(t.nodes, nodes...)
	count := len(t.nodes) + len(t.replicas)
	t.mu.Unlock()
	for _, node := range nodes {
		node.gomaxprocs = share(count)
		if err := node.prepare(ctx); err != nil {
			return nil, err
		}
		if err := node.Start(ctx); err != nil {
			return nil, err
		}
	}
	if !o.NoWait {
		for _, node := range nodes {
			if err := node.WaitReady(ctx); err != nil {
				return nil, err
			}
		}
	}
	return nodes, nil
}

// checkNodeOptions refuses options that n Nodes cannot run on.
func (t *Topology) checkNodeOptions(n int, o NodeOptions) error {
	switch {
	case o.Source == "" && len(o.Bundle) == 0:
		return errors.New("topology: NodeOptions.Bundle is empty")
	case o.Source == "" && (o.Host != nil || o.EnrollmentToken != "" || o.StateStore != "" || o.AdminPort != 0):
		return errors.New("topology: NodeOptions.Host, EnrollmentToken, StateStore and AdminPort are for a Node with Source")
	case o.Source != "" && (len(o.Bundle) > 0 || len(o.Pinned) > 0 || len(o.Secrets) > 0 || len(o.StateStoreURLs) > 0):
		return errors.New("topology: a Node with NodeOptions.Source has no test render of a Bundle, whose secret references the harness could supply")
	case o.Source != "" && (n != 1 || o.Host == nil):
		return errors.New("topology: a Node with NodeOptions.Source is added by itself, on a Host of its own")
	case o.MACKey != nil && !t.canaries.carries(o.MACKey):
		return errors.New("topology: NodeOptions.MACKey carries no canary from Topology.Canary")
	case o.EnrollmentToken != "" && !t.canaries.carries([]byte(o.EnrollmentToken)):
		return errors.New("topology: NodeOptions.EnrollmentToken is no secret that Topology.Secret or Topology.Canary registered")
	}
	return t.checkSecretEnv(slices.Concat(t.cfg.Env, o.Env))
}

// prepare creates the Node's directory, credentials, State Store links
// and first test render.
func (n *Node) prepare(ctx context.Context) error {
	if err := n.makeDirs("secrets", "config"); err != nil {
		return err
	}
	n.configPath = filepath.Join(n.dir, "config", "bundle.yaml")
	n.secretRoot = filepath.Join(n.dir, "secrets")
	if err := n.writeAdmin(); err != nil {
		return err
	}
	if n.opts.MACKey != nil {
		n.macKeyPath = filepath.Join(n.dir, "mac-key")
		if err := os.WriteFile(n.macKeyPath, n.opts.MACKey, 0o600); err != nil {
			return fmt.Errorf("topology: %s: %w", n.name, err)
		}
	}
	if n.opts.Source != "" {
		return n.prepareSource(ctx)
	}
	for ref, store := range n.opts.StateStoreURLs {
		link, err := n.link(ctx, store)
		if err != nil {
			return fmt.Errorf("secret %s: %w", ref, err)
		}
		n.mu.Lock()
		n.storeURLs[ref] = link.url
		n.mu.Unlock()
	}
	if err := n.WritePinned(n.opts.Pinned); err != nil {
		return err
	}
	_, err := n.Reload(ctx, n.opts.Bundle)
	return err
}

// PinnedPath returns where the file that a Bundle pins at the path file
// stands, beside the Node's test render.
func (n *Node) PinnedPath(file string) string {
	return filepath.Join(filepath.Dir(n.configPath), filepath.FromSlash(file))
}

// WritePinned writes files, by the paths of their pins, beside the Node's
// test render, each by an atomic rename: before a Reload with a Bundle that
// pins them, as ruralz dev run copies them before it swaps its render.
func (n *Node) WritePinned(files map[string][]byte) error {
	for file, data := range files {
		path := n.PinnedPath(file)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return fmt.Errorf("topology: %s: %w", n.name, err)
		}
		if err := replaceFile(path, data); err != nil {
			return fmt.Errorf("topology: %s: %w", n.name, err)
		}
	}
	return nil
}

// prepareSource prepares a Node whose configuration comes from
// NodeOptions.Source.
func (n *Node) prepareSource(ctx context.Context) error {
	n.adminPort = cmp.Or(n.opts.AdminPort, DefaultAdminPort)
	if strings.HasPrefix(n.opts.Source, "ruralz-control://") {
		n.enrollmentPath = filepath.Join(n.dir, "enrollment-token")
		if n.opts.EnrollmentToken != "" {
			if err := n.SetEnrollmentToken(n.opts.EnrollmentToken); err != nil {
				return err
			}
		}
	}
	if n.opts.StateStore == "" {
		return nil
	}
	_, err := n.link(ctx, n.opts.StateStore)
	return err
}

// link starts the Node's proxies in front of the State Store store.
func (n *Node) link(ctx context.Context, store string) (*storeLink, error) {
	s, ok := n.t.stateStore(store)
	if !ok {
		return nil, fmt.Errorf("topology: %s names no State Store %q", n.name, store)
	}
	l, err := s.link(ctx, n)
	if err != nil {
		return nil, err
	}
	n.mu.Lock()
	n.links[store] = l
	n.mu.Unlock()
	return l, nil
}

// SetEnrollmentToken writes token, a secret Topology.Secret registered, to
// the file RURALZ_ENROLLMENT_TOKEN_FILE names, as an operator does who gives
// the Node a new one; the Node reads it at each Enrollment.
func (n *Node) SetEnrollmentToken(token string) error {
	if n.enrollmentPath == "" {
		return fmt.Errorf("topology: %s is not in Control mode", n.name)
	}
	if !n.t.canaries.carries([]byte(token)) {
		return fmt.Errorf("topology: %s: the enrollment token is no secret that Topology.Secret registered", n.name)
	}
	if err := replaceFile(n.enrollmentPath, []byte(token+"\n")); err != nil {
		return fmt.Errorf("topology: %s: %w", n.name, err)
	}
	return nil
}

// replaceFile writes path, replacing it at once.
func replaceFile(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// env returns the Node process's complete environment.
func (n *Node) env() []string {
	env := append(n.server.env(), envSecretRoot+"="+n.secretRoot)
	if n.opts.Source == "" {
		env = append(env, envConfig+"="+n.configPath, envBindLoopback+"=true", envFetchAllow+"="+fetchAllowLoopback)
	} else {
		env = append(env, envConfig+"="+n.opts.Source, envFetchAllow+"="+n.host.network.Prefix().String())
	}
	if n.enrollmentPath != "" {
		env = append(env, envEnrollmentToken+"="+n.enrollmentPath)
	}
	if n.macKeyPath != "" {
		env = append(env, envMACKeyFile+"="+n.macKeyPath)
	}
	n.mu.Lock()
	if l := n.links[n.opts.StateStore]; n.opts.StateStore != "" && l != nil {
		env = append(env, envStateStoreURL+"="+l.url)
	}
	extra := slices.Clone(n.opts.Env)
	n.mu.Unlock()
	env = append(env, n.t.cfg.Env...)
	return append(env, extra...)
}

// SetEnv replaces the settings of NodeOptions.Env, which the Node's next
// Start or Handover gives its process.
func (n *Node) SetEnv(env []string) error {
	if err := n.t.checkSecretEnv(env); err != nil {
		return err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.opts.Env = slices.Clone(env)
	return nil
}

// Start starts the Node's process again after Stop or a signal ended it, as
// a process manager restarts it: the same directories, configuration and
// environment, and the topology's clock. It returns once the process
// started.
func (n *Node) Start(ctx context.Context) error {
	return n.start(ctx, Program{Path: n.t.cfg.Binary, Env: n.env()})
}

// Handover starts a successor process of the Node, as an in-place
// Zero-Downtime Upgrade does: the same binary, environment, directory,
// ports and test render, and the topology's clock. It returns once the
// process started; the processes then hand over between themselves, the
// test advancing the clock through the linger and the Drain and waiting
// with WaitHolder and the old process's Wait.
func (n *Node) Handover(ctx context.Context) (*proc.Process, error) {
	n.mu.Lock()
	n.successors++
	name := n.name + "-successor-" + strconv.Itoa(n.successors)
	n.mu.Unlock()
	return n.launch(ctx, Program{Name: name, Path: n.t.cfg.Binary, Env: n.env()})
}

// WaitHolder waits, within Config.ReadyTimeout, until p holds the Node's
// data-directory lock, read from holder.json, and makes p the Node's
// serving process: the end of a handover to p.
func (n *Node) WaitHolder(ctx context.Context, p *proc.Process) error {
	ctx, cancel := context.WithTimeout(ctx, n.t.cfg.ReadyTimeout)
	defer cancel()
	for {
		h, err := nodedir.ReadHolderAt(n.dataDir)
		if err == nil && h.PID == p.PID() {
			n.serves(p)
			return nil
		}
		select {
		case <-p.Done():
			return fmt.Errorf("topology: %s exited (%v) before holding the lock%s", p.Name(), p.State(), outputTail(p))
		case <-ctx.Done():
			if err != nil {
				return fmt.Errorf("topology: %s does not hold the lock of %s: %w (holder.json: %w)", p.Name(), n.name, ctx.Err(), err)
			}
			return fmt.Errorf("topology: %s does not hold the lock of %s: %w (holder.json: %+v)", p.Name(), n.name, ctx.Err(), h)
		case <-time.After(PollInterval):
		}
	}
}

// Reload re-renders the Node's test render from rendered, keeping each
// listener's port and adding ports for new listeners, writes any new
// secret file, then replaces RURALZ_CONFIG by an atomic rename, as ruralz
// dev run swaps its render. A controllable-clock Node sees the swap at its
// watcher's next poll, which the test reaches by advancing the clock 1 s,
// or at once on SIGHUP; WaitRevision then waits for the activation.
func (n *Node) Reload(ctx context.Context, rendered []byte) (*Render, error) {
	if n.opts.Source != "" {
		return nil, fmt.Errorf("topology: %s has no test render: its configuration comes from %s", n.name, n.opts.Source)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	r, err := n.renderBundle(ctx, rendered)
	if err != nil {
		return nil, err
	}
	if err := n.writeSecrets(r.Secrets); err != nil {
		return nil, err
	}
	if err := replaceFile(n.configPath, r.Bytes); err != nil {
		return nil, fmt.Errorf("topology: %s: %w", n.name, err)
	}
	n.render = r
	n.t.t.Logf("topology: %s: %s (test render %s)\n%s", n.name, DisplayRevision(r.Revision), DisplayRevision(r.TestDigest), r.Mapping())
	return r, nil
}

// SecretRoot returns RURALZ_SECRET_ROOT.
func (n *Node) SecretRoot() string { return n.secretRoot }

// Render returns the current test render, nil for a Node with
// NodeOptions.Source.
func (n *Node) Render() *Render {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.render
}

// TestDigest returns the current test render's digest, which the Node
// reports; "" without a test render.
func (n *Node) TestDigest() string {
	r := n.Render()
	if r == nil {
		return ""
	}
	return r.TestDigest
}

// Port returns the port of the listener name.
func (n *Node) Port(name string) (int, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	p, ok := n.ports[name]
	return p, ok
}

// Addr returns the loopback address of the listener name, "" for none.
func (n *Node) Addr(name string) string {
	p, ok := n.Port(name)
	if !ok {
		return ""
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(p))
}

// URL returns the base URL of the listener name, by its protocol, "" for
// none.
func (n *Node) URL(name string) string {
	r := n.Render()
	if r == nil {
		return ""
	}
	for _, l := range r.Listeners {
		if l.Name == name {
			return l.Protocol + "://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(l.Port))
		}
	}
	return ""
}

// SecretPath returns the file the test render maps the reference ref to.
func (n *Node) SecretPath(ref string) (string, bool) {
	r := n.Render()
	if r == nil {
		return "", false
	}
	for _, s := range r.Secrets {
		if s.Ref == ref {
			return s.Path, true
		}
	}
	return "", false
}

// StateStoreProxy returns the fault proxies in front of the State Store
// store for this Node, one per URL endpoint.
func (n *Node) StateStoreProxy(store string) ([]*faultproxy.Proxy, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	l, ok := n.links[store]
	if !ok {
		return nil, false
	}
	return slices.Clone(l.fault), true
}

// StateStoreURL returns the URL of the State Store store through this
// Node's own proxies, the value its NodeOptions.StateStoreURLs references
// hold, carrying the ACL user's password canary: what a test writes into
// a file secret to move the Node to that State Store.
func (n *Node) StateStoreURL(store string) (string, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	l, ok := n.links[store]
	if !ok {
		return "", false
	}
	return l.url, true
}

// RESPProxy returns the counting RESP proxies in front of the State Store
// store for this Node, with StateStoreOptions.RESPProxy.
func (n *Node) RESPProxy(store string) ([]*respproxy.Proxy, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	l, ok := n.links[store]
	if !ok || len(l.resp) == 0 {
		return nil, false
	}
	return slices.Clone(l.resp), true
}
