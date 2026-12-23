// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package topology

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
)

// Program is a process that a topology runs beside its Nodes and replicas,
// such as what a service manager starts from a unit file.
type Program struct {
	// Name names the process and its log files.
	Name string
	// Path is the executable, inside Container when there is one.
	Path string
	Args []string
	// Env is its complete environment.
	Env []string
	// Host is the host of a Network it runs on; nil is the harness's own.
	Host *Host
	// Container, when set, runs it in a container of its own, on Host.
	Container *proc.Container
	// Clock has it follow the topology's clock: it is ruralzd or
	// ruralz-control of the controllable-clock build, or a program that
	// starts one and passes file descriptor 3 on.
	Clock bool
	// Successor says that it leaves a process behind that takes its place,
	// as a handover script does: that one keeps following the clock once
	// the program has exited, and TakeOver takes it over. It needs Output,
	// since the process left behind writes there too.
	Successor bool
	// LogDir receives its standard output and error; a directory of the
	// caller's is scanned and kept only when Keep names it.
	LogDir string
	// Output receives both in place of LogDir and of the process's own
	// buffers, as a service manager's journal does.
	Output *os.File
	// Terminal is its standard input and standard error; nil is the null
	// device and a log file.
	Terminal *proc.Terminal
}

// Start starts a program of the topology, which runs until it exits, a test
// ends it with Terminate, or the teardown ends it as it ends the Nodes.
func (t *Topology) Start(ctx context.Context, p Program) (*proc.Process, error) {
	started, err := t.launch(ctx, p)
	if err != nil {
		return nil, err
	}
	if !t.track(func() { t.programs = append(t.programs, started) }) {
		_ = started.Kill()
		<-started.Done()
		return nil, errTorn
	}
	return started, nil
}

// launch starts a process, passes it its clock command socket on a
// controllable-clock topology and attaches it to the topology's clock.
func (t *Topology) launch(ctx context.Context, p Program) (*proc.Process, error) {
	if p.Successor && p.Output == nil {
		return nil, fmt.Errorf("topology: %s leaves a successor and has no Program.Output: a pipe would end with it", p.Name)
	}
	spec := proc.Spec{Name: p.Name, Path: p.Path, Args: p.Args, Env: p.Env, LogDir: p.LogDir, Terminal: p.Terminal, Output: p.Output}
	if p.Container != nil {
		c := *p.Container
		c.NetNS = p.Host.netNS()
		spec.Container = &c
	} else {
		spec.NetNS = p.Host.netNS()
	}
	var conn net.Conn
	var child *os.File
	if t.cfg.TestClock && p.Clock {
		var err error
		if conn, child, err = commandSocket(); err != nil {
			return nil, err
		}
		spec.ExtraFiles = []*os.File{child}
	}
	started, err := proc.Start(t.ctx, spec) //nolint:contextcheck // The process outlives the call: it runs until the teardown cancels the topology's context.
	// The child has its own copy now. Closing this one at once makes the
	// socket end when the child exits, which tells a dying process from a
	// slow one.
	if child != nil {
		_ = child.Close()
	}
	if err != nil {
		if conn != nil {
			_ = conn.Close()
		}
		return nil, fmt.Errorf("topology: %w", err)
	}
	if conn != nil {
		if err := t.clock.attach(ctx, p.Name, started, conn); err != nil {
			_ = started.Kill()
			<-started.Done()
			_ = conn.Close()
			return nil, fmt.Errorf("%w%s", err, outputTail(started))
		}
		if !p.Successor {
			t.watch(started)
		}
	}
	return started, nil
}

// watch lets p leave the clock once it exits.
func (t *Topology) watch(p *proc.Process) {
	t.watchers.Go(func() {
		<-p.Done()
		t.clock.detach(p)
	})
}

