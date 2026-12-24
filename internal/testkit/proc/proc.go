// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package proc starts, signals and waits for the processes of a test
// topology: ruralzd Nodes, ruralz commands, redis-server and re-executed
// test binaries. Each Process captures stdout and stderr into optional log
// files plus bounded in-memory rings (up to 8 MiB each by default,
// allocated as output arrives), is started and reaped by one goroutine it
// owns, and is killed when the context given to Start ends, so no process
// outlives its test.
//
// On Linux, RunInNetNS re-executes a test inside a fresh network namespace
// holding only a loopback interface, and AddDevice gives such a namespace
// a non-loopback address. There, AddBridge and NewNetNS give the pods or
// hosts of a test a network, Spec.NetNS runs a process on one of them and
// Spec.Container as a container runtime runs a container's. With
// NetNSOptions.PID every process such a test leaves behind ends with it,
// and Adopt takes over one that a script left. FreePort gives a test a
// loopback port for its processes, which on Linux no other socket takes
// until the test ends. NewTerminal gives a process a terminal that a person
// sits at.
package proc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultRingBytes bounds the in-memory copy of each output stream.
const DefaultRingBytes = 8 << 20

// ringInitialBytes is a ring's first allocation; it doubles as output
// arrives, up to the ring's bound, so a quiet process costs little heap.
const ringInitialBytes = 64 << 10

// MaxLineBytes bounds the unterminated last line WaitOutput matches again
// as it grows; a longer line is matched in pieces of at least this size.
const MaxLineBytes = 64 << 10

// WaitDelay bounds how long the reaper waits for the output pipes to
// close after the process exits (a leftover child may hold them).
const WaitDelay = 5 * time.Second

// Spec describes a process to start.
type Spec struct {
	// Name prefixes the log files, for example "node-3"; default the base
	// name of Path.
	Name string
	// Path is the binary to run, inside the container when there is one.
	Path string
	Args []string
	// Env is the complete environment: nothing is inherited implicitly
	// (nil means an empty environment).
	Env []string
	// Dir is the working directory; default the caller's, or the root of the
	// container.
	Dir string
	// Container, when set, runs the process in a container of its own.
	Container *Container
	// NetNS, when set, is the network namespace the process runs in, with
	// the files and the user of the caller; a Container names its own.
	NetNS *NetNS
	// Terminal, when set, is the process's standard input and standard
	// error, as those of a command that a person runs: the Process reads
	// what it prints there as its standard error. One Terminal serves one
	// process. Without one, standard input is the null device.
	Terminal *Terminal
	// Output, when set, takes standard output and standard error from the
	// process and from whatever it starts, as a service manager's journal
	// does: the rings and the log files stay empty, and a child that
	// outlives the process keeps writing there. The caller keeps the file
	// open while any of them runs.
	Output *os.File
	// LogDir, when set, receives <Name>.out and <Name>.err (appended, so
	// a restarted process keeps its earlier output).
	LogDir string
	// RingBytes bounds each in-memory output ring; default
	// DefaultRingBytes. A ring starts at 64 KiB and grows to this bound
	// only as the process writes.
	RingBytes int
	// ExtraFiles are open files the process inherits after standard error,
	// entry i as file descriptor 3+i, such as the clock command socket of
	// a controllable-clock Node (internal/clock.CommandFD). Unix only, as
	// in os/exec. The caller keeps its copies and closes them once Start
	// returns.
	ExtraFiles []*os.File
}

// Process is a started or adopted process.
type Process struct {
	name string
	// cmd started the process, nil for one that Adopt took over; proc is
	// the process itself, set before Start or Adopt returns.
	cmd  *exec.Cmd
	proc *os.Process
	// enter moves the thread that forks the process into its namespaces,
	// nil without any.
	enter          func() error
	stdout, stderr *ring
	// streams are what the Process reads itself: the read end of the
	// stdout pipe, unless Spec.Output is set, and the person's end of a
	// Spec.Terminal. exec.Cmd does not, since its Wait waits for its
	// copying goroutines: a held stdout (BlockStdout) would keep Wait, and
	// so the release on exit, from ever returning.
	streams []*stream
	done    chan struct{}
	// Set by the reaper before done is closed.
	state   *os.ProcessState
	waitErr error
	mu      sync.Mutex // serializes signals with the reaper's exit
	exited  bool
	// scanned counts the output bytes WaitOutput handed to its regexps,
	// so tests can bound the cost of waiting on a chatty process.
	scanned atomic.Int64
}

