// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package launch

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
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
	"github.com/ravindu-rev/ruralz/internal/cli/launch/launchtest"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
)

// given returns a test render of content whose admin port is port.
func given(content string, port int) *Render {
	return &Render{TestDigest: revision.Sum([]byte(content)), Admin: Port{Name: "admin", Port: port, TestPort: port}}
}

// followed returns the Admin of a child on a loopback of the test's own.
func followed(t *testing.T) (*Admin, *launchtest.Loopback, *launchtest.Node) {
	t.Helper()
	lo, ws := launchtest.NewLoopback(t), newTestWorkspace(t)
	return &Admin{ws: ws, o: Options{Dial: lo.Dial}}, lo, launchtest.NewNode(t, lo, ws.DataDir())
}

// answering is another process that answers every request with status and body.
func answering(status int, body string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
}

// TestAdminFollowsTheChild: the Admin finds the child wherever the activations
// of its test renders took it, with one question, and asks no other process,
// whatever it answers on a port of a test render.
func TestAdminFollowsTheChild(t *testing.T) {
	// The first test render, and three later ones: a and c share an admin port.
	const portA, portB, portD = 9901, 9902, 9903
	a, b, c, d := given("a", portA), given("b", portB), given("c", portA), given("d", portD)
	back := given("a", portA)
	// step is what happens, and then what one question to the child finds.
	type step struct {
		// give is given to the child, which then listens on port, 0 for where
		// it was, and names name, nil for what it named.
		give *Render
		port int
		name *Render
		// want is the test render that the child is found to serve, on port at.
		want *Render
		at   int
	}
	start := step{give: a, port: portA, name: a, want: a, at: portA}
	for _, tc := range []struct {
		name string
		// other is what listens on otherPort as soon as the child does not.
		otherPort int
		other     http.Handler
		steps     []step
	}{
		{name: "one test render", steps: []step{start, {want: a, at: portA}}},
		{name: "the port stays", steps: []step{start, {give: c, name: c, want: c, at: portA}}},
		{name: "the port moves", steps: []step{
			start,
			{give: b, want: a, at: portA},
			{port: portB, name: b, want: b, at: portB},
			{want: b, at: portB},
		}},
		{name: "the port moves before the Revision is named", steps: []step{
			start,
			{give: b, port: portB, want: a, at: portB},
			{name: b, want: b, at: portB},
		}},
		{name: "a second one before the first is active", steps: []step{
			start,
			{give: b, want: a, at: portA},
			{give: d, port: portB, name: b, want: b, at: portB},
			{port: portD, name: d, want: d, at: portD},
		}},
		{name: "a second one instead of the first", steps: []step{
			start,
			{give: b, want: a, at: portA},
			{give: d, port: portD, name: d, want: d, at: portD},
		}},
		{name: "back", steps: []step{
			start,
			{give: b, port: portB, name: b, want: b, at: portB},
			{give: back, want: b, at: portB},
			{port: portA, name: back, want: back, at: portA},
		}},
		{name: "back before the child moved", steps: []step{
			start, {give: b, want: a, at: portA}, {give: back, want: back, at: portA},
		}},
		{name: "refused, another process has the port", otherPort: portB, other: answering(http.StatusOK, `{"status":"ready"}`), steps: []step{
			start, {give: b, want: a, at: portA},
		}},
		{name: "another process takes the port that the child left", otherPort: portA, other: answering(http.StatusOK, `{"status":"ready","revision":"rev-0123456789ab"}`), steps: []step{
			start,
			{give: b, port: portB, name: b, want: b, at: portB},
			{want: b, at: portB},
		}},
		{name: "another process names a test render that the child served", otherPort: portA, other: answering(http.StatusOK, `{"status":"ready","revision":"`+a.TestDigest.Short()+`"}`), steps: []step{
			start,
			{give: b, port: portB, name: b, want: b, at: portB},
		}},
		{name: "another process that is not ready", otherPort: portA, other: answering(http.StatusServiceUnavailable, `{"status":"not_ready"}`), steps: []step{
			start, {give: b, port: portB, name: b, want: b, at: portB},
		}},
		{name: "another process without an admin API", otherPort: portA, other: answering(http.StatusNotFound, "no such page"), steps: []step{
			start, {give: b, port: portB, name: b, want: b, at: portB},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			admin, lo, node := followed(t)
			at := 0
			for i, s := range tc.steps {
				if s.give != nil {
					admin.follow(s.give)
				}
				if s.port != 0 {
					node.Move(s.port)
					at = s.port
				}
				if tc.other != nil && at != tc.otherPort {
					lo.Listen(tc.otherPort, tc.other)
				}
				if s.name != nil {
					node.Name(s.name.TestDigest.Short())
				}
				got, err := admin.Served(t.Context())
				if got != s.want || err != nil {
					t.Fatalf("step %d: the child serves %+v, %v; want %+v", i+1, got, err, s.want)
				}
				if url := "http://127.0.0.1:" + strconv.Itoa(s.at); admin.URL() != url {
					t.Errorf("step %d: the admin API is at %s, want %s", i+1, admin.URL(), url)
				}
				if calls, want := lo.Calls(), []launchtest.Call{{Port: s.at, Path: adminclient.PathReadyz}}; !slices.Equal(calls, want) {
					t.Errorf("step %d: the calls were %+v, want %+v", i+1, calls, want)
				}
			}
		})
	}
}

