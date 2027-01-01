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

// StartOptions configure Start.
type StartOptions struct {
	// Binary is the ruralzd to run.
	Binary string
	// Environ is the child's environment (Environ).
	Environ []string
	// Logs receives the child's standard output and standard error.
	Logs io.Writer
	// Compact turns each JSON log line into its short form: Logs is a
	// terminal and JSON output is off.
	Compact bool
}

// Start runs ruralzd as so describes, with no arguments, in its own
// process group, so a Ctrl-C at the terminal reaches only the CLI, which
// forwards it as SIGTERM; it closes o.ExtraFiles, which the child then
// holds. The child does not end with ctx: the end of ctx, as Ctrl-C, starts
// its Drain through Terminate, and only Kill sends SIGKILL. A child that
// cannot start exits 2.
func Start(ctx context.Context, so StartOptions, o Options) (*Child, error) {
	runCtx, kill := context.WithCancel(context.WithoutCancel(ctx))
	cmd := exec.CommandContext(runCtx, so.Binary) //nolint:gosec // G204: the ruralzd FindRuralzd chose.
	cmd.Env = so.Environ
	c := &Child{cmd: cmd, done: make(chan struct{}), clock: o.timer(), kill: kill}
	logs := &syncWriter{w: so.Logs}
	stdout := newLogWriter(logs, so.Compact, c.fail)
	stderr := newLogWriter(logs, so.Compact, c.fail)
	c.logs = []*logWriter{stdout, stderr}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.ExtraFiles = o.ExtraFiles
	cmd.SysProcAttr = processGroup()
	err := cmd.Start()
	for _, f := range o.ExtraFiles {
		_ = f.Close()
	}
	if err != nil {
		kill()
		return nil, command.NoResultf("start %s: %w", so.Binary, err)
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
