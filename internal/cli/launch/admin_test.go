// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package launch

import (
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/cli/adminclient"
	"github.com/ravindu-rev/ruralz/internal/cli/launch/launchtest"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
)

// given returns a test render of content whose admin port is port.
func given(content string, port int) *Render {
	return &Render{TestDigest: revision.Sum([]byte(content)), Admin: Port{Name: "admin", Port: port, TestPort: port}}
}

// followed returns the Admin of a child on a loopback of the test's own.
func followed(t *testing.T) (*Admin, *launchtest.Loopback, *launchtest.Node) {
	t.Helper()
	lo := launchtest.NewLoopback(t)
	return &Admin{ws: newTestWorkspace(t), o: Options{Dial: lo.Dial}}, lo, launchtest.NewNode(lo)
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
// of its test renders took it, asks nowhere else while the child is where it
// was, and takes no other process for the child.
func TestAdminFollowsTheChild(t *testing.T) {
	// The first test render, and three later ones: a and c share an admin port.
	const portA, portB, portD = 9901, 9902, 9903
	a, b, c, d := given("a", portA), given("b", portB), given("c", portA), given("d", portD)
	back := given("a", portA)
	// step is what happens, and then what one question to the child finds.
	type step struct {
		// give is given to the child, which then listens on port, 0 for where
		// it was, and names name, nil for what it named; quit has it listen
		// nowhere.
		give *Render
		port int
		name *Render
		// want is the test render that the child is found to serve, on port at,
		// and asked the ports that were asked and answered.
		want  *Render
		at    int
		asked []int
	}
	start := step{give: a, port: portA, name: a, want: a, at: portA, asked: []int{portA}}
	for _, tc := range []struct {
		name string
		// other is what listens on otherPort as soon as the child does not.
		otherPort int
		other     http.Handler
		steps     []step
	}{
		{name: "one test render", steps: []step{start, {want: a, at: portA, asked: []int{portA}}}},
		{name: "the port stays", steps: []step{start, {give: c, name: c, want: c, at: portA, asked: []int{portA}}}},
		{name: "the port moves", steps: []step{
			start,
			{give: b, want: a, at: portA, asked: []int{portA}},
			{port: portB, name: b, want: b, at: portB, asked: []int{portB}},
			{want: b, at: portB, asked: []int{portB}},
		}},
		{name: "the port moves before the Revision is named", steps: []step{
			start,
			{give: b, port: portB, want: a, at: portB, asked: []int{portB}},
			{name: b, want: b, at: portB, asked: []int{portB}},
		}},
		{name: "a second one before the first is active", steps: []step{
			start,
			{give: b, want: a, at: portA, asked: []int{portA}},
			{give: d, port: portB, name: b, want: b, at: portB, asked: []int{portB}},
			{port: portD, name: d, want: d, at: portD, asked: []int{portD}},
		}},
		{name: "a second one instead of the first", steps: []step{
			start,
			{give: b, want: a, at: portA, asked: []int{portA}},
			{give: d, port: portD, name: d, want: d, at: portD, asked: []int{portD}},
		}},
		{name: "back", steps: []step{
			start,
			{give: b, port: portB, name: b, want: b, at: portB, asked: []int{portB}},
			{give: back, want: b, at: portB, asked: []int{portB}},
			{port: portA, name: back, want: back, at: portA, asked: []int{portA}},
		}},
		{name: "back before the child moved", steps: []step{
			start, {give: b, want: a, at: portA, asked: []int{portA}}, {give: back, want: back, at: portA, asked: []int{portA}},
		}},
		{name: "refused, another process has the port", otherPort: portB, other: answering(http.StatusOK, `{"status":"ready"}`), steps: []step{
			start, {give: b, want: a, at: portA, asked: []int{portA}},
		}},
		{name: "another process takes the port that the child left", otherPort: portA, other: answering(http.StatusOK, `{"status":"ready","revision":"rev-0123456789ab"}`), steps: []step{
			start,
			{give: b, port: portB, name: b, want: b, at: portB, asked: []int{portA, portB}},
			{want: b, at: portB, asked: []int{portB}},
		}},
		{name: "another process that is not ready", otherPort: portA, other: answering(http.StatusServiceUnavailable, `{"status":"not_ready"}`), steps: []step{
			start, {give: b, port: portB, name: b, want: b, at: portB, asked: []int{portA, portB}},
		}},
		{name: "another process without an admin API", otherPort: portA, other: answering(http.StatusNotFound, "no such page"), steps: []step{
			start, {give: b, port: portB, name: b, want: b, at: portB, asked: []int{portA, portB}},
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
				var asked []int
				for _, call := range lo.Calls() {
					asked = append(asked, call.Port)
					if call.Token || call.Path != adminclient.PathReadyz {
						t.Errorf("step %d: %+v, want /readyz without a token", i+1, call)
					}
				}
				if !slices.Equal(asked, s.asked) {
					t.Errorf("step %d: the ports %v answered, want %v", i+1, asked, s.asked)
				}
			}
		})
	}
}