// TestAdminWithoutARevision: an answer that names no test render is none that the
// child serves, and Readyz gives it as it is. Without an answer it says why, and
// no other process is asked, though it has the port and says that it is ready.
func TestAdminWithoutARevision(t *testing.T) {
	const port = 9901
	at := "http://127.0.0.1:" + strconv.Itoa(port)
	first := given("first", port)
	other := answering(http.StatusOK, `{"status":"ready","revision":"`+first.TestDigest.Short()+`"}`)
	broken := func(t *testing.T, ws *Workspace) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(ws.DataDir(), nodedir.AdminFile), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		// child is what the child does.
		child func(t *testing.T, admin *Admin, lo *launchtest.Loopback, node *launchtest.Node)
		// ready and reasons are the answer, err the error in its place.
		ready   bool
		reasons string
		err     []string
	}{
		{name: "not ready yet", reasons: adminapi.ReasonNoRevision, child: func(_ *testing.T, _ *Admin, _ *launchtest.Loopback, node *launchtest.Node) {
			node.Move(port)
		}},
		{name: "a Drain", reasons: adminapi.ReasonDraining, child: func(_ *testing.T, _ *Admin, _ *launchtest.Loopback, node *launchtest.Node) {
			node.Lack(adminapi.ReadyReason{Reason: adminapi.ReasonDraining})
			node.Move(port)
		}},
		{name: "an unknown Revision", ready: true, child: func(_ *testing.T, _ *Admin, _ *launchtest.Loopback, node *launchtest.Node) {
			node.Name("rev-0123456789ab")
			node.Move(port)
		}},
		{name: "no admin.json", err: []string{errNotListening.Error()}, child: func(_ *testing.T, _ *Admin, lo *launchtest.Loopback, _ *launchtest.Node) {
			lo.Listen(port, other)
		}},
		{name: "an admin.json that cannot be read", err: []string{"read admin.json: "}, child: func(t *testing.T, admin *Admin, lo *launchtest.Loopback, _ *launchtest.Node) {
			lo.Listen(port, other)
			broken(t, admin.ws)
		}},
		{name: "nothing listens any more", err: []string{at, syscall.ECONNREFUSED.Error()}, child: func(_ *testing.T, _ *Admin, lo *launchtest.Loopback, node *launchtest.Node) {
			node.Move(port)
			lo.Listen(port, nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			admin, lo, node := followed(t)
			admin.follow(first)
			tc.child(t, admin, lo, node)
			if rend, err := admin.Served(t.Context()); rend != nil || (err != nil) != (tc.err != nil) {
				t.Errorf("Served = %+v, %v", rend, err)
			}
			ans, err := admin.Readyz(t.Context())
			for _, want := range tc.err {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("Readyz = %+v, %v; want an error with %q", ans, err, want)
				}
			}
			if tc.err == nil && (err != nil || ans.Ready != tc.ready || tc.reasons != "" && Reasons(ans) != tc.reasons) {
				t.Errorf("Readyz = %+v, %v; want ready %v, reasons %q", ans, err, tc.ready, tc.reasons)
			}
			if calls := lo.Calls(); tc.err != nil && len(calls) != 0 {
				t.Errorf("another process was asked: %+v", calls)
			}
			if admin.URL() != at {
				t.Errorf("the admin API is at %s, want %s", admin.URL(), at)
			}
		})
	}
}

