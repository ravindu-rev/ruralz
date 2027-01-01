// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package launch

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
)

// envFakeNode makes the test binary act as a ruralzd that stops as the
// variable says (fakeNode).
const envFakeNode = "RURALZ_TEST_FAKE_NODE"

// How a fakeNode stops.
const (
	// slow takes its first SIGTERM after its third /readyz answer, and shows
	// the Drain from the next one on.
	slow = "slow"
	// silent takes both SIGTERMs, and answers no /readyz.
	silent = "silent"
	// unchanged takes both SIGTERMs, and never shows the Drain.
	unchanged = "unchanged"
	// short exits at its first SIGTERM.
	short = "short"
)

// actAsNode acts as the fakeNode that the environment asks for, and returns its exit code; ok
// is false in a process that is none.
func actAsNode() (code int, ok bool) {
	how := os.Getenv(envFakeNode)
	if how == "" {
		return 0, false
	}
	return fakeNode(how), true
}

// fakeNode is a ruralzd with an admin port, which it names in its admin.json and
// whose URL it prints first, that serves the test render given(how). It then
// prints each SIGTERM that it takes and each answer that it gives on /readyz,
// removes its admin.json at its first SIGTERM and exits at its second.
func fakeNode(how string) int {
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, syscall.SIGTERM)
	answered, drains := make(chan struct{}), make(chan struct{})
	var asked atomic.Int64
	answer := func(w http.ResponseWriter, status int, body string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
	srv := &http.Server{ReadHeaderTimeout: time.Minute, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := asked.Add(1)
		switch {
		case how == silent:
			<-r.Context().Done()
		case how == slow && n > 3:
			<-drains
			fmt.Println("draining")
			answer(w, http.StatusServiceUnavailable, `{"status":"not_ready","reasons":[{"reason":"`+adminapi.ReasonDraining+`"}]}`)
		default:
			fmt.Println("ready")
			answer(w, http.StatusOK, `{"status":"ready","revision":"`+given(how, 0).TestDigest.Short()+`"}`)
			if n == 3 {
				close(answered)
			}
		}
	})}
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp4", "127.0.0.1:0")
	if err != nil {
		fmt.Println(err)
		return 1
	}
	record := filepath.Join(os.Getenv(envDataDir), nodedir.AdminFile)
	if err := recordAdmin(record, ln.Addr()); err != nil {
		fmt.Println(err)
		return 1
	}
	fmt.Printf("admin http://%s\n", ln.Addr())
	go func() { _ = srv.Serve(ln) }()
	if how == slow {
		<-answered
	}
	<-sigs
	if err := os.Remove(record); err != nil { //nolint:gosec // G703: a file of the test's own data directory.
		fmt.Println(err)
		return 1
	}
	fmt.Println("SIGTERM")
	close(drains)
	if how == short {
		return 0
	}
	<-sigs
	fmt.Println("SIGTERM")
	return 0
}

// recordAdmin writes the admin.json path of a ruralzd whose admin API listens at
// at.
func recordAdmin(path string, at net.Addr) error {
	addr, err := netip.ParseAddrPort(at.String())
	if err != nil {
		return err
	}
	data, err := nodedir.Admin{Format: nodedir.AdminFormat, Addresses: []netip.AddrPort{addr}, Since: epoch()}.Encode()
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600) //nolint:gosec // G703: a file of the test's own data directory.
}

// lockedBuffer is a buffer safe for concurrent use.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// launchFake launches a fakeNode that stops as how says, with the options lo,
// its log copied to logs, and returns its Supervisor, which receives the signals
// sigs.
func launchFake(t *testing.T, how string, lo Options, sigs <-chan os.Signal, logs io.Writer) *Supervisor {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ws, err := NewWorkspace("ruralz-launch-test-", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.Remove() })
	sup := NewSupervisor(ws, self, lo, sigs, func(err error) { t.Errorf("a SIGTERM was not sent: %v", err) })
	// A child built for coverage has a place for its counters, without which it
	// warns on standard error.
	env := []string{envFakeNode + "=" + how, envDataDir + "=" + ws.DataDir(), "GOCOVERDIR=" + t.TempDir()}
	if sup.Child, err = start(t.Context(), program{binary: self, environ: env, logs: logs}, lo.timer()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		sup.Child.Kill()
		<-sup.Child.Done()
	})
	return sup
}