// TestAdminWithoutTheChild: while no answer names a test render, Readyz gives
// what came from where the child answered last, or will answer first, and the
// address stays.
func TestAdminWithoutTheChild(t *testing.T) {
	const portA, portB = 9901, 9902
	at := "http://127.0.0.1:" + strconv.Itoa(portA)
	for _, tc := range []struct {
		name string
		// there listens on the first port, nil for nothing, and other on the
		// second.
		there, other http.Handler
		// ready and reason are the answer, refused that there is none.
		ready   bool
		reason  string
		refused bool
	}{
		{name: "nothing listens", refused: true},
		{name: "another process on the next port", other: answering(http.StatusOK, `{"status":"ready","revision":"rev-0123456789ab"}`), refused: true},
		{name: "not ready yet", there: answering(http.StatusServiceUnavailable, `{"status":"not_ready","reasons":[{"reason":"no_revision"}]}`), reason: adminapi.ReasonNoRevision},
		{name: "a Drain", there: answering(http.StatusServiceUnavailable, `{"status":"not_ready","reasons":[{"reason":"draining"}]}`), other: answering(http.StatusOK, `{"status":"ready"}`), reason: adminapi.ReasonDraining},
		{name: "an unknown Revision", there: answering(http.StatusOK, `{"status":"ready","revision":"rev-0123456789ab"}`), ready: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			admin, lo, _ := followed(t)
			admin.follow(given("a", portA))
			admin.follow(given("b", portB))
			lo.Listen(portA, tc.there)
			lo.Listen(portB, tc.other)
			rend, err := admin.Served(t.Context())
			if rend != nil || (err != nil) != tc.refused {
				t.Errorf("Served = %+v, %v", rend, err)
			}
			ans, err := admin.Readyz(t.Context())
			if tc.refused {
				if err == nil || !strings.Contains(err.Error(), at) || !strings.Contains(err.Error(), syscall.ECONNREFUSED.Error()) {
					t.Errorf("Readyz = %+v, %v; want that %s refused the connection", ans, err, at)
				}
			} else if err != nil || ans.Ready != tc.ready || tc.reason != "" && Reasons(ans) != tc.reason {
				t.Errorf("Readyz = %+v, %v; want ready %v, reason %q", ans, err, tc.ready, tc.reason)
			}
			if admin.URL() != at {
				t.Errorf("the admin API is at %s, want %s", admin.URL(), at)
			}
		})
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
// the operator token.
func TestAdminLastRejected(t *testing.T) {
	const portA, portB = 9901, 9902
	admin, lo, node := followed(t)
	a, b := given("a", portA), given("b", portB)
	admin.follow(a)
	admin.follow(b)
	node.Move(portB)
	node.Name(b.TestDigest.Short())
	node.Reject(&adminapi.Rejection{Code: "RZ-CFG-040", Message: "not served", At: "t1"})
	if got, err := admin.Served(t.Context()); got != b || err != nil {
		t.Fatalf("Served = %+v, %v", got, err)
	}
	lo.Calls()
	rej, err := admin.LastRejected(t.Context())
	if err != nil || rej == nil || rej.Code != "RZ-CFG-040" {
		t.Errorf("LastRejected = %+v, %v", rej, err)
	}
	if calls := lo.Calls(); len(calls) != 1 || calls[0] != (launchtest.Call{Port: portB, Path: adminclient.PathSnapshots, Token: true}) {
		t.Errorf("calls %+v, want /debug/snapshots with the token at port %d", calls, portB)
	}
	node.Reject(nil)
	if rej, err := admin.LastRejected(t.Context()); rej != nil || err != nil {
		t.Errorf("LastRejected without one = %+v, %v", rej, err)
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
	node := launchtest.NewNode(lo)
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
