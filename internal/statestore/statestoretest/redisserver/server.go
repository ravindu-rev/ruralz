// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package redisserver

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/statestore"
)

// Start starts a deployment of kind k for tb; it stops when tb ends.
// When k's flavor cannot run here (no redis-server; no Docker daemon, or
// a cluster or sentinel container on a host other than Linux), Start
// fails tb if EnvStateStore selects that flavor and skips tb with the
// reason if not; a process kind runs wherever a redis-server is found,
// selected or not, and a container kind only when selected. Start also
// fails tb on an invalid EnvRedisServer or EnvStateStore, invalid Options
// or a failed start.
func Start(tb testing.TB, k Kind, o Options) *Deployment {
	tb.Helper()
	d, skip, err := start(tb, realHost(), k, o)
	switch {
	case err != nil:
		tb.Fatalf("redisserver: start %s: %v", k, err)
	case skip != "":
		tb.Skipf("redisserver: %s skipped: %s", k, skip)
	}
	return d
}

// start starts k, or returns why it skips.
func start(tb testing.TB, h host, k Kind, o Options) (*Deployment, string, error) {
	if k.Flavor() == FlavorNone {
		return nil, "", fmt.Errorf("redisserver: unknown kind %q", string(k))
	}
	if err := o.validate(k); err != nil {
		return nil, "", err
	}
	path, skip, err := h.gate(tb.Context(), k)
	if err != nil || skip != "" {
		return nil, skip, err
	}
	var d *Deployment
	if k.Flavor() == FlavorProcess {
		d, err = startProcess(&launcher{tb: tb, path: path, env: childEnv(), ports: heldPort(tb)}, k, o)
	} else {
		d, err = startContainer(tb, k)
	}
	return d, "", err
}

// access is how clients reach the servers of a deployment.
type access struct {
	scheme string // "redis", or "rediss" with TLS
	user   *User  // the URL's credentials; nil without users
	dial   dialOptions
}

// buildURL returns the State Store URL of addrs in the rueidis form the
// configuration model names: one endpoint for a standalone deployment,
// the first seed then "addr" parameters for a cluster, and for a sentinel
// deployment its sentinels the same way, then master_set.
func buildURL(a access, addrs []string, masterSet string) string {
	u := url.URL{Scheme: a.scheme, Host: addrs[0]}
	if a.user != nil {
		u.User = url.UserPassword(a.user.Name, a.user.Password)
	}
	var q []string
	for _, addr := range addrs[1:] {
		q = append(q, "addr="+addr)
	}
	if masterSet != "" {
		q = append(q, "master_set="+url.QueryEscape(masterSet))
	}
	u.RawQuery = strings.Join(q, "&")
	return u.String()
}

// clusterPrimaries is the number of primaries of the cluster kinds.
const clusterPrimaries = 3

// errNotSentinel is returned by Failover outside the sentinel kinds, and
// errSentinelPromote by Promote within them.
var (
	errNotSentinel     = errors.New("redisserver: Failover needs a sentinel kind")
	errSentinelPromote = errors.New("redisserver: a sentinel deployment fails over with Failover, not Promote")
)

// Deployment is a running State Store: one primary (and an optional
// replica), the three primaries of a cluster, or a primary, its replica
// and a sentinel monitoring them. Its methods are safe for concurrent
// use.
type Deployment struct {
	kind   Kind
	acc    access
	caFile string

	mu        sync.Mutex
	nodes     []*Server // standalone, sentinel: the primary; cluster: the primaries in slot order
	replica   *Server
	sentinels []*Server
	masterSet string // the sentinel kinds' MasterSet
}

// Kind returns the deployment's kind.
func (d *Deployment) Kind() Kind { return d.kind }

// Topology returns standalone, cluster or sentinel, for
// stateStore.topology.
func (d *Deployment) Topology() statestore.Topology { return d.kind.Topology() }

// VectorSearch reports whether the deployment's servers offer the vector
// search of the Semantic Cache: a local redis-server does by its version. A
// kind with valkey-search whose servers have not loaded it is an error.
func (d *Deployment) VectorSearch(ctx context.Context) (bool, error) {
	info, err := d.Primary().Info(ctx, "server")
	if err != nil || !offersVectorSearch(d.kind, info) {
		return false, err
	}
	if d.kind.Image() != ImageValkeySearch {
		return true, nil
	}
	for _, s := range d.nodes {
		v, err := s.Do(ctx, "INFO", "modules")
		if err == nil {
			err = checkSearch(d.kind, v.Str)
		}
		if err != nil {
			return false, err
		}
	}
	return true, nil
}

// URL returns the stateStore.url of the deployment, with the first
// user's credentials: redis://host:port, rediss:// with TLS, for a
// cluster the seeds as in rediss://host:port?addr=host:port&addr=host:port,
// and for a sentinel deployment its sentinel and the master set, as in
// rediss://host:port?master_set=ruralz. It names the addresses
// Options.Announce returned, if any.
func (d *Deployment) URL() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	servers := d.nodes
	if len(d.sentinels) > 0 {
		servers = d.sentinels
	}
	addrs := make([]string, len(servers))
	for i, n := range servers {
		addrs[i] = n.client
	}
	return buildURL(d.acc, addrs, d.masterSet)
}

