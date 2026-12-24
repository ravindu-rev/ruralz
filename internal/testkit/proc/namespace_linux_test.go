// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package proc

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Tests for Spec.NetNS, NetNS.Do, NetNSOptions.PID, Adopt, Terminal and
// Spec.Output.

// linuxHelper is the child process of the tests that need Linux.
func linuxHelper(ctx context.Context, mode string) {
	switch mode {
	case "own group":
		// A grandchild in a process group of its own, as ruralz control
		// serve starts ruralz-control: the group kill passes it by.
		gc := grandchild(ctx, "sleep")
		gc.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := gc.Start(); err != nil {
			_, _ = os.Stderr.WriteString(err.Error())
			os.Exit(2)
		}
		_, _ = fmt.Fprintf(os.Stdout, "grandchild %d\n", gc.Process.Pid)
		time.Sleep(time.Hour)
	case "leave", "leave at the terminal":
		// End and leave the grandchild behind, as a handover script does.
		gc := grandchild(ctx, "trap")
		if gc.Stdout = os.Stdout; mode != "leave" {
			gc.Stdout = os.Stderr
		}
		if err := gc.Start(); err != nil {
			_, _ = os.Stderr.WriteString(err.Error())
			os.Exit(2)
		}
		_, _ = fmt.Fprintf(os.Stdout, "left %d\n", gc.Process.Pid)
	case "address":
		addrs, _ := net.InterfaceAddrs()
		_, _ = fmt.Fprintln(os.Stdout, addrs)
	case "prompt":
		for _, fd := range []int{0, 2} {
			if _, err := unix.IoctlGetTermios(fd, unix.TCGETS); err != nil {
				_, _ = fmt.Fprintf(os.Stdout, "no terminal %d\n", fd)
				os.Exit(0)
			}
		}
		_, _ = os.Stderr.WriteString("a line\ncode: ")
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		_, _ = fmt.Fprintf(os.Stdout, "typed %q\n", line)
	default:
		return
	}
	os.Exit(0)
}

// grandchild returns the command of this test binary in mode, unstarted.
func grandchild(ctx context.Context, mode string) *exec.Cmd {
	c := exec.CommandContext(context.WithoutCancel(ctx), os.Args[0], "-test.run=^TestHelperProcess$") //nolint:gosec // G204: this test binary
	c.Env = []string{helperEnv + "=" + mode}
	return c
}

// exited waits until the process pid is gone or a zombie.
func exited(t *testing.T, pid int) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		parents, err := parentsOf()
		if err != nil {
			t.Fatal(err)
		}
		if _, running := parents[pid]; !running {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("process %d still runs", pid)
		}
	}
}

// startFor starts the helper in mode and returns it with the number that re
// captures from its output.
func startFor(t *testing.T, s Spec, re string) (*Process, int) {
	t.Helper()
	p, err := Start(ctx(t), s)
	if err != nil {
		t.Fatal(err)
	}
	m, err := p.WaitOutput(ctx(t), regexp.MustCompile(re))
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		t.Fatal(err)
	}
	return p, n
}

// TestKillReachesOtherGroups: Kill ends a descendant that has a process
// group of its own, and Children names it before.
func TestKillReachesOtherGroups(t *testing.T) {
	p, gc := startFor(t, helper("own group"), `grandchild (\d+)\n`)
	if got, err := p.Children(); err != nil || !slices.Equal(got, []int{gc}) {
		t.Errorf("Children = %v, %v; want %d", got, err, gc)
	}
	if err := p.Kill(); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Wait(ctx(t)); err != nil {
		t.Fatal(err)
	}
	exited(t, gc)
}

