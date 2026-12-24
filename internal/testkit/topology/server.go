// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package topology

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
)

// server is what a Node and a Ruralz Control replica have in common: a
// private directory with a data directory and logs, an admin port with
// credentials, and the processes that serve it, one after another.
type server struct {
	t    *Topology
	name string
	host *Host // nil on the harness's own host

	dir, dataDir, logDir, adminTLSDir string
	tokenPath, metricsTokenPath       string
	operatorToken, metricsToken       string
	gomaxprocs                        int

	mu        sync.Mutex
	adminPort int
	cur       *proc.Process // the process that serves
	procs     []*proc.Process
	starts    int
}

// makeDirs creates the server's directory, its data directory and its log
// directory and what further names below it, and has the teardown scan and keep
// them.
func (s *server) makeDirs(further ...string) error {
	s.dir = filepath.Join(s.t.root, s.name)
	s.dataDir = filepath.Join(s.dir, "data")
	s.logDir = filepath.Join(s.dir, "logs")
	for _, d := range append([]string{s.dir, s.dataDir, s.logDir}, further...) {
		if !filepath.IsAbs(d) {
			d = filepath.Join(s.dir, d)
		}
		if err := os.Mkdir(d, 0o700); err != nil {
			return fmt.Errorf("topology: %s: %w", s.name, err)
		}
	}
	return s.t.keep(place{name: s.name, logDir: s.logDir, dataDir: s.dataDir})
}

// writeAdmin writes the admin port's credentials: the operator and metrics
// tokens, each a canary, and, unless Transport.CleartextAdmin, the TLS
// directory.
func (s *server) writeAdmin() error {
	s.tokenPath = filepath.Join(s.dir, "admin-token")
	s.metricsTokenPath = filepath.Join(s.dir, "metrics-token")
	var err error
	if s.operatorToken, err = s.t.newCanary(s.name + "'s admin operator token"); err != nil {
		return err
	}
	if s.metricsToken, err = s.t.newCanary(s.name + "'s admin metrics token"); err != nil {
		return err
	}
	for path, v := range map[string]string{s.tokenPath: s.operatorToken, s.metricsTokenPath: s.metricsToken} {
		if err := os.WriteFile(path, []byte(v+"\n"), 0o600); err != nil {
			return fmt.Errorf("topology: %s: %w", s.name, err)
		}
	}
	if s.t.cfg.Transport.CleartextAdmin {
		return nil
	}
	return s.writeAdminTLS()
}

// writeAdminTLS writes RURALZ_ADMIN_TLS_DIR: a server certificate from the
// harness's CA for the loopback names and the server's host, its key carrying
// a canary, and the CA as ca.crt, which admits client certificates it issued.
func (s *server) writeAdminTLS() error {
	s.adminTLSDir = filepath.Join(s.dir, "admin-tls")
	if err := os.Mkdir(s.adminTLSDir, 0o700); err != nil {
		return fmt.Errorf("topology: %s: %w", s.name, err)
	}
	hosts := loopbackHosts()
	if s.host != nil {
		hosts = append(hosts, s.host.Addr())
	}
	leaf, err := s.t.ca.Server(hosts...)
	if err != nil {
		return fmt.Errorf("topology: %s: %w", s.name, err)
	}
	for name, data := range map[string][]byte{
		"tls.crt": leaf.CertPEM,
		"tls.key": s.t.WithCanary(leaf.KeyPEM),
		"ca.crt":  s.t.ca.CertPEM,
	} {
		if err := os.WriteFile(filepath.Join(s.adminTLSDir, name), data, 0o600); err != nil {
			return fmt.Errorf("topology: %s: %w", s.name, err)
		}
	}
	return nil
}

// env returns the settings a Node and a replica share: the data directory,
// the admin credentials, the CAs the harness has them trust, and their share
// of the processors.
func (s *server) env() []string {
	env := []string{
		envDataDir + "=" + s.dataDir,
		envAdminTokenFile + "=" + s.tokenPath,
		envMetricsTokenFile + "=" + s.metricsTokenPath,
		"SSL_CERT_FILE=" + s.t.bundle,
	}
	if s.adminTLSDir != "" {
		env = append(env, envAdminTLSDir+"="+s.adminTLSDir)
	}
	if s.gomaxprocs > 0 {
		env = append(env, "GOMAXPROCS="+strconv.Itoa(s.gomaxprocs))
	}
	// Windows sockets need SYSTEMROOT; elsewhere it is unset.
	if v := os.Getenv("SYSTEMROOT"); v != "" {
		env = append(env, "SYSTEMROOT="+v)
	}
	return env
}