// stream is output that a Process reads into a ring until done closes.
type stream struct {
	from io.ReadCloser
	into *ring
	done chan struct{}
}

// copy reads the stream until it ends: at EOF once every writer closed it,
// or when the reaper closes it.
func (s *stream) copy() {
	defer close(s.done)
	buf := make([]byte, 32<<10)
	for {
		n, err := s.from.Read(buf)
		if n > 0 {
			_, _ = s.into.Write(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

// Start starts the process. When ctx ends, the process (and its process
// group on Linux) is killed; pass a context that outlives graceful
// shutdown (Signal, then Wait) when the test drains processes itself.
//
// On Linux the child also gets SIGKILL (Pdeathsig) when the test process
// dies. The kernel ties Pdeathsig to the OS thread that forked the child,
// not to the process, and the Go runtime ends a thread when a goroutine
// locked to it (runtime.LockOSThread, as setns helpers use) exits without
// unlocking. Start therefore forks from the Process's own goroutine, which
// keeps its thread locked until the child has exited, so no other
// goroutine can end that thread; code that starts children by other means
// must take the same care.
func Start(ctx context.Context, s Spec) (*Process, error) {
	if s.Path == "" {
		return nil, errors.New("proc: Spec.Path is empty")
	}
	name := s.Name
	if name == "" {
		name = filepath.Base(s.Path)
	}
	enter, err := s.namespaces()
	if err != nil {
		return nil, fmt.Errorf("proc: start %s: %w", name, err)
	}
	size := s.RingBytes
	if size <= 0 {
		size = DefaultRingBytes
	}
	p := &Process{name: name, enter: enter, done: make(chan struct{}), stdout: newRing(size), stderr: newRing(size)}
	if s.LogDir != "" {
		outPath := filepath.Join(s.LogDir, name+".out")
		errPath := filepath.Join(s.LogDir, name+".err")
		var err error
		if p.stdout.file, err = openLog(outPath); err != nil {
			return nil, err
		}
		if p.stderr.file, err = openLog(errPath); err != nil {
			_ = p.stdout.file.Close()
			return nil, err
		}
	}
	cmd := exec.CommandContext(ctx, s.Path, s.Args...) //nolint:gosec // G204: the harness runs binaries it built
	// ctx can end while run still records the process that cmd started.
	// kill does nothing once the reaper has recorded the exit.
	cmd.Cancel = func() error { return p.kill(cmd.Process) }
	cmd.Env = s.Env
	if cmd.Env == nil {
		cmd.Env = []string{}
	}
	cmd.Dir = s.Dir
	cmd.ExtraFiles = s.ExtraFiles
	// theirs are the ends of the streams that belong to the process once
	// it started.
	var theirs []*os.File
	if s.Output != nil {
		cmd.Stdout, cmd.Stderr = s.Output, s.Output
	} else {
		out, outW, err := os.Pipe()
		if err != nil {
			p.stdout.closeFile()
			p.stderr.closeFile()
			return nil, fmt.Errorf("proc: start %s: %w", name, err)
		}
		cmd.Stdout, cmd.Stderr = outW, p.stderr
		p.streams, theirs = append(p.streams, &stream{from: out, into: p.stdout, done: make(chan struct{})}), append(theirs, outW)
	}
	if s.Terminal != nil {
		cmd.Stdin, cmd.Stderr = s.Terminal.process, s.Terminal.process
		p.streams, theirs = append(p.streams, &stream{from: s.Terminal, into: p.stderr, done: make(chan struct{})}), append(theirs, s.Terminal.process)
	}
	cmd.SysProcAttr = sysProcAttr()
	if s.Container != nil {
		s.Container.attr(cmd.SysProcAttr)
		if cmd.Dir == "" {
			cmd.Dir = "/"
		}
	}
	cmd.WaitDelay = WaitDelay
	p.cmd = cmd
	started := make(chan error, 1)
	if enter != nil {
		onSpareThread(func() { p.run(started, theirs) })
	} else {
		go p.run(started, theirs)
	}
	if err := <-started; err != nil {
		for _, s := range p.streams {
			_ = s.from.Close()
		}
		p.stdout.closeFile()
		p.stderr.closeFile()
		return nil, fmt.Errorf("proc: start %s: %w", name, err)
	}
	return p, nil
}

// namespaces returns what moves a thread into the namespaces the process
// starts in, nil for the caller's.
func (s Spec) namespaces() (func() error, error) {
	switch {
	case s.Container != nil && s.NetNS != nil:
		return nil, errors.New("Spec.NetNS beside Spec.Container, which names its own")
	case s.Container != nil:
		return s.Container.enter, s.Container.check()
	case s.NetNS != nil:
		return s.NetNS.enter, nil
	default:
		return nil, nil
	}
}

// run is the goroutine a Process owns: it starts the process, reports the
// start on started, starts to read its streams and reaps it, holding its OS
// thread from the fork until the exit (see Start). It ends when the
// process exits or fails to start. theirs, the ends of the streams that the
// process writes to, are closed here once it has them. For a process with
// namespaces of its own the thread, which onSpareThread gave the goroutine,
// moves into them first.
func (p *Process) run(started chan<- error, theirs []*os.File) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	var err error
	if p.enter != nil {
		err = p.enter()
	}
	if err == nil {
		err = p.cmd.Start()
	}
	for _, f := range theirs {
		_ = f.Close()
	}
	if err != nil {
		started <- err
		return
	}
	p.proc = p.cmd.Process
	for _, s := range p.streams {
		go s.copy()
	}
	started <- nil
	p.reap()
}

func openLog(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // G304: log path under the caller's LogDir
	if err != nil {
		return nil, fmt.Errorf("proc: %w", err)
	}
	return f, nil
}

// reap waits for the process to exit and records how it ended. A stdout
// still blocked (BlockStdout) is released once the process exited, and each
// stream read to its end within WaitDelay, as exec.Cmd bounds stderr: a
// leftover child may hold it open.
func (p *Process) reap() {
	err := p.cmd.Wait()
	p.stdout.release()
	late := time.After(WaitDelay)
	for _, s := range p.streams {
		select {
		case <-s.done:
			_ = s.from.Close()
		case <-late:
			_ = s.from.Close()
			<-s.done
		}
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) || errors.Is(err, exec.ErrWaitDelay) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		err = nil // the exit state says how it ended
	}
	p.finish(p.cmd.ProcessState, err)
}

// finish records how the process ended and wakes everyone who waits.
func (p *Process) finish(state *os.ProcessState, err error) {
	p.mu.Lock()
	p.exited = true
	p.state = state
	p.waitErr = err
	p.mu.Unlock()
	p.stdout.finish()
	p.stderr.finish()
	close(p.done)
}

// Adopt returns the Process of pid, a running child of this process that it
// did not start itself: an orphan, such as the successor that a handover
// script leaves behind, which becomes the child of the test in a RunInNetNS
// child with NetNSOptions.PID. It fails for a process that is no child. Its
// output is wherever the process that started it sent it, so Output returns
// nothing. When ctx ends it is killed.
func Adopt(ctx context.Context, name string, pid int) (*Process, error) {
	if err := checkChild(pid); err != nil {
		return nil, fmt.Errorf("proc: adopt %s: process %d: %w", name, pid, err)
	}
	osp, err := os.FindProcess(pid)
	if err != nil {
		return nil, fmt.Errorf("proc: adopt %s: %w", name, err)
	}
	p := &Process{name: name, proc: osp, done: make(chan struct{}), stdout: newRing(0), stderr: newRing(0)}
	stop := context.AfterFunc(ctx, func() { _ = p.Kill() })
	go func() {
		state, err := osp.Wait()
		stop()
		p.finish(state, err)
	}()
	return p, nil
}

// Name returns the process name.
func (p *Process) Name() string { return p.name }

// PID returns the process ID.
func (p *Process) PID() int { return p.proc.Pid }

// Signal sends sig to the process; after exit it returns
// os.ErrProcessDone.
func (p *Process) Signal(sig os.Signal) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.exited {
		return os.ErrProcessDone
	}
	if err := p.proc.Signal(sig); err != nil {
		return fmt.Errorf("proc: signal %s: %w", p.name, err)
	}
	return nil
}

// Kill sends SIGKILL to the process and, on Linux, to its whole process
// group and to every process that descends from it, such as the
// ruralz-control that ruralz control serve runs in a group of its own.
// Killing an exited process is not an error.
func (p *Process) Kill() error { return p.kill(p.proc) }

// kill is Kill for the process as its starter knows it.
func (p *Process) kill(process *os.Process) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.exited {
		return nil
	}
	killTree(process.Pid)
	if err := process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("proc: kill %s: %w", p.name, err)
	}
	return nil
}