// TestAdminSendsNothingToAnotherProcess: a child that leaves its port while the
// CLI connects to it is not taken for the one that has the port next, though the
// connection stands: nothing is sent, the operator token least of all. The next
// question reaches the child where it is then.
func TestAdminSendsNothingToAnotherProcess(t *testing.T) {
	const portA, portB = 9901, 9902
	first := given("first", portA)
	for _, tc := range []struct {
		name string
		// leave is what the child does, and now where it is then, 0 for nowhere.
		leave func(t *testing.T, ws *Workspace, node *launchtest.Node)
		now   int
	}{
		{name: "it moves", now: portB, leave: func(_ *testing.T, _ *Workspace, node *launchtest.Node) { node.Move(portB) }},
		{name: "it moves and comes back", now: portA, leave: func(_ *testing.T, _ *Workspace, node *launchtest.Node) {
			node.Move(portB)
			node.Move(portA)
		}},
		{name: "it drains", leave: func(t *testing.T, ws *Workspace, _ *launchtest.Node) {
			t.Helper()
			if err := os.Remove(filepath.Join(ws.DataDir(), nodedir.AdminFile)); err != nil {
				t.Error(err)
			}
		}},
		{name: "its admin.json cannot be read", leave: func(t *testing.T, ws *Workspace, _ *launchtest.Node) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(ws.DataDir(), nodedir.AdminFile), []byte("{"), 0o600); err != nil {
				t.Error(err)
			}
		}},
	} {
		for _, question := range []struct {
			name string
			ask  func(ctx context.Context, admin *Admin) error
		}{
			{"readyz", func(ctx context.Context, admin *Admin) error { _, err := admin.Readyz(ctx); return err }},
			{"lastRejected", func(ctx context.Context, admin *Admin) error { _, err := admin.LastRejected(ctx); return err }},
			{"a message of a case", func(ctx context.Context, admin *Admin) error {
				return admin.TestMessage(ctx, &adminapi.TestMessage{Source: "orders"}, func(adminapi.TestOutcome) {})
			}},
		} {
			t.Run(tc.name+", "+question.name, func(t *testing.T) {
				admin, lo, node := followed(t)
				admin.follow(first)
				node.Name(first.TestDigest.Short())
				node.Move(portA)
				leave := sync.OnceFunc(func() { tc.leave(t, admin.ws, node) })
				admin.o.Dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
					conn, err := lo.Dial(ctx, network, addr)
					leave()
					return conn, err
				}
				if err := question.ask(t.Context(), admin); !errors.Is(err, errMoved) {
					t.Errorf("the question ended with %v, want %v", err, errMoved)
				}
				if calls := lo.Calls(); len(calls) != 0 {
					t.Errorf("the calls were %+v, want none", calls)
				}
				err := question.ask(t.Context(), admin)
				if calls := lo.Calls(); tc.now == 0 {
					if err == nil || len(calls) != 0 {
						t.Errorf("the next question ended with %v and the calls %+v, want an error and none", err, calls)
					}
				} else if err != nil || len(calls) != 1 || calls[0].Port != tc.now {
					t.Errorf("the next question ended with %v and the calls %+v, want one at port %d", err, calls, tc.now)
				}
			})
		}
	}
}