// TakeOver waits until from, a Program with Successor, has exited, and
// returns the process pid that it left behind as a process of the topology
// under name: it follows the topology's clock over the command socket that
// from passed on to it, and ends with the topology. The test runs in a PID
// namespace of its own (proc.NetNSOptions.PID), where such a process becomes
// the test's child.
func (t *Topology) TakeOver(ctx context.Context, from *proc.Process, name string, pid int) (*proc.Process, error) {
	if _, err := from.Wait(ctx); err != nil {
		return nil, fmt.Errorf("topology: %s: %w", from.Name(), err)
	}
	p, err := proc.Adopt(t.ctx, name, pid) //nolint:contextcheck // The process outlives the call, as in launch.
	if err != nil {
		return nil, fmt.Errorf("topology: %w", err)
	}
	if t.cfg.TestClock {
		if err := t.clock.move(from, p, name); err != nil {
			_ = p.Kill()
			<-p.Done()
			return nil, err
		}
		t.watch(p)
	}
	if !t.track(func() { t.programs = append(t.programs, p) }) {
		_ = p.Kill()
		<-p.Done()
		return nil, errTorn
	}
	return p, nil
}

// Terminate stops p as a service manager does: SIGTERM, then, on a
// controllable-clock topology, the clock advanced DrainStep at a time while p
// runs, and SIGKILL once within has passed on that clock and in real time. It
// returns p's exit code, -1 when a signal ended it.
func (t *Topology) Terminate(ctx context.Context, p *proc.Process, within time.Duration) int {
	t.terminate(ctx, []*proc.Process{p}, within)
	return p.State().ExitCode()
}

// signal sends sig to p, holding p's clock across SIGSTOP.
func (t *Topology) signal(ctx context.Context, p *proc.Process, sig os.Signal) error {
	if isStop(sig) {
		t.clock.hold(p)
	}
	if err := p.Signal(sig); err != nil {
		return fmt.Errorf("topology: %w", err)
	}
	if isCont(sig) {
		return t.clock.release(ctx, p)
	}
	return nil
}

// drain stops ps together within Config.KillAfter (see server.Stop).
func (t *Topology) drain(ctx context.Context, ps []*proc.Process) {
	t.terminate(ctx, ps, t.cfg.KillAfter)
}

// terminate stops ps together: SIGTERM, the clock advanced through their
// Drain, SIGKILL once within has passed on the clock and in real time.
func (t *Topology) terminate(ctx context.Context, ps []*proc.Process, within time.Duration) {
	if len(ps) == 0 {
		return
	}
	killAt := time.Now().Add(within)
	for _, p := range ps {
		_ = p.Signal(syscall.SIGTERM)
	}
	if t.cfg.TestClock {
		for advanced := time.Duration(0); advanced < within && !allDone(ps) && time.Now().Before(killAt); advanced += DrainStep {
			if err := t.clock.Advance(ctx, DrainStep); err != nil {
				break // a broken clock leaves the real-time bound
			}
			waitDone(ctx, ps, time.Now().Add(DrainStepWait))
		}
	}
	waitDone(ctx, ps, killAt)
	for _, p := range ps {
		select {
		case <-p.Done():
		default:
			_ = p.Kill()
		}
	}
	for _, p := range ps {
		<-p.Done()
		t.clock.detach(p)
	}
}

// allDone reports whether every process exited.
func allDone(ps []*proc.Process) bool {
	for _, p := range ps {
		if p.State() == nil {
			return false
		}
	}
	return true
}

// waitDone waits until every process exited, deadline passed or ctx
// ended.
func waitDone(ctx context.Context, ps []*proc.Process, deadline time.Time) {
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	for _, p := range ps {
		select {
		case <-p.Done():
		case <-timer.C:
			return
		case <-ctx.Done():
			return
		}
	}
}

// outputTail returns the ends of p's standard output and error, for an
// error message.
func outputTail(p *proc.Process) string {
	const keep = 4 << 10
	stdout, stderr := p.Output()
	var out string
	for _, s := range []struct {
		name string
		b    []byte
	}{{"stdout", stdout}, {"stderr", stderr}} {
		if len(s.b) == 0 {
			continue
		}
		if len(s.b) > keep {
			s.b = s.b[len(s.b)-keep:]
		}
		out += "\n" + s.name + ":\n" + string(s.b)
	}
	return out
}

// errNoCLI is returned by what runs ruralz in a topology without Config.CLI.
var errNoCLI = errors.New("topology: Config.CLI is empty")