// TestTerminal: a process with a Terminal has it as its standard input and
// standard error, reads what the test types, and what it prints there is
// its standard error as it wrote it; one without sees none.
func TestTerminal(t *testing.T) {
	term, err := NewTerminal()
	if err != nil {
		t.Fatal(err)
	}
	s := helper("prompt")
	s.Terminal, s.LogDir = term, t.TempDir()
	// Built for coverage, the process has a place for its counters, without
	// which it warns on standard error.
	s.Env = append(s.Env, "GOCOVERDIR="+t.TempDir())
	p, err := Start(ctx(t), s)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.WaitOutput(ctx(t), regexp.MustCompile("code: ")); err != nil {
		t.Fatal(err)
	}
	if err := term.Type("123456"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.WaitOutput(ctx(t), regexp.MustCompile(`typed "123456\\n"\n`)); err != nil {
		t.Error(err)
	}
	if code, err := p.Wait(ctx(t)); code != 0 || err != nil {
		t.Errorf("Wait = %d, %v", code, err)
	}
	const printed = "a line\ncode: "
	if _, stderr := p.Output(); string(stderr) != printed {
		t.Errorf("standard error = %q, want %q", stderr, printed)
	}
	if b, err := os.ReadFile(filepath.Join(s.LogDir, p.Name()+".err")); err != nil || string(b) != printed {
		t.Errorf("the log of standard error = %q, %v, want %q", b, err, printed)
	}
	if err := term.Type("late"); err == nil {
		t.Error("the terminal of a process that ended is open")
	}
	bare, err := Start(ctx(t), helper("prompt"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bare.WaitOutput(ctx(t), regexp.MustCompile("no terminal 0\n")); err != nil {
		t.Error(err)
	}
}

// TestTerminalLeftOpen: a child that outlives the process and holds its
// terminal does not hold up the end of the process, nor does a start that
// fails leave the terminal open.
func TestTerminalLeftOpen(t *testing.T) {
	term, err := NewTerminal()
	if err != nil {
		t.Fatal(err)
	}
	s := helper("leave at the terminal")
	s.Terminal = term
	p, pid := startFor(t, s, `left (\d+)\n`)
	defer func() { _ = syscall.Kill(pid, syscall.SIGKILL) }()
	if code, err := p.Wait(ctx(t)); code != 0 || err != nil {
		t.Errorf("Wait = %d, %v", code, err)
	}
	if term, err = NewTerminal(); err != nil {
		t.Fatal(err)
	}
	if _, err := Start(ctx(t), Spec{Path: filepath.Join(t.TempDir(), "gone"), Terminal: term}); err == nil {
		t.Fatal("a missing binary started")
	}
	if err := term.Type("late"); err == nil {
		t.Error("the terminal of a process that did not start is open")
	}
}

// TestOutputFile: Spec.Output takes what the process and the child it leaves
// behind write, and the process's exit does not wait for that child.
func TestOutputFile(t *testing.T) {
	name := filepath.Join(t.TempDir(), "journal")
	f, err := os.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // G304: the test's directory.
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	s := helper("leave")
	s.Output = f
	p, err := Start(ctx(t), s)
	if err != nil {
		t.Fatal(err)
	}
	if code, err := p.Wait(ctx(t)); err != nil || code != 0 {
		t.Fatalf("Wait = %d, %v", code, err)
	}
	if out, errs := p.Output(); len(out)+len(errs) != 0 {
		t.Errorf("the rings hold %q and %q beside Spec.Output", out, errs)
	}
	left := journaled(t, name, `left (\d+)\n`)
	pid, _ := strconv.Atoi(left[1])
	defer func() { _ = syscall.Kill(pid, syscall.SIGKILL) }()
	journaled(t, name, "ready\n")
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	journaled(t, name, "got TERM\n")
}

// journaled waits until the file name holds a match of re and returns its
// submatches.
func journaled(t *testing.T, name, re string) []string {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		b, err := os.ReadFile(name) //nolint:gosec // G304: the test's directory.
		if err != nil {
			t.Fatal(err)
		}
		if m := regexp.MustCompile(re).FindStringSubmatch(string(b)); m != nil {
			return m
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %q in %s:\n%s", re, name, b)
		}
	}
}

// TestAdoptRefuses: Adopt takes over no process that is not the caller's
// child.
func TestAdoptRefuses(t *testing.T) {
	if p, err := Adopt(ctx(t), "parent", os.Getppid()); err == nil {
		t.Errorf("Adopt of the parent = %v, want an error", p.PID())
	}
}

// TestNamespacesChild runs inside the namespaces TestNamespaces creates.
func TestNamespacesChild(t *testing.T) {
	if !NetNSChild(t) {
		t.Skip("run by TestNamespaces")
	}
	t.Run("process IDs", func(t *testing.T) {
		if os.Getpid() != 1 {
			t.Errorf("the test runs as process %d, want 1", os.Getpid())
		}
		parents, err := parentsOf()
		if err != nil {
			t.Fatal(err)
		}
		if len(parents) != 1 {
			t.Errorf("/proc shows the processes %v, want the test alone", parents)
		}
	})
	t.Run("an orphan", func(t *testing.T) {
		f, err := os.Create(filepath.Join(t.TempDir(), "out"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		s := helper("leave")
		s.Output = f
		p, err := Start(ctx(t), s)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Wait(ctx(t)); err != nil {
			t.Fatal(err)
		}
		pid, _ := strconv.Atoi(journaled(t, f.Name(), `left (\d+)\n`)[1])
		journaled(t, f.Name(), "ready\n")
		orphan, err := Adopt(ctx(t), "orphan", pid)
		if err != nil {
			t.Fatal(err)
		}
		if orphan.PID() != pid || orphan.Name() != "orphan" || orphan.State() != nil {
			t.Errorf("Adopt = process %d %q, state %v", orphan.PID(), orphan.Name(), orphan.State())
		}
		if err := orphan.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		if code, err := orphan.Wait(ctx(t)); err != nil || code != 3 {
			t.Errorf("the orphan ended with %d, %v; want 3", code, err)
		}
		if _, err := Adopt(ctx(t), "orphan", pid); err == nil {
			t.Error("Adopt of a process that was waited for: want an error")
		}
	})
	t.Run("an orphan is killed", func(t *testing.T) {
		p, pid := startFor(t, helper("own group"), `grandchild (\d+)\n`)
		if err := p.Signal(syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		if _, err := p.Wait(ctx(t)); err != nil {
			t.Fatal(err)
		}
		over, cancel := context.WithCancel(ctx(t))
		orphan, err := Adopt(over, "orphan", pid)
		if err != nil {
			t.Fatal(err)
		}
		cancel()
		if _, err := orphan.Wait(ctx(t)); err != nil {
			t.Fatal(err)
		}
		if sig, ok := orphan.Signaled(); !ok || sig != syscall.SIGKILL {
			t.Errorf("the orphan ended by %v, want SIGKILL at the end of its context", sig)
		}
	})
	t.Run("a network of its own", func(t *testing.T) {
		if err := AddBridge("rzb0", netip.MustParsePrefix("10.198.0.1/16")); err != nil {
			t.Fatal(err)
		}
		ns, err := NewNetNS("rzb0", "rzh1", netip.MustParsePrefix("10.198.1.1/16"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ns.Close() }()
		s := helper("address")
		s.NetNS = ns
		p, err := Start(ctx(t), s)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.WaitOutput(ctx(t), regexp.MustCompile(`10\.198\.1\.1/16.*\n`)); err != nil {
			t.Errorf("the process runs elsewhere: %v", err)
		}
		// A listener opened there is reached by the namespace's address,
		// and a dial from there comes from it.
		var there, back net.Listener
		if err := ns.Do(func() error {
			var lc net.ListenConfig
			there, err = lc.Listen(t.Context(), "tcp4", ":7001")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = there.Close() }()
		if back, err = (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "10.198.0.1:7001"); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = back.Close() }()
		from := make(chan string, 2)
		for _, ln := range []net.Listener{there, back} {
			go func() {
				c, err := ln.Accept()
				if err != nil {
					from <- err.Error()
					return
				}
				from <- c.RemoteAddr().String()
				_ = c.Close()
			}()
		}
		if _, err := dialHello(t.Context(), "10.198.1.1:7001"); err != nil {
			t.Errorf("reaching the namespace: %v", err)
		}
		if err := ns.Do(func() error {
			_, err := dialHello(t.Context(), "10.198.0.1:7001")
			return err
		}); err != nil {
			t.Errorf("reaching the caller from the namespace: %v", err)
		}
		got := []string{<-from, <-from}
		if !slices.ContainsFunc(got, func(a string) bool { return strings.HasPrefix(a, "10.198.0.1:") }) ||
			!slices.ContainsFunc(got, func(a string) bool { return strings.HasPrefix(a, "10.198.1.1:") }) {
			t.Errorf("the connections came from %v, want one from each side", got)
		}
		// The caller's other addresses are reached once the namespace has
		// a route to them.
		if err := AddDevice("rzd1", netip.MustParsePrefix("10.199.0.1/24")); err != nil {
			t.Fatal(err)
		}
		other, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "10.199.0.1:7001")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = other.Close() }()
		dial := func() error {
			return ns.Do(func() error {
				c, err := (&net.Dialer{FallbackDelay: -1}).DialContext(t.Context(), "tcp4", "10.199.0.1:7001")
				if err == nil {
					_ = c.Close()
				}
				return err
			})
		}
		if err := dial(); !errors.Is(err, syscall.ENETUNREACH) {
			t.Errorf("an address without a route: %v, want the network unreachable", err)
		}
		if err := ns.Do(func() error {
			return AddRoute(netip.MustParseAddr("10.199.0.1"), netip.MustParseAddr("10.198.0.1"))
		}); err != nil {
			t.Fatal(err)
		}
		if err := dial(); err != nil {
			t.Errorf("an address with a route: %v", err)
		}
		if err := AddRoute(netip.MustParseAddr("fd00::1"), netip.MustParseAddr("10.198.0.1")); err == nil || !strings.Contains(err.Error(), "IPv4") {
			t.Errorf("AddRoute to an IPv6 address = %v, want that it needs IPv4", err)
		}
		if err := ns.Do(func() error { return io.ErrUnexpectedEOF }); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("Do = %v, want the function's error", err)
		}
		if _, err := net.InterfaceByName(PodDevice); err == nil {
			t.Error("the caller moved into the namespace")
		}
		both := helper("address")
		both.NetNS, both.Container = ns, &Container{Root: "/r"}
		if _, err := Start(ctx(t), both); err == nil {
			t.Error("Start with Spec.NetNS and Spec.Container: want an error")
		}
	})
	// What the test leaves running ends with it, which TestNamespaces
	// checks.
	if name := os.Getenv("LEFT_FILE"); name != "" {
		f, err := os.OpenFile(name, os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // G304: the parent test's file.
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		s := helper("leave")
		s.Output = f
		p, err := Start(ctx(t), s)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Wait(ctx(t)); err != nil {
			t.Fatal(err)
		}
		journaled(t, name, "ready\n")
	}
}

// TestNamespaces runs TestNamespacesChild as the init process of a PID
// namespace, and finds nothing it left behind.
func TestNamespaces(t *testing.T) {
	user := netnsUser(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	left, err := os.Create(filepath.Join(t.TempDir(), "left"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = left.Close() }()
	_, err = RunInNetNS(ctx, NetNSOptions{TestName: "TestNamespacesChild", User: user, PID: true, Env: []string{"LEFT_FILE=" + left.Name()}})
	if errors.Is(err, ErrChildSkipped) || errors.Is(err, ErrNamespace) {
		t.Skip(err)
	}
	if err != nil {
		t.Fatalf("RunInNetNS = %v", err)
	}
	if b, err := os.ReadFile(left.Name()); err != nil || !strings.Contains(string(b), "ready\n") {
		t.Fatalf("the child left nothing running: %q, %v", b, err)
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if out, err := os.Readlink("/proc/" + e.Name() + "/fd/1"); err == nil && out == left.Name() {
			t.Errorf("process %s outlives the PID namespace", e.Name())
		}
	}
}
