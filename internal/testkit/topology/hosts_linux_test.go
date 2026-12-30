// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package topology

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest/redisserver"
	"github.com/ravindu-rev/ruralz/internal/testkit/faultproxy"
	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
)

// Tests for what runs on hosts of a test's networks: Ruralz Control
// replicas, Nodes whose configuration comes from it, ruralz commands and the
// programs of a service manager, each with the guarantees a Node on the
// loopback interface has.

// onHosts runs the calling test in a network and a PID namespace of its own
// and reports true there. It skips where the kernel refuses them.
func onHosts(t *testing.T) bool {
	t.Helper()
	if proc.NetNSChild(t) {
		return true
	}
	_, err := proc.RunInNetNS(t.Context(), proc.NetNSOptions{
		TestName: t.Name(), PID: true, User: os.Geteuid() != 0, Args: []string{"-test.timeout=2m"},
	})
	switch {
	case errors.Is(err, proc.ErrNamespace), errors.Is(err, proc.ErrChildSkipped), errors.Is(err, errors.ErrUnsupported):
		t.Skip(err)
	case err != nil:
		t.Fatal(err)
	}
	return false
}

// withCLI makes the test binary the topology's ruralz too.
func withCLI(c *Config) { c.CLI = c.Binary }

// network adds a network or fails the test.
func network(t *testing.T, topo *Topology, name string) *Network {
	t.Helper()
	n, err := topo.AddNetwork(name)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// host adds a host or fails the test.
func host(t *testing.T, n *Network, name string) *Host {
	t.Helper()
	h, err := n.AddHost(name)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// ruralz runs a command of the fake ruralz or fails the test.
func ruralz(t *testing.T, topo *Topology, c Command) CommandResult {
	t.Helper()
	res, err := topo.Ruralz(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// logs returns what the process name of the server logged.
func logs(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name+".out")) //nolint:gosec // G304: a log the harness wrote.
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Hosts of one network reach each other and the harness, and nothing of
// another network but what a balancer passes on.
func TestNetworks(t *testing.T) {
	if !onHosts(t) {
		return
	}
	topo := standinTopology(t)
	site, vendor := network(t, topo, "site"), network(t, topo, "vendor")
	a, b, c := host(t, site, "a"), host(t, site, "b"), host(t, vendor, "c")
	if got := site.Prefix().String(); got != "10.77.1.0/24" || site.Addr() != "10.77.1.1" || a.Port(80) != "10.77.1.10:80" {
		t.Errorf("site is %s, the harness %s and its first host %s", got, site.Addr(), a.Addr())
	}
	if a.Addr() == b.Addr() || c.Network() != vendor || c.Name() != "c" {
		t.Errorf("hosts %s, %s and %s", a.Addr(), b.Addr(), c.Addr())
	}
	listen := func(h *Host) string {
		var ln net.Listener
		if err := h.Do(func() error {
			var err error
			ln, err = (&net.ListenConfig{}).Listen(t.Context(), "tcp", h.Port(9000))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				_, _ = conn.Write([]byte(h.Name()))
				_ = conn.Close()
			}
		}()
		return h.Port(9000)
	}
	read := func(from *Host, addr string) (string, error) {
		conn, err := from.Dial(t.Context(), addr)
		if err != nil {
			return "", err
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetDeadline(time.Now().Add(30 * time.Second)) // a hang guard only
		buf := make([]byte, 8)
		n, err := conn.Read(buf)
		return string(buf[:n]), err
	}
	inSite, inVendor := listen(b), listen(c)
	if got, err := read(a, inSite); err != nil || got != "b" {
		t.Errorf("a host of the network answered %q, %v", got, err)
	}
	if _, err := read(a, inVendor); !errors.Is(err, syscall.ENETUNREACH) {
		t.Errorf("a host of another network: %v, want no route", err)
	}
	if _, err := read(a, net.JoinHostPort(vendor.Addr(), "9000")); !errors.Is(err, syscall.ENETUNREACH) {
		t.Errorf("the harness in another network: %v, want no route", err)
	}
	p, err := site.StartBalancer(9001, inVendor)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := read(a, net.JoinHostPort(site.Addr(), "9001")); err != nil || got != "c" {
		t.Errorf("the balancer answered %q, %v", got, err)
	}
	if err := p.SetMode(faultproxy.Reset{}); err != nil {
		t.Fatal(err)
	}
	if got, err := read(a, net.JoinHostPort(site.Addr(), "9001")); err == nil {
		t.Errorf("a balancer that is away answered %q", got)
	}

	// What listens at the harness's address in another network answers the
	// hosts that reach it, which lead to no host there.
	shared, err := vendor.StartBalancer(9002, inVendor)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Reach(vendor); err != nil {
		t.Fatal(err)
	}
	if got, err := read(a, shared.Addr()); err != nil || got != "c" {
		t.Errorf("the harness in a network that the host reaches answered %q, %v", got, err)
	}
	for _, d := range []struct {
		from *Host
		addr string
	}{{b, shared.Addr()}, {a, inVendor}} {
		if _, err := read(d.from, d.addr); !errors.Is(err, syscall.ENETUNREACH) {
			t.Errorf("%s to %s: %v, want no route", d.from.Name(), d.addr, err)
		}
	}
	if err := a.Reach(vendor); !errors.Is(err, syscall.EEXIST) {
		t.Errorf("a second route to the same address: %v, want that it exists", err)
	}
}

// A Node whose configuration Ruralz Control delivers runs on a host of its
// own with the settings of production: its ports on every interface, the
// enrollment token in a file and the State Store through its own proxy.
func TestNodeWithSource(t *testing.T) {
	if !onHosts(t) {
		return
	}
	topo := standinTopology(t)
	site := network(t, topo, "site")
	topo.StartStateStore("state", StateStoreOptions{Kind: redisserver.Process})
	topo.Secret("the enrollment token", "rznode1.first")
	node := addNodes(t, topo, 1, NodeOptions{
		Source: "ruralz-control://10.77.1.1:8091", Host: host(t, site, "a"), EnrollmentToken: "rznode1.first", StateStore: "state",
	})[0]
	m := waitLine(t, node, `source (\S+) token file (\S+)\n`)
	token, err := os.ReadFile(m[2])
	if m[1] != "ruralz-control://10.77.1.1:8091" || err != nil || string(token) != "rznode1.first\n" || strings.HasPrefix(m[2], node.SecretRoot()) {
		t.Errorf("the Node read %v, whose token file holds %q, %v", m, token, err)
	}
	if m := waitLine(t, node, `RURALZ_BIND_LOOPBACK=(\S*) RURALZ_FETCH_ALLOW=(\S+) `); m[1] != "" || m[2] != "10.77.1.0/24" {
		t.Errorf("the Node's settings %q", m[0])
	}
	if node.AdminURL() != "https://10.77.1.10:9901" || node.Render() != nil || node.TestDigest() != "" || node.URL("http") != "" {
		t.Errorf("admin %s, render %v, test digest %q, URL %q", node.AdminURL(), node.Render(), node.TestDigest(), node.URL("http"))
	}
	url, ok := node.StateStoreURL("state")
	if !ok || !strings.HasPrefix(url, "rediss://ruralz:") || !strings.Contains(url, "@10.77.1.1:") {
		t.Errorf("the State Store's URL is %q", url)
	}
	if err := node.SetEnrollmentToken("rznode1.unregistered"); err == nil {
		t.Error("SetEnrollmentToken with a value the leak scan does not know: want an error")
	}
	topo.Secret("the next enrollment token", "rznode1.second")
	if err := node.SetEnrollmentToken("rznode1.second"); err != nil {
		t.Fatal(err)
	}
	if token, err := os.ReadFile(m[2]); err != nil || string(token) != "rznode1.second\n" {
		t.Errorf("the token file holds %q, %v", token, err)
	}
	if _, err := node.Reload(t.Context(), []byte(testBundle)); err == nil {
		t.Error("Reload of a Node without a test render: want an error")
	}

	// A process manager starts it again on the same directories.
	if err := node.Start(t.Context()); err == nil {
		t.Error("Start of a running Node: want an error")
	}
	if code, err := node.Stop(t.Context()); err != nil || code != 0 {
		t.Fatalf("Stop = %d, %v", code, err)
	}
	if err := node.SetEnv([]string{"HOME=/changed"}); err != nil {
		t.Fatal(err)
	}
	if err := node.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := node.WaitReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitLine(t, node, "HOME=/changed")
	if got := logs(t, node.LogDir(), "node-1-start-2"); !strings.Contains(got, "HOME=/changed") {
		t.Errorf("the second start logged %q", got)
	}
	if got := len(node.Processes()); got != 2 {
		t.Errorf("Processes lists %d", got)
	}
}

// A replica runs under ruralz control serve with its process configuration,
// credentials and address, follows the topology's clock, and stops, reloads
// and dies as a process manager has it.
func TestReplica(t *testing.T) {
	if !onHosts(t) {
		return
	}
	topo := standinTopology(t, withCLI, func(c *Config) { c.ClockBehind = time.Hour })
	vendor := network(t, topo, "vendor")
	first, err := topo.AddReplica(ReplicaOptions{Host: host(t, vendor, "a"), Config: []byte("git: {}\n"), Advertise: true})
	if err != nil {
		t.Fatal(err)
	}
	second, err := topo.AddReplica(ReplicaOptions{Host: host(t, vendor, "b"), Config: []byte("git: {}\n")})
	if err != nil {
		t.Fatal(err)
	}
	// The commands that fill a data directory run with the replica's
	// settings on its host.
	res := ruralz(t, topo, Command{Args: []string{"env", envConfig, envDataDir, envAdvertise}, Host: second.Host(), Env: second.Env()})
	if want := envDataDir + "=" + second.DataDir() + "\n" + envAdvertise + "=\n"; res.Code != 0 || !strings.Contains(res.Stdout, want) {
		t.Errorf("a command with the replica's environment: %v", res)
	}
	for _, r := range []*Replica{first, second} {
		if err := r.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := r.WaitReady(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if m := waitOutput(t, first.Process(), `config "(.*)" advertise "(.*)" GOMAXPROCS`); m[1] != `git: {}\n` || m[2] != "10.77.1.10:8092" {
		t.Errorf("the first replica read %q", m[0])
	}
	if m := waitOutput(t, second.Process(), `advertise "(.*)" GOMAXPROCS "(.*)" loopback "(.*)"`); m[1] != "" || m[2] != strconv.Itoa(share(2)) || m[3] != "" {
		t.Errorf("the second replica read %q", m[0])
	}
	if first.API() != "https://10.77.1.10:8090" || first.StreamAddr() != "10.77.1.10:8091" || first.PeerAddr() != "10.77.1.10:8092" || first.AdminURL() != "https://10.77.1.10:9902" {
		t.Errorf("addresses %s, %s, %s and %s", first.API(), first.StreamAddr(), first.PeerAddr(), first.AdminURL())
	}

	// One clock, an hour behind real time, for every process.
	if behind := time.Since(topo.Now()); behind < time.Hour || behind > time.Hour+time.Minute {
		t.Errorf("the clock is %v behind real time", behind)
	}
	before := topo.Now()
	if err := topo.Advance(t.Context(), time.Minute); err != nil {
		t.Fatal(err)
	}
	for _, r := range []*Replica{first, second} {
		resp, err := r.AdminAs(t.Context(), "/readyz", Anonymous)
		if at := resp.Header.Get("X-Standin-Now"); err != nil || at != format(before.Add(time.Minute)) {
			t.Errorf("%s reads %s, %v", r.Name(), at, err)
		}
	}

	if err := first.Signal(t.Context(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	waitOutput(t, first.Process(), `control: reload\n`)
	if err := first.SetConfig([]byte("git: {branch: main}\n")); err != nil {
		t.Fatal(err)
	}

	// A host that loses its power, then the replica again.
	if err := first.Kill(); err != nil {
		t.Fatal(err)
	}
	if code := first.Process().State().ExitCode(); code != 1 {
		t.Errorf("ruralz control serve of a killed replica exits %d, want 1", code)
	}
	if err := first.Kill(); !errors.Is(err, ErrNotRunning) {
		t.Errorf("Kill of a dead replica = %v", err)
	}
	if err := first.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitOutput(t, first.Process(), `config "git: {branch: main}`)
	if err := first.WaitReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	if code, err := first.Stop(t.Context()); err != nil || code != 0 {
		t.Errorf("Stop = %d, %v", code, err)
	}
	if got := logs(t, first.LogDir(), "control-1-start-2"); !strings.Contains(got, "control: exit\n") {
		t.Errorf("the stopped replica logged %q", got)
	}
}

// The leak scan covers a replica's logs and data directory, where the
// bootstrap credential has one designated file, and every secret that
// Ruralz Control issued.
func TestReplicaScannedForLeaks(t *testing.T) {
	if !onHosts(t) {
		return
	}
	artifacts := t.TempDir()
	t.Setenv(ArtifactDirEnv, artifacts)
	rtb := &recordingTB{TB: t}
	var issued string
	// Registered before New, so it runs after the teardown.
	t.Cleanup(func() {
		if issued == "" {
			return // the test failed before
		}
		got := rtb.recorded()
		for _, want := range []string{
			"control-1/data/copy: canary the bootstrap credential (raw)",
			"captures/capture-rest: canary alice's API token (raw) at byte 26",
		} {
			if !strings.Contains(got, "secret leak: "+want) {
				t.Errorf("the teardown reported no leak in %s:\n%s", want, got)
			}
		}
		if n := strings.Count(got, "secret leak: "); n != 2 {
			t.Errorf("the teardown reported %d leaks, want 2:\n%s", n, got)
		}
		kept := filepath.Join(artifacts, fileName(t.Name()), "control-1")
		for _, name := range []string{"logs/control-1.out", "data-dir.txt", "data/copy"} {
			if _, err := os.Stat(filepath.Join(kept, name)); err != nil {
				t.Errorf("no evidence %s: %v", name, err)
			}
		}
	})
	cfg := standinCfg(t)
	cfg.CLI = cfg.Binary
	topo := New(rtb, cfg)
	r, err := topo.AddReplica(ReplicaOptions{Host: host(t, network(t, topo, "vendor"), "a"), Config: []byte("git: {}\n"), Advertise: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := r.WaitReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	credential, err := r.BootstrapCredential()
	if err != nil || credential != standinCredential {
		t.Fatalf("BootstrapCredential = %q, %v", credential, err)
	}
	if err := os.WriteFile(filepath.Join(r.DataDir(), "copy"), []byte(credential), 0o600); err != nil {
		t.Fatal(err)
	}
	issued = "rzapi1.token"
	topo.Secret("alice's API token", issued)
	topo.Capture("rest", Redact([]byte(`{"token":"rzapi1.token"}`), issued))
	topo.Capture("rest", []byte(`rzapi1.token`)) // after the redacted answer and its newline
}

// The teardown stops the Nodes before the replicas they are connected to.
func TestTeardownStopsReplicasLast(t *testing.T) {
	if !onHosts(t) {
		return
	}
	artifacts := t.TempDir()
	t.Setenv(ArtifactDirEnv, artifacts)
	rtb := &recordingTB{TB: t}
	var started bool
	t.Cleanup(func() {
		if !started {
			return // the test failed before
		}
		base := filepath.Join(artifacts, fileName(t.Name()))
		log := logs(t, filepath.Join(base, "control-1", "logs"), "control-1")
		_, rest, _ := strings.Cut(log, "stopping at ")
		at, _, _ := strings.Cut(rest, "\n")
		stopped, err := time.Parse(clock.CommandTimeLayout, at)
		if err != nil || !strings.Contains(logs(t, filepath.Join(base, "node-1", "logs"), "node-1"), "standin: exit 0") {
			t.Fatalf("the replica logged %q, %v", log, err)
		}
		// The Node stops accepting five seconds after its SIGTERM.
		if after := stopped.Sub(rtb.start); after < standinAcceptWindow {
			t.Errorf("the replica got SIGTERM %v after the Nodes", after)
		}
	})
	cfg := standinCfg(t)
	cfg.CLI = cfg.Binary
	topo := New(rtb, cfg)
	vendor := network(t, topo, "vendor")
	r, err := topo.AddReplica(ReplicaOptions{Host: host(t, vendor, "a"), Config: []byte("git: {}\n")})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	addNodes(t, topo, 1, NodeOptions{Source: "ruralz-control://" + r.StreamAddr(), Host: host(t, vendor, "b")})
	rtb.start, started = topo.Now(), true
	rtb.Errorf("forced failure, so the logs are kept")
}

// A command runs where the operator is, with an empty HOME and the harness's
// CAs, and gets its answers on a terminal.
func TestRuralz(t *testing.T) {
	if !onHosts(t) {
		return
	}
	topo := standinTopology(t, withCLI)
	h := host(t, network(t, topo, "site"), "a")
	res := ruralz(t, topo, Command{Args: []string{"env", "HOME", "SSL_CERT_FILE", "EXTRA"}, Env: []string{"EXTRA=1"}, Dir: "/"})
	if home, _, _ := strings.Cut(strings.TrimPrefix(res.Stdout, "HOME="), "\n"); res.Code != 0 || !strings.HasPrefix(home, topo.Dir()) ||
		!strings.Contains(res.Stdout, "SSL_CERT_FILE="+topo.bundle+"\nEXTRA=1\ndir=/\n") {
		t.Errorf("the environment: %v", res)
	}
	if res := ruralz(t, topo, Command{Args: []string{"unknown"}}); res.Code != 3 || res.Asked != 0 {
		t.Errorf("a failing command: %v", res)
	}

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", net.JoinHostPort(h.Network().Addr(), "0"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	if res := ruralz(t, topo, Command{Args: []string{"dial", ln.Addr().String()}, Host: h}); res.Code != 0 || !strings.HasPrefix(res.Stdout, "from "+h.Addr()+":") {
		t.Errorf("a command on a host: %v", res)
	}

	typed := func(s string) func() (string, error) { return func() (string, error) { return s, nil } }
	res = ruralz(t, topo, Command{Args: []string{"ask", "TOTP code: ", "Sure? [y/N] "}, Answers: []Answer{{"TOTP code: ", typed("123456")}, {"[y/N] ", typed("y")}}})
	if res.Code != 0 || res.Asked != 2 || res.Stdout != "typed 123456\ntyped y\n" {
		t.Errorf("a command that asks twice: asked %d, %v", res.Asked, res)
	}
	if res := ruralz(t, topo, Command{Args: []string{"ask", "TOTP code: "}}); res.Code != 2 || !strings.Contains(res.Stderr, "no terminal") {
		t.Errorf("a command that asks without a terminal: %v", res)
	}
	if res := ruralz(t, topo, Command{Args: []string{"env"}, Answers: []Answer{{"TOTP code: ", typed("123456")}}}); res.Code != 0 || res.Asked != 0 {
		t.Errorf("a command that does not ask: asked %d, %v", res.Asked, res)
	}
	refused := errors.New("no code left")
	if _, err := topo.Ruralz(t.Context(), Command{Args: []string{"ask", "TOTP code: "}, Answers: []Answer{{"TOTP code: ", func() (string, error) { return "", refused }}}}); !errors.Is(err, refused) {
		t.Errorf("an answer that fails = %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := topo.Ruralz(ctx, Command{Args: []string{"hang"}}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a command past its context = %v", err)
	}
}

// A program that hands its place to another one, as a handover script does,
// leaves a process that the topology takes over with its clock.
func TestTakeOver(t *testing.T) {
	if !onHosts(t) {
		return
	}
	topo := standinTopology(t)
	site := network(t, topo, "site")
	node := addNodes(t, topo, 1, NodeOptions{Source: "ruralz-control://10.77.1.1:8091", Host: host(t, site, "a")})[0]
	journal, err := os.Create(filepath.Join(node.LogDir(), "journal"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = journal.Close() }()
	pidFile := filepath.Join(t.TempDir(), "pid")
	program := Program{
		Name: "reload", Path: "/bin/sh", Args: []string{"-c", `"$0" & echo $! > "$1"`, topo.cfg.Binary, pidFile},
		Env: node.env(), Host: node.Host(), Clock: true, Successor: true,
	}
	if _, err := topo.Start(t.Context(), program); err == nil {
		t.Error("Start of a program with a successor and no Output: want an error")
	}
	program.Output = journal
	script, err := topo.Start(t.Context(), program)
	if err != nil {
		t.Fatal(err)
	}
	if code, err := script.Wait(t.Context()); err != nil || code != 0 {
		t.Fatalf("the script exits %d, %v", code, err)
	}
	b, err := os.ReadFile(pidFile) //nolint:gosec // G304: the test's own file.
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	successor, err := topo.TakeOver(t.Context(), script, "successor", pid)
	if err != nil {
		t.Fatal(err)
	}
	old := node.Process()
	// The handover runs on the clock: the holder lingers, then drains.
	for successor.State() == nil && old.State() == nil {
		if err := topo.Advance(t.Context(), time.Second); err != nil {
			t.Fatal(err)
		}
		waitDone(t.Context(), []*proc.Process{old}, time.Now().Add(DrainStepWait))
	}
	if err := node.WaitHolder(t.Context(), successor); err != nil {
		t.Fatal(err)
	}
	before := topo.Now()
	if err := topo.Advance(t.Context(), time.Minute); err != nil {
		t.Fatal(err)
	}
	resp := get(t, topo.HTTPClient(), "http://"+node.Host().Port(8080)+"/")
	if at := clockReading(t, resp); !at.Equal(before.Add(time.Minute)) || resp.Header.Get("X-Standin-Pid") != strconv.Itoa(pid) {
		t.Errorf("the process %s reads %v, want the successor at %v", resp.Header.Get("X-Standin-Pid"), at, before.Add(time.Minute))
	}
	if code := topo.Terminate(t.Context(), successor, time.Minute); code != 0 {
		t.Errorf("Terminate = %d", code)
	}
	if _, err := topo.TakeOver(t.Context(), script, "again", pid); err == nil {
		t.Error("TakeOver of a process that has ended: want an error")
	}
}

// Terminate gives a program its own time to stop, then kills it.
func TestTerminate(t *testing.T) {
	topo := standinTopology(t)
	start := func(name, script string) *proc.Process {
		p, err := topo.Start(t.Context(), Program{Name: name, Path: "/bin/sh", Args: []string{"-c", script}})
		if err != nil {
			t.Fatal(err)
		}
		waitOutput(t, p, `up\n`)
		return p
	}
	if code := topo.Terminate(t.Context(), start("polite", `trap 'exit 7' TERM; echo up; while :; do sleep 0.01; done`), time.Minute); code != 7 {
		t.Errorf("Terminate = %d, want the program's exit code", code)
	}
	stubborn := start("stubborn", `trap '' TERM; echo up; while :; do sleep 0.01; done`)
	if code := topo.Terminate(t.Context(), stubborn, 100*time.Millisecond); code != -1 {
		t.Errorf("Terminate of a program that ignores SIGTERM = %d, want -1", code)
	}
	if sig, ok := stubborn.Signaled(); !ok || sig != syscall.SIGKILL {
		t.Errorf("the program ended by %v", sig)
	}
}