// Failover makes the sentinel fail the master set over to the replica
// (SENTINEL FAILOVER) and waits until the sentinel names the replica and
// the replica reports role master. Primary then returns it, and Replica
// the former primary, which the sentinel turns into its replica. Only the
// sentinel kinds fail over this way.
func (d *Deployment) Failover(ctx context.Context) error {
	d.mu.Lock()
	if len(d.sentinels) == 0 || d.replica == nil {
		d.mu.Unlock()
		return errNotSentinel
	}
	s, primary, replica, set := d.sentinels[0], d.nodes[0], d.replica, d.masterSet
	d.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	if _, err := s.Do(ctx, "SENTINEL", "FAILOVER", set); err != nil {
		return err
	}
	if err := waitUntil(ctx, s.name+" to promote "+replica.name, func(ctx context.Context) error {
		got, err := masterAddr(ctx, s, set)
		if err != nil {
			return err
		}
		if got != replica.addr {
			return fmt.Errorf("the sentinel names %s", got)
		}
		info, err := replica.Info(ctx, "replication")
		if err != nil {
			return err
		}
		if info["role"] != "master" {
			return fmt.Errorf("%s has role %q", replica.name, info["role"])
		}
		return nil
	}); err != nil {
		return err
	}
	d.mu.Lock()
	d.nodes[0], d.replica = replica, primary
	d.mu.Unlock()
	return nil
}

// Primary returns the standalone primary, or a cluster's first primary.
func (d *Deployment) Primary() *Server {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.nodes[0]
}

// Nodes returns the primaries: one, or a cluster's three in slot order.
func (d *Deployment) Nodes() []*Server {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]*Server(nil), d.nodes...)
}

// Replica returns the replica of Options.Replica or of a sentinel kind;
// nil without one and after Promote.
func (d *Deployment) Replica() *Server {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.replica
}

// Promote makes the replica the primary (REPLICAOF NO ONE), the scripted
// failover of the process flavor: Primary returns it from then on, and
// Replica returns nil. The former primary keeps running, unchanged,
// unless the test killed it; a proxy standing for the primary's endpoint
// is switched by the test (SetUpstream). A sentinel deployment fails over
// with Failover.
func (d *Deployment) Promote(ctx context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.sentinels) > 0 {
		return errSentinelPromote
	}
	r := d.replica
	if r == nil {
		return errNoReplica
	}
	if _, err := r.Do(ctx, "REPLICAOF", "NO", "ONE"); err != nil {
		return err
	}
	d.nodes[0], d.replica = r, nil
	return nil
}

// CAFile returns the PEM file of the CA that issued the servers'
// certificates under Options.TLS ("" without TLS): a bundle for
// SSL_CERT_FILE, so a child process trusts the servers.
func (d *Deployment) CAFile() string { return d.caFile }

// ClientTLS returns a client configuration trusting the servers under
// Options.TLS; nil without TLS.
func (d *Deployment) ClientTLS() *tls.Config {
	if d.acc.dial.tls == nil {
		return nil
	}
	return d.acc.dial.tls.Clone()
}

// Server is one server of a deployment: a redis-server process or a
// container. Its methods are safe for concurrent use.
type Server struct {
	name   string
	addr   string // what the test process dials
	client string // what clients are given (Options.Announce), else addr
	acc    access

	// The process flavor.
	l    *launcher
	node nodeConfig
	mu   sync.Mutex // guards proc
	proc serverProc
}

// Name returns the server's name, such as "redis-server-cluster-1".
func (s *Server) Name() string { return s.name }

// Addr returns the address the test process dials ("host:port").
func (s *Server) Addr() string { return s.addr }

// ClientAddr returns the address clients are given: the one
// Options.Announce returned, else Addr.
func (s *Server) ClientAddr() string { return s.client }

// Dial opens an admin connection to the server, over TLS and
// authenticated as the deployment requires.
func (s *Server) Dial(ctx context.Context) (*Conn, error) { return dialConn(ctx, s.addr, s.acc.dial) }

// Do runs one command on a fresh admin connection.
func (s *Server) Do(ctx context.Context, args ...string) (Value, error) {
	c, err := s.Dial(ctx)
	if err != nil {
		return Value{}, err
	}
	defer func() { _ = c.Close() }()
	return c.Do(ctx, args...)
}

// Info runs INFO section and returns its fields.
func (s *Server) Info(ctx context.Context, section string) (map[string]string, error) {
	v, err := s.Do(ctx, "INFO", section)
	if err != nil {
		return nil, err
	}
	return parseInfo(v.Str), nil
}

// Kill kills a redis-server process (SIGKILL on Linux) and waits for it
// to exit; the process flavor's "primary killed" fault. Killing an exited
// process is not an error. Containers return errors.ErrUnsupported.
func (s *Server) Kill(ctx context.Context) error {
	if s.l == nil {
		return fmt.Errorf("redisserver: kill %s: %w", s.name, errors.ErrUnsupported)
	}
	s.mu.Lock()
	p := s.proc
	s.mu.Unlock()
	if err := p.kill(ctx); err != nil {
		return fmt.Errorf("redisserver: kill %s: %w", s.name, err)
	}
	return nil
}