// Done is closed once the process has exited and its output is captured.
func (p *Process) Done() <-chan struct{} { return p.done }

// Wait waits for the process to exit and returns its exit code (-1 when a
// signal ended it). The error is ctx's when ctx ends first, or a failure
// to wait; a non-zero exit is not an error.
func (p *Process) Wait(ctx context.Context) (int, error) {
	select {
	case <-p.done:
		return p.state.ExitCode(), p.waitErr
	case <-ctx.Done():
		return -1, fmt.Errorf("proc: wait for %s: %w", p.name, ctx.Err())
	}
}

// State returns the exit state once Done is closed, else nil.
func (p *Process) State() *os.ProcessState {
	select {
	case <-p.done:
		return p.state
	default:
		return nil
	}
}

// Output returns copies of the retained tails of stdout and stderr.
func (p *Process) Output() (stdout, stderr []byte) {
	return p.stdout.bytes(), p.stderr.bytes()
}

// BlockStdout stops reading the process's standard output until the
// returned function is called, as a stdout nobody reads: the harness takes
// nothing more from the pipe, so once the pipe's buffer fills the
// process's writes to stdout block. Calling the function, more than once
// is fine, reads again; the process's exit also releases it, and the
// reaper then reads the pipe to its end. Standard error stays read.
func (p *Process) BlockStdout() (unblock func()) { return p.stdout.hold() }