// share returns the GOMAXPROCS of one of count servers, 0 for the runtime's
// own choice.
func share(count int) int {
	if count <= 1 {
		return 0
	}
	return max(1, runtime.NumCPU()/count)
}

// start starts the server's process p under the server's name, and under that
// name with a number once it started before, so each start keeps its logs.
func (s *server) start(ctx context.Context, p Program) error {
	s.mu.Lock()
	if s.cur != nil && s.cur.State() == nil {
		s.mu.Unlock()
		return fmt.Errorf("topology: %s runs already", s.name)
	}
	s.starts++
	p.Name = s.name
	if s.starts > 1 {
		p.Name += "-start-" + strconv.Itoa(s.starts)
	}
	s.mu.Unlock()
	started, err := s.launch(ctx, p)
	if err != nil {
		return err
	}
	s.serves(started)
	return nil
}

// launch starts one process of the server on its host.
func (s *server) launch(ctx context.Context, p Program) (*proc.Process, error) {
	p.Host, p.LogDir, p.Clock = s.host, s.logDir, true
	started, err := s.t.launch(ctx, p)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.procs = append(s.procs, started)
	s.mu.Unlock()
	return started, nil
}

// serves makes p the server's serving process.
func (s *server) serves(p *proc.Process) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cur = p
}

// Stop ends the server's process as a process manager does: SIGTERM, which
// starts its Drain, then, on a controllable-clock topology, the topology's
// clock advanced DrainStep at a time until the process exits, at most
// Config.KillAfter, and SIGKILL when it still runs Config.KillAfter of real
// time after the SIGTERM. Advancing moves every process's clock, as the one
// clock does. It returns the process's exit code, -1 when a signal ended it.
func (s *server) Stop(ctx context.Context) (int, error) {
	p := s.Process()
	if p == nil {
		return -1, ErrNotRunning
	}
	s.t.drain(ctx, []*proc.Process{p})
	return p.State().ExitCode(), nil
}

// Signal sends sig to the server's process. SIGSTOP and SIGCONT keep the
// clock consistent: a stopped process misses advances and catches up when
// resumed, so send them through Signal rather than to the process.
func (s *server) Signal(ctx context.Context, sig os.Signal) error {
	p := s.Process()
	if p == nil {
		return ErrNotRunning
	}
	return s.t.signal(ctx, p, sig)
}

// Name returns the server's name, such as "node-1" or "control-1".
func (s *server) Name() string { return s.name }

// Host returns the host of a Network the server runs on, nil for the
// harness's own.
func (s *server) Host() *Host { return s.host }

// DataDir returns RURALZ_DATA_DIR.
func (s *server) DataDir() string { return s.dataDir }

// LogDir returns the directory of the server's process logs.
func (s *server) LogDir() string { return s.logDir }

// AdminPort returns the admin port.
func (s *server) AdminPort() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.adminPort
}

// AdminURL returns the admin port's base URL, https unless
// Transport.CleartextAdmin.
func (s *server) AdminURL() string {
	scheme := "https"
	if s.adminTLSDir == "" {
		scheme = "http"
	}
	return scheme + "://" + net.JoinHostPort(s.address(), strconv.Itoa(s.AdminPort()))
}

// address is where the harness reaches the server.
func (s *server) address() string {
	if s.host == nil {
		return "127.0.0.1"
	}
	return s.host.Addr()
}

// OperatorToken returns the admin operator token (a canary).
func (s *server) OperatorToken() string { return s.operatorToken }

// MetricsToken returns the admin metrics token (a canary).
func (s *server) MetricsToken() string { return s.metricsToken }

// TokenFile returns RURALZ_ADMIN_TOKEN_FILE, for a ruralz command's
// --admin-token-file.
func (s *server) TokenFile() string { return s.tokenPath }

// Process returns the process that serves, nil before the first start.
func (s *server) Process() *proc.Process {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur
}

// Processes returns every process the server started, handover successors
// included, in start order.
func (s *server) Processes() []*proc.Process {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.procs)
}

// running returns the server's processes that have not exited.
func (s *server) running() []*proc.Process {
	return slices.DeleteFunc(s.Processes(), func(p *proc.Process) bool { return p.State() != nil })
}
