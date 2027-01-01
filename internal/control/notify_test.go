// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// manager is a notification socket standing in for systemd.
type manager struct {
	t    *testing.T
	path string
	conn *net.UnixConn
}

// newManager listens on a notification socket whose path fits sun_path,
// skipping the test where datagram Unix sockets do not exist.
func newManager(t *testing.T) *manager {
	t.Helper()
	dir := t.TempDir()
	if len(dir) >= 80 {
		var err error
		if dir, err = os.MkdirTemp("", "sdn"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
	}
	m := &manager{t: t, path: filepath.Join(dir, "notify")}
	pc, err := (&net.ListenConfig{}).ListenPacket(t.Context(), "unixgram", m.path)
	if err != nil {
		t.Skipf("no datagram Unix socket at %s: %v", m.path, err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	c, ok := pc.(*net.UnixConn)
	if !ok {
		t.Fatalf("unixgram listener is a %T", pc)
	}
	m.conn = c
	return m
}

// next returns the next notification, waiting at most waitBound.
func (m *manager) next() string {
	m.t.Helper()
	s, err := m.read(waitBound)
	if err != nil {
		m.t.Fatalf("no notification: %v", err)
	}
	return s
}

// read returns the next notification within d.
func (m *manager) read(d time.Duration) (string, error) {
	if err := m.conn.SetReadDeadline(time.Now().Add(d)); err != nil {
		return "", err
	}
	b := make([]byte, 8192)
	n, err := m.conn.Read(b)
	return string(b[:n]), err
}

// until returns the notifications up to and including want.
func (m *manager) until(want string) []string {
	m.t.Helper()
	var got []string
	for {
		s := m.next()
		if got = append(got, s); s == want {
			return got
		}
	}
}

// dial returns a connection that sends the manager notifications.
func (m *manager) dial() net.Conn {
	m.t.Helper()
	c, err := (&net.Dialer{}).DialContext(m.t.Context(), "unixgram", m.path)
	if err != nil {
		m.t.Fatal(err)
	}
	m.t.Cleanup(func() { _ = c.Close() })
	return c
}

// queued returns the notifications already sent: datagrams reach one
// socket in the order they are sent, so a marker follows them. It goes out
// beside the reads, since a full socket takes it only once they made room.
func (m *manager) queued() []string {
	m.t.Helper()
	c, sent := m.dial(), make(chan error, 1)
	go func() {
		_, err := c.Write([]byte("MARKER=1"))
		sent <- err
	}()
	got := m.until("MARKER=1")
	if err := <-sent; err != nil {
		m.t.Fatal(err)
	}
	return got[:len(got)-1]
}

// TestManagerFullSocket: the notifications that a socket is full of are read
// back, so a test whose replica sent more than fits does not hang.
func TestManagerFullSocket(t *testing.T) {
	m := newManager(t)
	c, sent := m.dial(), 0
	for {
		if err := c.SetWriteDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		_, err := c.Write([]byte("WATCHDOG=1"))
		if errors.Is(err, os.ErrDeadlineExceeded) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		sent++
	}
	if got := m.queued(); len(got) != sent {
		t.Errorf("a full socket gives back %d notifications, want %d", len(got), sent)
	}
}

// stopped checks that the notifications since the last read are those of a
// stop that a signal started: STOPPING=1 with STATUS=draining. A status sync
// under way when the stop starts can name the drain just before.
func (m *manager) stopped() {
	m.t.Helper()
	got := m.queued()
	if len(got) > 1 && got[0] == "STATUS=draining" {
		got = got[1:]
	}
	if len(got) != 1 || got[0] != "STOPPING=1\nSTATUS=draining" {
		m.t.Errorf("notifications of a stop = %q, want STOPPING=1 with STATUS=draining", got)
	}
}

// tick moves the clock by half the watchdog interval. The timer of a tick bounds
// no call only: it is armed until the next one, so the clock moves whatever is
// under way.
func (h *harness) tick() { h.clk.Fake.Advance(15 * time.Second) }

// managed returns a first replica the manager m starts, with a 30-second
// watchdog, not started yet.
func (h *harness) managed(m *manager) *node {
	h.t.Helper()
	n := h.newNode("")
	n.env[EnvAdvertise], n.env["NOTIFY_SOCKET"], n.env["WATCHDOG_USEC"] = n.advertise(), m.path, "30000000"
	return n
}

// fail makes the replica fail and returns it once it exited.
func (n *node) fail() *replica {
	n.h.t.Helper()
	r := n.r
	r.failed <- errors.New("a listener failed")
	select {
	case code := <-n.exit:
		if code != ExitFailure {
			n.h.t.Errorf("exit = %d, want %d", code, ExitFailure)
		}
	case <-time.After(waitBound):
		n.h.t.Fatal("the replica did not stop")
	}
	n.r = nil
	return r
}

// TestNotifyServiceManager: a replica started by systemd sends READY=1
// with its readiness once its ports serve, ready or not, then STATUS=
// once the Control Store loaded and its ports have their certificates,
// WATCHDOG=1 as soon as the admin server and the Control Store answered and
// every half interval after, and STOPPING=1 when a signal stops it.
func TestNotifyServiceManager(t *testing.T) {
	h, m := newHarness(t), newManager(t)
	n := h.managed(m)
	n.start()
	ready, status, ok := strings.Cut(m.next(), "\n")
	if ready != "READY=1" || !ok || (status != "STATUS=ready" && !strings.HasPrefix(status, "STATUS=not ready: "+reasonLoading) && status != "STATUS=not ready: "+adminapi.ReasonListenersUnbound+" "+noCertificateFor("8090, 8091 and 8092")) {
		t.Fatalf("the first notification = %q and %q, want READY=1 with the readiness", ready, status)
	}
	if code, body := n.admin(t, "/healthz", false); code != 200 {
		t.Errorf("/healthz after READY=1 = %d %s", code, body)
	}
	pinged := false
	for status != "STATUS=ready" || !pinged {
		switch s := m.next(); {
		case s == "WATCHDOG=1":
			pinged = true
		case strings.HasPrefix(s, "STATUS=") && s != status:
			status = s
		default:
			t.Fatalf("notification %q after %q", s, status)
		}
	}
	if got := m.queued(); len(got) != 0 {
		t.Fatalf("notifications %q on a clock that stands still, want none", got)
	}
	h.tick()
	if s := m.next(); s != "WATCHDOG=1" {
		t.Errorf("after half the watchdog interval = %q, want WATCHDOG=1", s)
	}
	n.stop()
	m.stopped()
}

// TestNotifyRetired: a replica whose deployment is retired tells the service
// manager why it is not ready, and goes on running.
func TestNotifyRetired(t *testing.T) {
	h, m := newHarness(t), newManager(t)
	n := h.managed(m)
	n.start()
	// STATUS=ready comes with READY=1 or once the Control Store loaded, and
	// the one WATCHDOG=1 on a clock that stands still before or after it.
	for ready, pinged := false, false; !ready || !pinged; {
		s := m.next()
		ready, pinged = ready || strings.HasSuffix(s, "STATUS=ready"), pinged || s == "WATCHDOG=1"
	}
	close(n.r.retirement.told)
	if got := m.next(); got != "STATUS=not ready: "+adminapi.ReasonListenersUnbound+" "+detailRetired {
		t.Errorf("a retired replica sent %q", got)
	}
	n.stop()
	m.stopped()
}

// TestNotifyFailure: a replica that fails sends no STOPPING=1, so the
// service manager sees a failure and not a stop that was asked for.
func TestNotifyFailure(t *testing.T) {
	h, m := newHarness(t), newManager(t)
	n := h.managed(m)
	n.start()
	m.until("WATCHDOG=1")
	n.fail()
	for _, s := range m.queued() {
		if strings.Contains(s, "STOPPING=1") || strings.Contains(s, "draining") {
			t.Errorf("a failed replica sent %q", s)
		}
	}
}

// TestNotifyFailureKeepsStatus: the last STATUS= of a replica that failed is
// the readiness it failed with. Neither the drain of its stop replaces it nor
// a status sync that comes after the failure, as one does when the Control
// Store loads or the deployment retires while the replica stops.
func TestNotifyFailureKeepsStatus(t *testing.T) {
	h, m := newHarness(t), newManager(t)
	n := h.managed(m)
	n.start()
	waitFor(t, "the replica to be ready", func() bool { return len(n.r.readiness().Reasons) == 0 })
	n.r.bound.Store(false)
	r := n.fail()
	r.syncStatus(t.Context())
	last := ""
	for _, s := range m.queued() {
		if _, status, ok := strings.Cut(s, "STATUS="); ok {
			last = status
		}
	}
	if want := "not ready: " + adminapi.ReasonListenersUnbound; last != want {
		t.Errorf("the last STATUS= of a failed replica = %q, want %q", last, want)
	}
}

// TestWatchdogHungStore: while the Control Store hangs applying an entry
// the replica sends no WATCHDOG=1, so the service manager restarts it,
// and sends one again once the store answers.
func TestWatchdogHungStore(t *testing.T) {
	h, m := newHarness(t), newManager(t)
	n := h.managed(m)
	n.start()
	m.until("WATCHDOG=1")
	waitFor(t, "the replica to lead", func() bool { return n.leads() && n.issued() })
	// A reader that never returns blocks the next application, and with it
	// every later read.
	reading, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 2)
	go func() {
		done <- n.r.store.View(func(controlstore.View) { close(reading); <-release })
	}()
	<-reading
	entry, err := audit.Entry{Time: h.clk.Now(), Actor: audit.Actor{Kind: audit.ActorSystem, Name: n.r.id}, Action: audit.ActionConfigApplied, Target: "test", Result: audit.ResultSuccess}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		_, err := n.r.store.Propose(context.WithoutCancel(t.Context()), controlstore.Proposal{Ops: []controlstore.Op{controlstore.AppendAudit{Entries: [][]byte{entry}}}})
		done <- err
	}()
	late := `"part":"Control Store"`
	waitFor(t, "the Control Store to count as hung", func() bool {
		h.tick()
		return strings.Contains(n.out.String(), late)
	})
	m.queued()
	h.tick()
	h.tick()
	if got := m.queued(); len(got) != 0 {
		t.Errorf("notifications of a hung replica = %q, want none", got)
	}
	close(release)
	for range 2 {
		if err := <-done; err != nil {
			t.Errorf("the released store: %v", err)
		}
	}
	waitFor(t, "WATCHDOG=1 once the store answers", func() bool {
		h.tick()
		// The probes run on real time: leave them some before the next tick.
		s, err := m.read(250 * time.Millisecond)
		return err == nil && s == "WATCHDOG=1"
	})
}

// TestNotifySettings: settings of the service manager the replica cannot
// use are logged, and the replica serves without them.
func TestNotifySettings(t *testing.T) {
	for name, tc := range map[string]struct {
		socket, usec, want string
	}{
		"a socket that is no path":       {socket: "notify", usec: "30000000", want: "service manager socket unusable"},
		"an unreadable interval":         {usec: "soon", want: "watchdog settings unreadable"},
		"a socket nobody listens on":     {socket: "/nonexistent/notify", want: `"reason":"READY=1"`},
		"no service manager, no message": {},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			n := h.newNode("")
			n.env[EnvAdvertise], n.env["NOTIFY_SOCKET"], n.env["WATCHDOG_USEC"] = n.advertise(), tc.socket, tc.usec
			n.start()
			waitFor(t, "the replica to load", func() bool { return len(n.r.readiness().Reasons) == 0 })
			n.stop()
			out := n.out.String()
			if tc.want != "" && !strings.Contains(out, tc.want) {
				t.Errorf("the log lacks %q:\n%s", tc.want, out)
			}
			if tc.want == "" && (strings.Contains(out, "not delivered") || strings.Contains(out, "service manager")) {
				t.Errorf("a replica without a service manager logged about one:\n%s", out)
			}
		})
	}
}
