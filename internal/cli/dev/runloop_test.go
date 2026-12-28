// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dev

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/cli/adminclient"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/launch"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
)

// Tests for what ruralz dev run says of a change that it swapped in, over a
// scripted admin API in place of ruralzd's. The cases with the real ruralzd are
// integration-tagged (run_integration_test.go).

// nodeAnswers is the admin API of a ruralzd, as far as dev run reads it.
type nodeAnswers struct {
	mu sync.Mutex
	// revision is the active one, which /readyz names.
	revision string
	// rejected is lastRejected of /debug/snapshots, and down makes that
	// endpoint fail.
	rejected *adminapi.Rejection
	down     bool
}

func (n *nodeAnswers) set(fn func(*nodeAnswers)) {
	n.mu.Lock()
	fn(n)
	n.mu.Unlock()
}

func (n *nodeAnswers) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n.mu.Lock()
	defer n.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == adminclient.PathReadyz:
		_ = json.NewEncoder(w).Encode(adminapi.Readyz{Status: "ready", Revision: n.revision})
	case r.URL.Path == adminclient.PathSnapshots && !n.down:
		_ = json.NewEncoder(w).Encode(adminapi.Snapshots{Snapshots: []adminapi.SnapshotInfo{}, LastRejected: n.rejected})
	default:
		w.WriteHeader(http.StatusInternalServerError)
	}
}

// loop is a runner whose ruralzd, a nodeAnswers, serves the render of
// helloBundle.
type loop struct {
	*runner
	t      *testing.T
	clk    *clocktest.Fake
	node   *nodeAnswers
	stdout *syncBuffer
	read   int
}

func newLoop(t *testing.T, asJSON bool) *loop {
	t.Helper()
	tmp := t.TempDir()
	// os.TempDir reads TMPDIR on Unix and TMP, then TEMP, on Windows.
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TMP", tmp)
	t.Setenv("TEMP", tmp)
	clk := clocktest.New(epoch())
	lo := testOptions(clk).launchOptions()
	p, err := newPipeline(clk, nil)
	if err != nil {
		t.Fatal(err)
	}
	ws, err := launch.NewWorkspace(workspacePrefix, nil)
	if err != nil {
		t.Fatal(err)
	}
	src := writeFile(t, t.TempDir(), "bundle.yaml", helloBundle)
	l := &loop{t: t, clk: clk, node: &nodeAnswers{}, stdout: &syncBuffer{}}
	stderr := &syncBuffer{}
	l.runner = &runner{
		sio: command.NewIO(l.stdout, stderr, nil, epoch, "linux"), clock: clk, lo: lo, ws: ws, src: src,
		json: asJSON, readyTimeout: launch.DefaultReadyTimeout,
		out: command.NewLineWriter(l.stdout), errw: command.NewLineWriter(stderr),
		sup:      launch.NewSupervisor(ws, "ruralzd", lo, nil, nil),
		renderer: launch.NewRenderer(p, ws, launch.Request{Source: src, EphemeralPorts: true}),
	}
	srv := httptest.NewServer(l.node)
	t.Cleanup(srv.Close)
	if l.sup.Admin, err = launch.NewAdmin(l.sio, srv.URL, ws, lo); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.sup.Close)
	rend, err := l.render(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := l.renderer.Swap(rend); err != nil {
		t.Fatal(err)
	}
	l.active, l.swapped = rend, rend
	l.node.set(func(n *nodeAnswers) { n.revision = rend.TestDigest.Short() })
	return l
}

// change writes content to the source and returns the activation of its swap,
// nil when nothing was swapped.
func (l *loop) change(content string) *activation {
	l.t.Helper()
	if err := os.WriteFile(l.src, []byte(content), 0o600); err != nil {
		l.t.Fatal(err)
	}
	act, err := l.rerender(l.t.Context())
	if err != nil {
		l.t.Fatal(err)
	}
	return act
}