// WaitOutput waits until a line of stdout or stderr matches re and returns
// the submatches of the first match (stdout searched first). It starts
// with the output the rings still hold. re is matched against each line,
// newline included, on its own, and against the unterminated last line as
// it grows, so a match never spans lines; a line longer than MaxLineBytes
// is matched in pieces. Because the unterminated last line is matched as
// it grows (so a prompt can match), a match can come from a line that is
// still being written: when a line reaches the ring in two writes,
// `listening on (\S+)` can capture a prefix such as "127.0". A pattern
// that captures a value from a complete line must end with `\n`; `$`,
// even under (?m), also matches at the end of a partial line. Each byte
// is read and matched once (the last line again as it grows), so waiting
// costs time in proportion to the output written, not to the ring size,
// and does not slow a chatty process. It fails when ctx ends or the
// process exits without a match.
func (p *Process) WaitOutput(ctx context.Context, re *regexp.Regexp) ([]string, error) {
	ms := []*lineMatcher{{r: p.stdout, re: re}, {r: p.stderr, re: re}}
	defer func() {
		for _, m := range ms {
			p.scanned.Add(m.scanned)
		}
	}()
	for {
		outCh, errCh := p.stdout.changed(), p.stderr.changed()
		exited := false
		select {
		case <-p.done:
			exited = true
		default:
		}
		for _, m := range ms {
			if sm := m.scan(); sm != nil {
				return sm, nil
			}
		}
		if exited {
			return nil, fmt.Errorf("proc: %s exited (%v) before its output matched %s", p.name, p.state, re)
		}
		select {
		case <-outCh:
		case <-errCh:
		case <-p.done:
		case <-ctx.Done():
			return nil, fmt.Errorf("proc: %s output never matched %s: %w", p.name, re, ctx.Err())
		}
	}
}

// lineMatcher matches a regexp against one ring's output line by line,
// reading only the bytes written since its previous scan (WaitOutput).
type lineMatcher struct {
	r       *ring
	re      *regexp.Regexp
	off     int64  // ring offset of the next byte to read
	line    []byte // the unterminated last line read so far
	scanned int64  // bytes handed to re
}

// scan reads the output written since the previous scan and returns the
// submatches of the first line matching, or nil.
func (m *lineMatcher) scan() []string {
	held := len(m.line)
	buf, from, end := m.r.since(m.line, m.off)
	if from != m.off {
		// The ring dropped bytes before they were read: the held line
		// does not continue into what follows.
		buf = buf[held:]
	}
	m.off = end
	for {
		i := bytes.IndexByte(buf, '\n')
		if i < 0 {
			break
		}
		if sm := m.match(buf[:i+1]); sm != nil {
			return sm
		}
		buf = buf[i+1:]
	}
	if len(buf) == 0 {
		m.line = m.line[:0]
		return nil
	}
	sm := m.match(buf)
	if len(buf) >= MaxLineBytes {
		// Matched once; the rest of this long line starts a new piece.
		buf = nil
	}
	m.line = append(m.line[:0], buf...)
	return sm
}

func (m *lineMatcher) match(line []byte) []string {
	m.scanned += int64(len(line))
	// Match needs no capture bookkeeping; most lines do not match.
	if !m.re.Match(line) {
		return nil
	}
	sm := m.re.FindSubmatch(line)
	out := make([]string, len(sm))
	for i, s := range sm {
		out[i] = string(s)
	}
	return out
}

