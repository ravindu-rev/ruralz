// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package launch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

// Child is a running ruralzd launched by the CLI. Its methods are safe for
// concurrent use.
type Child struct {
	cmd   *exec.Cmd
	done  chan struct{}
	clock clock.Clock
	// kill cancels the context the command runs under, which sends
	// SIGKILL.
	kill context.CancelFunc
	logs []*logWriter
	// waits has the goroutine that waits for the child, and the panics of those
	// that copy its log.
	waits goroutine.Group

	mu        sync.Mutex
	err       error // Wait's result, once done is closed
	terms     int
	killTimer clock.Timer
	killed    bool
}

// StartOptions configure Supervisor.Start.
type StartOptions struct {
	// Environ is the environment of the CLI, in os.Environ form, which the
	// child gets with what its Workspace and Settings change (environment).
	Environ []string
	// Settings are what this child has in its environment.
	Settings Settings
	// Logs receives the child's standard output and standard error.
	Logs io.Writer
	// Compact turns each JSON log line into its short form: Logs is a
	// terminal and JSON output is off.
	Compact bool
}

// Start starts s.Child as so describes. It is the only way to one, so that no
// child runs without what Settings promise: one with TestMessages must read no
// topic of its Bundle, while a ruralzd that does not know RURALZ_TEST_MESSAGES
// would ignore it and read them all. So that is asked first (knows), and one
// that does not know the setting, or cannot start, exits 2.
func (s *Supervisor) Start(ctx context.Context, so StartOptions) error {
	if so.Settings.TestMessages {
		switch known, err := s.knows(ctx, so.Environ, envTestMessages); {
		case err != nil:
			return err
		case !known:
			return command.NoResultf("%s does not know %s, so it would read the topics of the Bundle's event sources from their brokers; launch the ruralzd of the same release with --ruralzd PATH",
				s.bin, envTestMessages)
		}
	}
	child, err := start(ctx, program{
		binary: s.bin, environ: environment(so.Environ, s.ws, so.Settings), logs: so.Logs, compact: so.Compact, files: s.lo.ExtraFiles,
	}, s.clock)
	if err != nil {
		return err
	}
	s.Child = child
	return nil
}

// program is a ruralzd for start to run.
type program struct {
	binary  string
	args    []string
	environ []string
	// logs and compact are those of StartOptions.
	logs    io.Writer
	compact bool
	// files are the file descriptors from 3 on. start closes them, as the
	// process holds its own copies then.
	files []*os.File
	// leave is how long, in real time, its end waits for what else still writes
	// to logs once the process itself is gone; 0 is for as long as that does.
	leave time.Duration
}

// start runs p in a process group of its own, so a Ctrl-C at the terminal
// reaches only the CLI, which forwards it as SIGTERM. The process does not end
// with ctx: the end of ctx, as Ctrl-C, starts its Drain through Terminate, and
// only Kill sends SIGKILL. One that cannot start exits 2.
func start(ctx context.Context, p program, clk clock.Clock) (*Child, error) {
	runCtx, kill := context.WithCancel(context.WithoutCancel(ctx))
	cmd := exec.CommandContext(runCtx, p.binary, p.args...) //nolint:gosec // G204: the ruralzd FindRuralzd chose.
	cmd.Env = p.environ
	c := &Child{cmd: cmd, done: make(chan struct{}), clock: clk, kill: kill}
	logs := &syncWriter{w: p.logs}
	stdout := newLogWriter(logs, p.compact, c.fail)
	stderr := newLogWriter(logs, p.compact, c.fail)
	c.logs = []*logWriter{stdout, stderr}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.ExtraFiles = p.files
	cmd.SysProcAttr = processGroup()
	cmd.WaitDelay = p.leave
	err := cmd.Start()
	for _, f := range p.files {
		_ = f.Close()
	}
	if err != nil {
		kill()
		return nil, command.NoResultf("start %s: %w", p.binary, err)
	}
	c.waits.Go(c.wait)
	return c, nil
}

// wait reaps the child, flushes its last log lines and closes done.
func (c *Child) wait() {
	// A child that is gone is done, also when the rest panics.
	defer close(c.done)
	defer c.kill()
	c.reaped(c.cmd.Wait())
	for _, l := range c.logs {
		l.flush()
	}
}

// reaped records that Wait returned err, which ends the exit bound.
func (c *Child) reaped(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.err = err
	if c.killTimer != nil {
		c.killTimer.Stop()
	}
}

// fail has the panic f, of a goroutine that serves the child, end the command:
// the child gets SIGTERM, and f goes on where the command sees that the child has
// exited (Exited, Status), so that none is left behind.
func (c *Child) fail(f goroutine.Fault) {
	c.waits.Fail(f)
	c.waits.Go(func() { _, _ = c.Terminate() })
}

// PID returns the child's process ID.
func (c *Child) PID() int { return c.cmd.Process.Pid }

// Done is closed once the child has exited and been reaped; Exited or Status
// follows it.
func (c *Child) Done() <-chan struct{} { return c.done }

// Exited reports whether the child has exited. Once it has, a panic of a
// goroutine that served it goes on here.
func (c *Child) Exited() bool {
	if !c.exited() {
		return false
	}
	c.waits.Wait()
	return true
}

// exited is Exited for the goroutines that serve the child.
func (c *Child) exited() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// Status describes how the child exited, such as "exit status 1" or
// "signal: killed"; call it once Done is closed. A panic of a goroutine that
// served the child goes on here, as in Exited.
func (c *Child) Status() string {
	c.waits.Wait()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err == nil {
		return "exit status 0"
	}
	var ee *exec.ExitError
	if errors.As(c.err, &ee) {
		return ee.String()
	}
	return c.err.Error()
}

// Terminate sends the child SIGTERM: the first starts its Drain and the
// exit bound, after which the child gets SIGKILL; the second jumps the
// Drain to its deadline. Later calls send nothing more. It reports how
// many SIGTERMs the child has received.
func (c *Child) Terminate() (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.terms >= 2 || c.exited() {
		return c.terms, nil
	}
	if err := c.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		if errors.Is(err, os.ErrProcessDone) {
			return c.terms, nil
		}
		return c.terms, fmt.Errorf("send SIGTERM to ruralzd (pid %d): %w", c.PID(), err)
	}
	c.terms++
	if c.terms == 1 {
		c.killTimer = c.clock.AfterFunc(ExitBound, c.Kill)
	}
	return c.terms, nil
}

// Kill sends the child SIGKILL.
func (c *Child) Kill() {
	c.mu.Lock()
	c.killed = true
	c.mu.Unlock()
	c.kill()
}

// Killed reports whether the child was sent SIGKILL.
func (c *Child) Killed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.killed
}