// TestAdminKeepsWhatTheChildServes: the child is found after any number of test
// renders that it refused, of which the Admin keeps only the newest.
func TestAdminKeepsWhatTheChildServes(t *testing.T) {
	const port = 9901
	admin, _, node := followed(t)
	first := given("first", port)
	admin.follow(first)
	node.Move(port)
	node.Name(first.TestDigest.Short())
	for i := range 3 * maxRenders {
		if got, err := admin.Served(t.Context()); got != first || err != nil {
			t.Fatalf("after %d refused test renders the child serves %+v, %v", i, got, err)
		}
		admin.follow(given("refused "+strconv.Itoa(i), port+1+i))
	}
	if len(admin.renders) != maxRenders {
		t.Errorf("the Admin keeps %d test renders, want %d", len(admin.renders), maxRenders)
	}
	last := admin.renders[maxRenders-1]
	node.Move(last.Admin.TestPort)
	node.Name(last.TestDigest.Short())
	if got, err := admin.Served(t.Context()); got != last || err != nil {
		t.Errorf("the child serves %+v, %v; want the newest test render", got, err)
	}
}

// TestAdminLastRejected: the rejected load comes from where the child is, for
// the operator token, which the process that took the port before never gets.
func TestAdminLastRejected(t *testing.T) {
	const portA, portB = 9901, 9902
	admin, lo, node := followed(t)
	a, b := given("a", portA), given("b", portB)
	admin.follow(a)
	node.Move(portA)
	node.Name(a.TestDigest.Short())
	if got, err := admin.Served(t.Context()); got != a || err != nil {
		t.Fatalf("Served = %+v, %v", got, err)
	}
	admin.follow(b)
	node.Move(portB)
	node.Name(b.TestDigest.Short())
	node.Reject(&adminapi.Rejection{Code: "RZ-CFG-040", Message: "not served", At: "t1"})
	lo.Listen(portA, answering(http.StatusOK, `{"status":"ready","revision":"`+a.TestDigest.Short()+`"}`))
	lo.Calls()
	if got, err := admin.Served(t.Context()); got != b || err != nil {
		t.Errorf("Served after the move = %+v, %v", got, err)
	}
	rej, err := admin.LastRejected(t.Context())
	if err != nil || rej == nil || rej.Code != "RZ-CFG-040" {
		t.Errorf("LastRejected = %+v, %v", rej, err)
	}
	want := []launchtest.Call{{Port: portB, Path: adminclient.PathReadyz}, {Port: portB, Path: adminclient.PathSnapshots, Token: true}}
	if calls := lo.Calls(); !slices.Equal(calls, want) {
		t.Errorf("the calls were %+v, want %+v", calls, want)
	}
	node.Reject(nil)
	if rej, err := admin.LastRejected(t.Context()); rej != nil || err != nil {
		t.Errorf("LastRejected without one = %+v, %v", rej, err)
	}
}

// TestAdminTestMessage: a message of a case goes where the child is, for the
// operator token, and what the child says of it is told. Nobody else gets it.
func TestAdminTestMessage(t *testing.T) {
	const portA, portB = 9901, 9902
	admin, lo, node := followed(t)
	admin.follow(given("a", portA))
	m := &adminapi.TestMessage{Source: "orders", Topic: "orders.created", Value: []byte{0xff}}
	var told []adminapi.TestOutcome
	tell := func(o adminapi.TestOutcome) { told = append(told, o) }
	if err := admin.TestMessage(t.Context(), m, tell); !errors.Is(err, errNotListening) || len(told) != 0 {
		t.Errorf("before the child listens TestMessage = %v and tells %+v, want %v", err, told, errNotListening)
	}
	node.Move(portA)
	node.Move(portB)
	lo.Listen(portA, answering(http.StatusOK, `{"attempts":7,"result":"done"}`))
	if err := admin.TestMessage(t.Context(), m, tell); err != nil {
		t.Errorf("TestMessage = %v", err)
	}
	if want := []adminapi.TestOutcome{{Attempts: 1, Status: http.StatusOK, Result: adminapi.TestDone}}; !slices.Equal(told, want) {
		t.Errorf("the child says %+v, want %+v", told, want)
	}
	if got := node.Messages(); len(got) != 1 || got[0].Source != m.Source || got[0].Topic != m.Topic || string(got[0].Value) != string(m.Value) {
		t.Errorf("the child got the messages %+v, want %+v", got, *m)
	}
	if calls, want := lo.Calls(), []launchtest.Call{{Port: portB, Path: adminclient.PathTestMessages, Token: true}}; !slices.Equal(calls, want) {
		t.Errorf("the calls were %+v, want %+v", calls, want)
	}
}