// poll moves the clock by after, asks once what became of act and returns what
// the command printed and whether the watch of act ended.
func (l *loop) poll(act *activation, after time.Duration) (string, bool) {
	l.t.Helper()
	l.clk.Advance(after)
	done, err := l.checkActivation(l.t.Context(), act)
	if err != nil {
		l.t.Fatal(err)
	}
	return l.printed(), done
}

// printed returns what the command printed since the last call.
func (l *loop) printed() string {
	all := l.stdout.String()
	out := all[l.read:]
	l.read = len(all)
	return out
}

// replaced reports whether the test render on disk was replaced since the last
// call: it gives the file an old time, which a new file does not have.
func (l *loop) replaced() bool {
	l.t.Helper()
	old := epoch().Add(-time.Hour)
	fi, err := os.Stat(l.ws.Config())
	if err != nil {
		l.t.Fatal(err)
	}
	if err := os.Chtimes(l.ws.Config(), old, old); err != nil {
		l.t.Fatal(err)
	}
	return !fi.ModTime().Equal(old)
}

// otherBundle is helloBundle with another Upstream address.
func otherBundle(port string) string {
	return strings.Replace(helloBundle, `"127.0.0.1:9000"`, `"127.0.0.1:`+port+`"`, 1)
}

// Whose load a scripted rejection is about.
const (
	ofTheSwap  = "the swap"
	ofAnother  = "another Revision"
	ofNoDigest = "a load without a digest"
)

// refusal is a rejection of whose load at at, tried again when retry is set.
func refusal(whose, at, code, message string, retry bool) *scriptedRejection {
	r := &scriptedRejection{whose: whose, Rejection: adminapi.Rejection{Code: code, Message: message, At: at}}
	if retry {
		later := at + "+1s"
		r.RetryAt = &later
	}
	return r
}

type scriptedRejection struct {
	adminapi.Rejection
	whose string
}

