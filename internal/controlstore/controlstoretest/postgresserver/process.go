// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgresserver

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
)

// startTimeout bounds each step of a server of the process kind. It only ends
// a broken test.
const startTimeout = time.Minute

// launcher runs the programs of the process kind for one server and its
// standbys.
type launcher struct {
	programs programs
	env      []string
	// base holds the data directories, and the Unix sockets: its path is
	// short, since that of a socket has little room.
	base string
}

// run runs a program to its end, with stdin as its input, and returns its
// output.
func (l *launcher) run(ctx context.Context, stdin, program string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, args...) //nolint:gosec // G204: a program of this machine's PostgreSQL.
	cmd.Env, cmd.Dir, cmd.Stdin, cmd.WaitDelay = l.env, l.base, strings.NewReader(stdin), proc.WaitDelay
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s: %w\n%s", filepath.Base(program), err, tail(string(out)))
	}
	return string(out), nil
}

// childEnv returns the environment of the programs: where the programs are
// that they call, and messages in English.
func childEnv() []string {
	env := []string{"LC_ALL=C", "TZ=UTC"}
	for _, name := range []string{"PATH", "SYSTEMROOT"} {
		if v, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+v)
		}
	}
	return env
}

// startProcess starts a server of the process kind.
func startProcess(tb testing.TB, p programs, files *tlsFiles) (*Server, error) {
	base, err := os.MkdirTemp("", "ruralz-pg-")
	if err != nil {
		return nil, err
	}
	tb.Cleanup(func() { _ = os.RemoveAll(base) })
	l := &launcher{programs: p, env: childEnv(), base: base}
	s := &Server{tb: tb, kind: Process, tls: files, l: l, name: "primary", dir: filepath.Join(base, "primary"), socket: base}
	if err := s.place(tb.Context()); err != nil {
		return nil, err
	}
	if err := l.prepare(tb.Context(), s.dir, files != nil); err != nil {
		return nil, err
	}
	return s, s.launch()
}

// place gives the server a port that nothing else takes while the test runs.
func (s *Server) place(ctx context.Context) error {
	port, err := proc.HoldPort(ctx, s.tb)
	if err != nil {
		return err
	}
	host := "127.0.0.1"
	if s.tls != nil {
		host = localhost
	}
	s.addr = net.JoinHostPort(host, strconv.Itoa(port))
	return nil
}

// prepare makes a data directory with the owner and the database.
func (l *launcher) prepare(ctx context.Context, dir string, encrypted bool) error {
	password := filepath.Join(l.base, "password")
	if err := os.WriteFile(password, []byte(Admin().Password+"\n"), 0o600); err != nil {
		return err
	}
	if _, err := l.run(ctx, "", l.programs.initdb, "-D", dir, "--username="+Admin().Name, "--pwfile="+password,
		"--auth=scram-sha-256", "--encoding=UTF8", "--locale=C", "--no-sync", "--no-instructions"); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "pg_hba.conf"), []byte(accessRules(encrypted)), 0o600); err != nil {
		return err
	}
	// The single-user mode runs one statement a line, without a client.
	out, err := l.run(ctx, strings.Join(statements(), "\n")+"\n", l.programs.postgres, "--single", "-D", dir, "-c", "fsync=off", "postgres")
	if err == nil && regexp.MustCompile(`(ERROR|FATAL|PANIC): `).MatchString(out) {
		err = fmt.Errorf("the first statements failed:\n%s", tail(out))
	}
	return err
}

// launch starts the program of the server on its data directory, and returns
// once it takes connections.
func (s *Server) launch() error {
	_, port, err := net.SplitHostPort(s.addr)
	if err != nil {
		return err
	}
	args := []string{
		"-D", s.dir, "-c", "listen_addresses=127.0.0.1", "-c", "port=" + port, "-c", "unix_socket_directories=" + s.socket,
		// A crash of the program alone loses nothing that the system has.
		"-c", "fsync=off",
	}
	if s.tls != nil {
		args = append(args, "-c", "ssl=on", "-c", "ssl_cert_file="+s.tls.cert, "-c", "ssl_key_file="+s.tls.key)
	}
	// The server outlives the context of the test: a cleanup ends it.
	ctx := context.WithoutCancel(s.tb.Context())
	p, err := proc.Start(ctx, proc.Spec{
		Name: s.name, Path: s.l.programs.postgres, Args: append(args, s.extra...), Env: s.l.env, Dir: s.l.base, RingBytes: 1 << 20,
	})
	if err != nil {
		return err
	}
	ready, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	if _, err := p.WaitOutput(ready, regexp.MustCompile(`database system is ready to accept (read-only )?connections`)); err != nil {
		_ = p.Kill()
		<-p.Done()
		return fmt.Errorf("the server %s did not start: %w\n%s", s.name, err, output(p))
	}
	s.mu.Lock()
	first := s.proc == nil
	s.proc = p
	s.mu.Unlock()
	if first {
		s.tb.Cleanup(s.cleanup)
	}
	return nil
}