// adminLine is the first line that a fakeNode prints, with its admin port.
const adminLine = `admin http://127\.0\.0\.1:(\d+)`

// superviseFake launches a fakeNode that stops as how says, on clk, and returns
// its Supervisor and its log. The Supervisor receives the signals sigs. The
// child has moved to its admin port from that of an earlier test render, where
// nothing listens any more.
func superviseFake(t *testing.T, how string, clk *clocktest.Fake, sigs <-chan os.Signal) (*Supervisor, *lockedBuffer) {
	t.Helper()
	const left = 9901
	lo, logs := Options{Clock: clk, Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr == "127.0.0.1:"+strconv.Itoa(left) {
			return nil, syscall.ECONNREFUSED
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}}, &lockedBuffer{}
	sup := launchFake(t, how, lo, sigs, logs)
	port, err := strconv.Atoi(awaitLine(t, sup.Child, logs, adminLine)[1])
	if err != nil {
		t.Fatal(err)
	}
	sup.Admin.follow(given("earlier", left))
	sup.Admin.follow(given(how, port))
	return sup, logs
}

// awaitLine waits in real time until c has printed a line that is what pattern
// describes, and returns its parts.
func awaitLine(t *testing.T, c *Child, logs *lockedBuffer, pattern string) []string {
	t.Helper()
	line := regexp.MustCompile("(?m)^" + pattern + "$")
	deadline := time.Now().Add(30 * time.Second)
	for {
		// Read the end first: a child that has ended printed all it had to.
		ended := c.Exited() || time.Now().After(deadline)
		if parts := line.FindStringSubmatch(logs.String()); parts != nil {
			return parts
		}
		if ended {
			t.Fatalf("the child printed no line %s:\n%s", pattern, logs)
		}
		time.Sleep(time.Millisecond)
	}
}

// shutdownAtOnce runs sup.ShutdownAtOnce(ctx), moving clk on by step, steps
// times, each time once the stop waits for that time. With taken the clock
// stands still until the child has taken its first SIGTERM, for which the stop
// leaves it DrainBound.
func shutdownAtOnce(ctx context.Context, t *testing.T, sup *Supervisor, logs *lockedBuffer, clk *clocktest.Fake, step time.Duration, steps int, taken bool) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		sup.ShutdownAtOnce(ctx)
	}()
	if taken {
		awaitLine(t, sup.Child, logs, "SIGTERM")
	}
	wait, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	for i := range steps {
		if err := clk.BlockUntilDue(wait, clk.Now().Add(step)); err != nil { //nolint:contextcheck // the wait is the test's, whatever becomes of the stop.
			t.Fatalf("the stop does not wait after %d steps: %v\n%s", i, err, logs)
		}
		clk.Advance(step)
	}
	select {
	case <-done:
	case <-wait.Done():
		t.Fatalf("the stop did not end after %d steps:\n%s", steps, logs)
	}
}

// slowLog is what a slow child prints when it is stopped as it should be.
const slowLog = "ready\nready\nready\nSIGTERM\ndraining\nSIGTERM\n"

// TestShutdownAtOnce: a child that nobody uses any more gets its second SIGTERM
// once it shows on /readyz that it has taken the first, with which a second one
// before that could merge, or after DrainBound when it does not show it; one
// that exits at the first gets no second. The clock of the CLI moves only while
// the stop waits for it, so the time that the stop takes is exact.
func TestShutdownAtOnce(t *testing.T) {
	for _, tc := range []struct {
		how string
		// step is what the stop waits for, and steps how often it does.
		step  time.Duration
		steps int
		// taken says that the child takes its first SIGTERM at once.
		taken bool
		// terms is how many SIGTERMs the child takes, and log what it prints,
		// "" where that is not always the same.
		terms int
		log   string
	}{
		{how: slow, step: DrainInterval, steps: 3, terms: 2, log: slowLog},
		{how: silent, step: DrainBound, steps: 1, taken: true, terms: 2},
		{how: unchanged, step: DrainInterval, steps: int(DrainBound / DrainInterval), taken: true, terms: 2},
		{how: short, taken: true, terms: 1},
	} {
		t.Run(tc.how, func(t *testing.T) {
			clk := clocktest.New(epoch())
			sup, logs := superviseFake(t, tc.how, clk, nil)
			shutdownAtOnce(t.Context(), t, sup, logs, clk, tc.step, tc.steps, tc.taken)
			_, log, _ := strings.Cut(logs.String(), "\n")
			if tc.log != "" && log != tc.log {
				t.Errorf("the child printed\n%s\nwant\n%s", log, tc.log)
			}
			if n := strings.Count(log, "SIGTERM"); n != tc.terms || sup.Child.Killed() || sup.Child.Status() != "exit status 0" {
				t.Errorf("the child took %d SIGTERMs and ended with %s, want %d and exit status 0:\n%s", n, sup.Child.Status(), tc.terms, log)
			}
		})
	}
}