// ring keeps the last limit bytes written, optionally tees them to a file,
// and wakes waiters on every write. Its buffer starts small and doubles up
// to limit as output arrives.
type ring struct {
	mu      sync.Mutex
	buf     []byte
	limit   int // bound of len(buf)
	start   int // index of the oldest byte
	n       int // bytes held
	total   int64
	file    *os.File
	fileErr error
	notify  chan struct{} // closed on the next write; nil when nobody waits
	closed  bool
	// held, while set, is the gate every Write waits on before it takes
	// the bytes (hold).
	held atomic.Pointer[chan struct{}]
}

func newRing(limit int) *ring {
	return &ring{buf: make([]byte, min(limit, ringInitialBytes)), limit: limit}
}

// hold makes every Write wait until the returned function, or release,
// opens the gate.
func (r *ring) hold() func() {
	gate := make(chan struct{})
	if !r.held.CompareAndSwap(nil, &gate) {
		return func() {} // already held: the first holder releases
	}
	return func() {
		if r.held.CompareAndSwap(&gate, nil) {
			close(gate)
		}
	}
}

// release opens the gate of a hold, if any.
func (r *ring) release() {
	if g := r.held.Swap(nil); g != nil {
		close(*g)
	}
}

// grow enlarges buf, keeping the held bytes in order, until it holds need
// bytes or reaches limit.
func (r *ring) grow(need int) {
	size := len(r.buf)
	if need <= size || size >= r.limit {
		return
	}
	for size < need && size < r.limit {
		size *= 2
	}
	nb := make([]byte, min(size, r.limit))
	k := copy(nb, r.buf[r.start:min(r.start+r.n, len(r.buf))])
	copy(nb[k:], r.buf[:r.n-k])
	r.buf, r.start = nb, 0
}

// Write never fails, so the child never blocks on a failed log file.
func (r *ring) Write(p []byte) (int, error) {
	if g := r.held.Load(); g != nil {
		<-*g
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.file != nil && r.fileErr == nil {
		if _, err := r.file.Write(p); err != nil {
			r.fileErr = err
		}
	}
	r.total += int64(len(p))
	r.grow(r.n + len(p))
	c := len(r.buf)
	data := p
	if len(data) >= c {
		copy(r.buf, data[len(data)-c:])
		r.start, r.n = 0, c
	} else {
		end := (r.start + r.n) % c
		k := copy(r.buf[end:], data)
		copy(r.buf, data[k:])
		if over := r.n + len(data) - c; over > 0 {
			r.start = (r.start + over) % c
			r.n = c
		} else {
			r.n += len(data)
		}
	}
	if r.notify != nil {
		close(r.notify)
		r.notify = nil
	}
	return len(p), nil
}

// bytes returns a copy of the held bytes, oldest first.
func (r *ring) bytes() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]byte, r.n)
	k := copy(out, r.buf[r.start:min(r.start+r.n, len(r.buf))])
	copy(out[k:], r.buf[:r.n-k])
	return out
}

// since appends to dst the held bytes written at or after offset off and
// returns dst, the offset of the first byte appended (later than off when
// the ring dropped bytes since) and the total written. It copies only
// those bytes, so a waiter holds the lock for the new output alone.
func (r *ring) since(dst []byte, off int64) ([]byte, int64, int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	oldest := r.total - int64(r.n)
	from := max(off, oldest)
	cnt := int(r.total - from)
	if cnt <= 0 {
		return dst, r.total, r.total
	}
	i := (r.start + int(from-oldest)) % len(r.buf)
	first := min(cnt, len(r.buf)-i)
	dst = append(dst, r.buf[i:i+first]...)
	dst = append(dst, r.buf[:cnt-first]...)
	return dst, from, r.total
}

// changed returns a channel closed by the next write (or at once after
// finish).
func (r *ring) changed() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	if r.notify == nil {
		r.notify = make(chan struct{})
	}
	return r.notify
}

// finish closes the log file and wakes every waiter for good.
func (r *ring) finish() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	if r.notify != nil {
		close(r.notify)
		r.notify = nil
	}
	if r.file != nil {
		_ = r.file.Close()
		r.file = nil
	}
}

// closeFile closes the log file of a ring whose process never started.
func (r *ring) closeFile() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.file != nil {
		_ = r.file.Close()
		r.file = nil
	}
}
