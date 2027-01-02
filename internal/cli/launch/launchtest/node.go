// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package launchtest

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/cli/adminclient"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// Loopback is a loopback interface of the test's own: what listens on a port
// is what the test put there, so a test uses any port, 9901 included, without
// taking it from the machine or meeting another process there. Its Dial is
// launch.Options.Dial.
type Loopback struct {
	srv *httptest.Server

	mu    sync.Mutex
	at    map[int]http.Handler
	calls []Call
}

// Call is a request that something on a Loopback received.
type Call struct {
	// Port is where, and Path what for.
	Port int
	Path string
	// Token says that the request carried a bearer token.
	Token bool
}

// NewLoopback returns a Loopback on which nothing listens.
func NewLoopback(t testing.TB) *Loopback {
	t.Helper()
	l := &Loopback{at: map[int]http.Handler{}}
	l.srv = httptest.NewServer(http.HandlerFunc(l.serve))
	t.Cleanup(l.srv.Close)
	return l
}

// Listen has h listen on port, nil for nothing.
func (l *Loopback) Listen(port int, h http.Handler) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if h == nil {
		delete(l.at, port)
		return
	}
	l.at[port] = h
}

// Dial connects to what listens on addr; where nothing does, the connection is
// refused at once.
func (l *Loopback) Dial(ctx context.Context, network, addr string) (net.Conn, error) {
	if l.handler(addr) == nil {
		return nil, &net.OpError{Op: "dial", Net: network, Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	}
	return (&net.Dialer{}).DialContext(ctx, network, l.srv.Listener.Addr().String())
}

// Calls returns the requests received since the last call of Calls.
func (l *Loopback) Calls() []Call {
	l.mu.Lock()
	defer l.mu.Unlock()
	calls := l.calls
	l.calls = nil
	return calls
}

// handler returns what listens on addr, 127.0.0.1:<port>; nil for nothing.
func (l *Loopback) handler(addr string) http.Handler {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.at[portOf(addr)]
}

// serve hands a request to what listens on the port that it was sent to.
func (l *Loopback) serve(w http.ResponseWriter, r *http.Request) {
	h := l.handler(r.Host)
	l.mu.Lock()
	l.calls = append(l.calls, Call{Port: portOf(r.Host), Path: r.URL.Path, Token: bearer(r)})
	l.mu.Unlock()
	if h == nil {
		http.Error(w, "nothing listens here any more", http.StatusBadGateway)
		return
	}
	h.ServeHTTP(w, r)
}

// portOf returns the port of 127.0.0.1:<port>, 0 for another address.
func portOf(addr string) int {
	port, ok := strings.CutPrefix(addr, "127.0.0.1:")
	if !ok {
		return 0
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		return 0
	}
	return n
}

// bearer reports whether r carries a bearer token.
func bearer(r *http.Request) bool {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok && token != ""
}

// Node is the admin API of a ruralzd, as far as the launcher, ruralz dev run and
// ruralz test run use it: /readyz for anybody, and with a token /debug/snapshots
// and /test/messages, where each message is done at the first attempt. It
// listens nowhere until Move, and says where in the admin.json of its data
// directory.
type Node struct {
	t       testing.TB
	lo      *Loopback
	dataDir string

	mu       sync.Mutex
	port     int
	moves    int
	revision string
	reasons  []adminapi.ReadyReason
	rejected *adminapi.Rejection
	broken   bool
	messages []adminapi.TestMessage
}

// NewNode returns a Node on lo, with the data directory dataDir, that serves no
// Revision.
func NewNode(t testing.TB, lo *Loopback, dataDir string) *Node {
	return &Node{t: t, lo: lo, dataDir: dataDir, reasons: []adminapi.ReadyReason{{Reason: adminapi.ReasonNoRevision}}}
}

// Hold writes the holder.json of a ruralzd of version in its data directory, as
// ruralzd does before its admin API listens.
func Hold(t testing.TB, dataDir, version string) {
	t.Helper()
	id, err := ulid.Parse("01ARYZ6S41TSV4RRFFQ69G5FAV")
	if err != nil {
		t.Fatal(err)
	}
	h, err := nodedir.NewHolder(id, version)
	if err != nil {
		t.Fatal(err)
	}
	data, err := h.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, nodedir.HolderFile), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Move moves the admin API to port, away from the port before, in the order of a
// ruralzd: it listens at port, says so in admin.json, and leaves the port
// before.
func (n *Node) Move(port int) {
	n.t.Helper()
	n.mu.Lock()
	before := n.port
	n.port = port
	n.moves++
	moves := n.moves
	n.mu.Unlock()
	if before == port {
		return
	}
	n.lo.Listen(port, n)
	SayAdmin(n.t, n.dataDir, port, time.Date(2026, 12, 1, 0, 0, moves, 0, time.UTC))
	if before != 0 {
		n.lo.Listen(before, nil)
	}
}

// SayAdmin writes the admin.json of a ruralzd whose admin API listens on port
// since since into its data directory.
func SayAdmin(t testing.TB, dataDir string, port int, since time.Time) {
	t.Helper()
	rec := nodedir.Admin{Format: nodedir.AdminFormat, Since: since}
	for _, host := range []string{"127.0.0.1", "::1"} {
		rec.Addresses = append(rec.Addresses, netip.MustParseAddrPort(net.JoinHostPort(host, strconv.Itoa(port))))
	}
	data, err := rec.Encode()
	if err == nil {
		err = nodedir.WriteFileAtomic(dataDir, nodedir.AdminFile, data, nodedir.FilePerm)
	}
	if err != nil {
		t.Error(err)
	}
}

// Name has /readyz name revision, rev-<12 hex>, as the active one; "" is a
// Node that is not ready.
func (n *Node) Name(revision string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.revision = revision
}

// Lack makes reasons those for which the Node is not ready, no_revision alone
// before the first call.
func (n *Node) Lack(reasons ...adminapi.ReadyReason) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.reasons = reasons
}

// Reject makes rej lastRejected of /debug/snapshots, nil for none.
func (n *Node) Reject(rej *adminapi.Rejection) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.rejected = rej
}

// Break makes /debug/snapshots fail while broken is set.
func (n *Node) Break(broken bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.broken = broken
}

// Messages returns the messages that /test/messages has taken.
func (n *Node) Messages() []adminapi.TestMessage {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.messages)
}

// ServeHTTP answers a request to the admin API.
func (n *Node) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n.mu.Lock()
	defer n.mu.Unlock()
	answer := func(status int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
	switch {
	case r.URL.Path == adminclient.PathReadyz && n.revision == "":
		answer(http.StatusServiceUnavailable, adminapi.Readyz{Status: "not_ready", Reasons: n.reasons})
	case r.URL.Path == adminclient.PathReadyz:
		answer(http.StatusOK, adminapi.Readyz{Status: "ready", Revision: n.revision})
	case r.URL.Path != adminclient.PathSnapshots && r.URL.Path != adminclient.PathTestMessages:
		w.WriteHeader(http.StatusNotFound)
	case !bearer(r):
		w.WriteHeader(http.StatusUnauthorized)
	case r.URL.Path == adminclient.PathTestMessages:
		var m adminapi.TestMessage
		if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&m) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		n.messages = append(n.messages, m)
		answer(http.StatusOK, adminapi.TestOutcome{Attempts: 1, Status: http.StatusOK, Result: adminapi.TestDone})
	case n.broken:
		w.WriteHeader(http.StatusInternalServerError)
	default:
		answer(http.StatusOK, adminapi.Snapshots{Snapshots: []adminapi.SnapshotInfo{}, LastRejected: n.rejected})
	}
}