// TestShutdownAtOnceAfterAnInterruption: the end of the CLI's context and its
// signals neither end the stop nor send the second SIGTERM before the child has
// taken the first.
func TestShutdownAtOnceAfterAnInterruption(t *testing.T) {
	clk, sigs := clocktest.New(epoch()), make(chan os.Signal, 2)
	sup, logs := superviseFake(t, slow, clk, sigs)
	sigs <- os.Interrupt
	sigs <- os.Interrupt
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	shutdownAtOnce(ctx, t, sup, logs, clk, DrainInterval, 3, false)
	if _, log, _ := strings.Cut(logs.String(), "\n"); log != slowLog {
		t.Errorf("the child printed\n%s\nwant\n%s", log, slowLog)
	}
}

// brokenLog is a writer of a child's log whose writes panic; it is closed at the
// first.
type brokenLog struct {
	first sync.Once
	used  chan struct{}
}

func (l *brokenLog) Write([]byte) (int, error) {
	l.first.Do(func() { close(l.used) })
	goroutinetest.Panic()
	return 0, nil
}

// TestChildFault: a panic of what copies the log of a child, or of what waits for the
// child, goes on in the command's goroutine, once, whichever way that waits for the
// exit. The child was stopped with SIGTERM and reaped before.
func TestChildFault(t *testing.T) {
	ends := map[string]func(ctx context.Context, sup *Supervisor){
		"Stop":           func(ctx context.Context, sup *Supervisor) { _ = sup.Stop(ctx) },
		"Shutdown":       func(_ context.Context, sup *Supervisor) { sup.Shutdown() },
		"ShutdownAtOnce": func(ctx context.Context, sup *Supervisor) { sup.ShutdownAtOnce(ctx) },
		"AwaitReady":     func(ctx context.Context, sup *Supervisor) { _ = sup.AwaitReady(ctx, DefaultReadyTimeout) },
	}
	check := func(t *testing.T, sup *Supervisor, end func(context.Context, *Supervisor)) {
		t.Helper()
		sup.Admin.follow(given(short, 9901))
		goroutinetest.Check(t, goroutinetest.Run(t, "the command's wait", func() { end(t.Context(), sup) })())
		goroutinetest.Within(t, "a later look at the child", func() {
			if status := sup.Child.Status(); !sup.Child.Exited() || status != "exit status 0" || sup.Child.Killed() {
				t.Errorf("the child ended with %s, want exit status 0", status)
			}
		})
	}
	for name, end := range ends {
		t.Run("the log, in "+name, func(t *testing.T) {
			logs := &brokenLog{used: make(chan struct{})}
			sup := launchFake(t, short, Options{Clock: clocktest.New(epoch())}, nil, logs)
			<-logs.used
			check(t, sup, end)
		})
	}
	t.Run("the wait", func(t *testing.T) {
		clk, logs := goroutinetest.OnUse(clocktest.New(epoch()), goroutinetest.PanicIn("(*Child).wait(")), &lockedBuffer{}
		sup := launchFake(t, short, Options{Clock: clk}, nil, logs)
		awaitLine(t, sup.Child, logs, adminLine)
		check(t, sup, ends["Shutdown"])
	})
}

// TestShutdownAtOnceWithoutAChild: a run that ended before its launch, or
// whose child has exited, has nothing to stop.
func TestShutdownAtOnceWithoutAChild(t *testing.T) {
	clk := clocktest.New(epoch())
	NewSupervisor(nil, "ruralzd", Options{Clock: clk}, nil, nil).ShutdownAtOnce(t.Context())
	sup, logs := superviseFake(t, short, clk, nil)
	sup.Terminate()
	<-sup.Child.Done()
	sup.ShutdownAtOnce(t.Context())
	if n := strings.Count(logs.String(), "SIGTERM"); n != 1 {
		t.Errorf("the child took %d SIGTERMs, want 1:\n%s", n, logs)
	}
}