// TestSupervisorSwap: a test render that was swapped in is on disk, its admin
// port is where the child is asked, and it holds its content no more; one whose
// swap failed changes neither.
func TestSupervisorSwap(t *testing.T) {
	ws := newTestWorkspace(t)
	dir := t.TempDir()
	src := writeTestFile(t, dir, "bundle.yaml", strings.Replace(testBundle, "  stateStore:\n", "  admin: {port: 9911}\n  stateStore:\n", 1))
	r := NewRenderer(testPipeline(t), ws, Request{Source: src})
	sup := NewSupervisor(ws, "ruralzd", Options{}, nil, nil)
	first := mustRender(t, r)
	if err := sup.Swap(r, first); err != nil {
		t.Fatal(err)
	}
	if digestOf(t, ws.Config()) != first.TestDigest || sup.Admin.URL() != "http://127.0.0.1:9911" {
		t.Errorf("the swapped test render is not on disk, or the admin API is at %s", sup.Admin.URL())
	}
	if first.Bundle != nil || first.Diagnostics != nil || first.bytes != nil || first.secrets != nil || first.pinned != nil {
		t.Error("the swapped test render holds its content")
	}
	writeTestFile(t, dir, "bundle.yaml", testBundle)
	second := mustRender(t, r)
	if second.adminURL() != "http://127.0.0.1:9901" {
		t.Errorf("without admin the admin port is at %s, want the default", second.adminURL())
	}
	second.secrets = []secretCopy{{src: dir, dst: "nowhere"}}
	if err := sup.Swap(r, second); err == nil {
		t.Fatal("a test render whose secret is a directory was swapped in")
	}
	if len(sup.Admin.renders) != 1 || digestOf(t, ws.Config()) != first.TestDigest {
		t.Error("the test render whose swap failed counts as given to the child")
	}
}

// TestSupervisorRefresh: a test render that the child has already, here of a
// Bundle with another listener port, becomes the newest one without a new
// file; one whose secret files cannot be copied does not.
func TestSupervisorRefresh(t *testing.T) {
	ws := newTestWorkspace(t)
	dir := t.TempDir()
	lo := launchtest.NewLoopback(t)
	src := writeTestFile(t, dir, "bundle.yaml", testBundle)
	r := NewRenderer(testPipeline(t), ws, Request{Source: src, EphemeralPorts: true})
	sup := NewSupervisor(ws, "ruralzd", Options{Dial: lo.Dial}, nil, nil)
	first := mustRender(t, r)
	if err := sup.Swap(r, first); err != nil {
		t.Fatal(err)
	}
	node := launchtest.NewNode(t, lo, ws.DataDir())
	node.Move(first.Admin.TestPort)
	node.Name(first.TestDigest.Short())
	old := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(ws.Config(), old, old); err != nil {
		t.Fatal(err)
	}

	writeTestFile(t, dir, "bundle.yaml", strings.Replace(testBundle, "port: 8080", "port: 8081", 1))
	second := mustRender(t, r)
	if second.TestDigest != first.TestDigest || second.Revision == first.Revision {
		t.Fatalf("another listener port gives test digest %s and Revision %s", second.TestDigest, second.Revision)
	}
	if err := sup.Refresh(r, second); err != nil {
		t.Fatal(err)
	}
	if got, err := sup.Admin.Served(t.Context()); got != second || err != nil {
		t.Errorf("after the refresh the child serves %+v, %v; want the newest test render", got, err)
	}
	if fi, err := os.Stat(ws.Config()); err != nil || !fi.ModTime().Equal(old) {
		t.Errorf("the refresh wrote the test render again: %v, %v", fi, err)
	}
	if second.Bundle != nil || second.bytes != nil {
		t.Error("the refreshed test render holds its content")
	}

	third := mustRender(t, r)
	third.secrets = []secretCopy{{src: dir, dst: "nowhere"}}
	if err := sup.Refresh(r, third); err == nil {
		t.Fatal("a test render whose secret is a directory was refreshed")
	}
	if got, err := sup.Admin.Served(t.Context()); got != second || err != nil {
		t.Errorf("after the failed refresh the child serves %+v, %v", got, err)
	}
}