// output returns the end of what a process wrote.
func output(p *proc.Process) string {
	out, errOut := p.Output()
	return tail(string(out) + string(errOut))
}

// running returns the process of the server.
func (s *Server) running() *proc.Process {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.proc
}

// cleanup ends the server with the test, and shows its output when the test
// failed.
func (s *Server) cleanup() {
	p := s.running()
	select {
	case <-p.Done():
	default:
		if err := s.end("immediate"); err != nil {
			s.tb.Errorf("postgresserver: %v", err)
			_ = p.Kill()
			<-p.Done()
		}
	}
	if s.tb.Failed() {
		s.tb.Logf("postgresserver: output of %s:\n%s", s.name, output(p))
	}
}

// end shuts the server down in a mode of pg_ctl.
func (s *Server) end(mode string) error {
	ctx := context.WithoutCancel(s.tb.Context())
	if _, err := s.l.run(ctx, "", s.l.programs.pgctl, "stop", "-D", s.dir, "-m", mode); err != nil {
		return err
	}
	<-s.running().Done()
	return nil
}

// step runs a step of a server of the process kind, and fails the test when it
// fails.
func (s *Server) step(name string, fn func() error) {
	s.tb.Helper()
	if s.kind != Process {
		s.tb.Fatalf("postgresserver: %s: only a server of the process kind can do that", name)
	}
	if err := fn(); err != nil {
		s.tb.Fatalf("postgresserver: %s %s: %v", name, s.name, err)
	}
}

// Stop shuts the server down in order: its clients are cut off, and what
// committed is written.
func (s *Server) Stop() {
	s.tb.Helper()
	s.step("stop", func() error { return s.end("fast") })
}

// Crash ends the server at once, as a power loss does.
func (s *Server) Crash() {
	s.tb.Helper()
	s.step("crash", func() error { return s.end("immediate") })
}

// Restart starts a server that Stop or Crash ended, at the same address on the
// same data.
func (s *Server) Restart() {
	s.tb.Helper()
	s.step("restart", s.launch)
}

// Standby returns a new server that follows s, which is down while its data is
// copied. When synchronous, a commit on s waits for the standby.
func (s *Server) Standby(synchronous bool) *Server {
	s.tb.Helper()
	s.Stop()
	b := &Server{tb: s.tb, kind: s.kind, tls: s.tls, l: s.l, name: "standby", dir: filepath.Join(s.l.base, "standby"), socket: s.socket}
	s.step("copy", func() error { return s.copyTo(b.dir) })
	b.step("place", func() error { return b.place(s.tb.Context()) })
	if synchronous {
		s.extra = append(s.extra, "-c", "synchronous_standby_names=*")
	}
	s.Restart()
	_, port, _ := net.SplitHostPort(s.addr)
	b.extra = []string{"-c", fmt.Sprintf("primary_conninfo=host=127.0.0.1 port=%s user=%s password=%s", port, Admin().Name, Admin().Password)}
	b.step("start", b.launch)
	return b
}

// copyTo makes the data directory dir of a standby.
func (s *Server) copyTo(dir string) error {
	if err := os.CopyFS(dir, os.DirFS(s.dir)); err != nil {
		return err
	}
	// PostgreSQL takes no data directory that others can read.
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // G302: a directory needs the x bit.
		return err
	}
	return os.WriteFile(filepath.Join(dir, "standby.signal"), nil, 0o600)
}

// Promote has a standby take writes, as a failover does.
func (s *Server) Promote() {
	s.tb.Helper()
	s.step("promote", func() error {
		_, err := s.l.run(s.tb.Context(), "", s.l.programs.pgctl, "promote", "-D", s.dir)
		return err
	})
}