// TestCheckActivation checks what the command says of a swap, poll by poll: at
// once of a load that ruralzd refused and does not try again, only once the
// ready timeout has passed of one that it tries again, and nothing of a
// rejection that is not the swap's.
func TestCheckActivation(t *testing.T) {
	type step struct {
		// after is how far the clock moves before the poll.
		after time.Duration
		// rejected is what lastRejected becomes before the poll, nil for what it
		// was; down makes the endpoint fail at this poll; active says that
		// /readyz names the swap from now on.
		rejected     *scriptedRejection
		down, active bool
		// want is what is printed, <active> standing for the Revision served
		// before the swap and <swap> for that of the swap.
		want string
		// done says that the watch ends.
		done bool
	}
	const (
		tick     = launch.ReadyInterval
		timeout  = launch.DefaultReadyTimeout
		rejected = "rejected, still serving <active>"
	)
	unserved := refusal(ofTheSwap, "t2", "RZ-CFG-040", `field "topic" is not served by this release (Planned (M4))`, false)
	const unservedText = `: RZ-CFG-040 field "topic" is not served by this release (Planned (M4))`
	for _, tc := range []struct {
		name string
		// before is lastRejected at the swap, and hidden says that ruralzd did
		// not answer then.
		before *scriptedRejection
		hidden bool
		steps  []step
	}{
		{name: "activated", steps: []step{
			{after: tick},
			{after: tick, active: true, want: "active <swap>\n", done: true},
		}},
		{name: "refused for good", steps: []step{
			{after: tick},
			{after: tick, rejected: unserved, want: rejected + unservedText + "\n"},
			{after: tick},
			{after: timeout, done: true},
		}},
		{name: "refused for good after another rejection", before: refusal(ofAnother, "t1", "RZ-CFG-040", "older", false), steps: []step{
			{after: tick},
			{after: tick, rejected: unserved, want: rejected + unservedText + "\n"},
		}},
		{name: "refused before it had a digest", steps: []step{
			{after: tick, rejected: refusal(ofNoDigest, "t2", "RZ-CFG-063", "the file is gone", false), want: rejected + ": RZ-CFG-063 the file is gone\n"},
			{after: timeout, done: true},
		}},
		{name: "an older load refused, then the swap active", steps: []step{
			{after: tick, rejected: refusal(ofNoDigest, "t2", "RZ-CFG-063", "the file is gone", false), want: rejected + ": RZ-CFG-063 the file is gone\n"},
			{after: tick, active: true, want: "active <swap>\n", done: true},
		}},
		{name: "refused twice", steps: []step{
			{after: tick, rejected: refusal(ofNoDigest, "t2", "RZ-CFG-063", "the file is gone", false), want: rejected + ": RZ-CFG-063 the file is gone\n"},
			{after: tick, rejected: refusal(ofTheSwap, "t3", "RZ-CFG-040", "not served", false), want: rejected + ": RZ-CFG-040 not served\n"},
		}},
		{name: "tried again until the timeout", steps: []step{
			{after: tick, rejected: refusal(ofTheSwap, "t2", "RZ-CFG-026", "the file is missing", true)},
			{after: tick, rejected: refusal(ofTheSwap, "t3", "RZ-CFG-026", "the file is still missing", true)},
			{after: timeout, want: rejected + ": RZ-CFG-026 the file is still missing\n", done: true},
		}},
		{name: "tried again, then active", steps: []step{
			{after: tick, rejected: refusal(ofTheSwap, "t2", "RZ-CFG-026", "the file is missing", true)},
			{after: tick, active: true, want: "active <swap>\n", done: true},
		}},
		{name: "tried again, then refused for good", steps: []step{
			{after: tick, rejected: refusal(ofTheSwap, "t2", "RZ-CFG-026", "the file is missing", true)},
			{after: tick, rejected: refusal(ofTheSwap, "t3", "RZ-CFG-040", "not served", false), want: rejected + ": RZ-CFG-040 not served\n"},
		}},
		{name: "another Revision refused", steps: []step{
			{after: tick, rejected: refusal(ofAnother, "t2", "RZ-CFG-040", "not served", false)},
			{after: timeout, want: rejected + "\n", done: true},
		}},
		{name: "a rejection from before the swap", before: refusal(ofNoDigest, "t1", "RZ-CFG-001", "older", false), steps: []step{
			{after: tick},
			{after: timeout, want: rejected + "\n", done: true},
		}},
		{name: "no answer at the polls", steps: []step{
			{after: tick, rejected: unserved, down: true},
			{after: tick, want: rejected + unservedText + "\n"},
		}},
		{name: "no answer at the swap", hidden: true, before: refusal(ofNoDigest, "t1", "RZ-CFG-001", "older", false), steps: []step{
			{after: tick},
			{after: tick, rejected: unserved, want: rejected + unservedText + "\n"},
		}},
		{name: "text that a terminal must not see", steps: []step{
			{after: tick, rejected: refusal(ofTheSwap, "t2", "RZ-CFG-019", "line one\nline two\x1b[31m", false), want: rejected + ": RZ-CFG-019 line one\uFFFDline two\uFFFD[31m\n"},
		}},
		{name: "a rejection without a message", steps: []step{
			{after: tick, rejected: refusal(ofTheSwap, "t2", "RZ-CFG-045", "", false), want: rejected + ": RZ-CFG-045\n"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLoop(t, false)
			var own string
			// tell makes s lastRejected; own is known once the swap is made.
			tell := func(s *scriptedRejection) {
				if s == nil {
					return
				}
				rej := s.Rejection
				switch s.whose {
				case ofTheSwap:
					rej.Digest = &own
				case ofAnother:
					other := l.active.TestDigest.String()
					rej.Digest = &other
				}
				l.node.set(func(n *nodeAnswers) { n.rejected = &rej })
			}
			tell(tc.before)
			l.node.set(func(n *nodeAnswers) { n.down = tc.hidden })
			before := l.active.Revision.Short()
			act := l.change(otherBundle("9001"))
			if act == nil {
				t.Fatal("the change was not swapped in")
			}
			own = act.rend.TestDigest.String()
			names := strings.NewReplacer("<active>", before, "<swap>", act.rend.Revision.Short())
			for i, s := range tc.steps {
				tell(s.rejected)
				l.node.set(func(n *nodeAnswers) {
					n.down = s.down
					if s.active {
						n.revision = act.rend.TestDigest.Short()
					}
				})
				if out, done := l.poll(act, s.after); out != names.Replace(s.want) || done != s.done {
					t.Fatalf("poll %d printed %q, done %v; want %q, %v", i+1, out, done, names.Replace(s.want), s.done)
				}
			}
		})
	}
}

// TestRejectedEvent checks the rejected event of --output json: the test render
// that ruralzd still serves, then the code and the message as received, or
// neither while ruralzd has told no cause.
func TestRejectedEvent(t *testing.T) {
	l := newLoop(t, true)
	served, err := json.Marshal(l.event(eventRejected, l.active))
	if err != nil {
		t.Fatal(err)
	}
	act := l.change(otherBundle("9001"))
	if out, done := l.poll(act, launch.DefaultReadyTimeout); out != string(served)+"\n" || !done {
		t.Errorf("without a cause: %s\nwant %s", out, served)
	}
	act = l.change(otherBundle("9002"))
	digest := act.rend.TestDigest.String()
	l.node.set(func(n *nodeAnswers) {
		n.rejected = &adminapi.Rejection{Digest: &digest, Code: "RZ-CFG-019", Message: "line one\nline two", At: "t2"}
	})
	want := strings.TrimSuffix(string(served), "}") + `,"code":"RZ-CFG-019","message":"line one\nline two"}` + "\n"
	if out, done := l.poll(act, launch.ReadyInterval); out != want || done {
		t.Errorf("with a cause: %s\nwant %s", out, want)
	}
}

// TestChangeAfterARefusal: once ruralzd has refused a change, one that returns
// to the Bundle it serves is swapped in and reported active, so ruralzd does not
// keep the refused one as its source.
func TestChangeAfterARefusal(t *testing.T) {
	l := newLoop(t, false)
	served := l.active.Revision.Short()
	act := l.change(otherBundle("9001"))
	l.node.set(func(n *nodeAnswers) {
		n.rejected = &adminapi.Rejection{Code: "RZ-CFG-040", Message: "not served", At: "t2"}
	})
	if out, _ := l.poll(act, launch.ReadyInterval); out != "rejected, still serving "+served+": RZ-CFG-040 not served\n" {
		t.Fatalf("the refused change printed %q", out)
	}
	l.replaced()
	act = l.change(helloBundle)
	if act == nil || !l.replaced() {
		t.Fatal("the change back was not swapped in")
	}
	if out, done := l.poll(act, launch.ReadyInterval); out != "active "+served+"\n" || !done {
		t.Errorf("the change back printed %q, done %v", out, done)
	}
}

// TestSameTestRenderAgain: sources that render the same test render are swapped
// in again while ruralzd does not serve it, with a wait of their own, and only
// refresh the secret files while it does.
func TestSameTestRenderAgain(t *testing.T) {
	l := newLoop(t, false)
	l.replaced()
	if act := l.change(helloBundle + "# a comment\n"); act != nil || l.replaced() {
		t.Error("the active test render was swapped in again")
	}
	changed := otherBundle("9001")
	first := l.change(changed)
	if first == nil || !l.replaced() {
		t.Fatal("the change was not swapped in")
	}
	l.clk.Advance(launch.DefaultReadyTimeout - launch.ReadyInterval)
	again := l.change(changed + "# a comment\n")
	if again == nil || !l.replaced() {
		t.Fatal("the test render that ruralzd does not serve was not swapped in again")
	}
	if out, done := l.poll(again, launch.ReadyInterval); out != "" || done {
		t.Errorf("the second swap printed %q, done %v; want a wait of its own", out, done)
	}
	l.node.set(func(n *nodeAnswers) { n.revision = again.rend.TestDigest.Short() })
	if out, done := l.poll(again, launch.ReadyInterval); out != "active "+again.rend.Revision.Short()+"\n" || !done {
		t.Errorf("the second swap printed %q, done %v", out, done)
	}
	if act := l.change(changed); act != nil || l.replaced() {
		t.Error("the test render was swapped in again once it was active")
	}
}
