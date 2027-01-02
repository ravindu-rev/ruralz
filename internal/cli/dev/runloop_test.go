// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dev

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/launch"
	"github.com/ravindu-rev/ruralz/internal/cli/launch/launchtest"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
)

// Tests for what ruralz dev run says of a change of its sources, over the
// admin API of a ruralzd that no test launches (launchtest.Node). The cases
// with the real ruralzd are integration-tagged (run_integration_test.go).

// sharedPipeline is the pipeline of every loop, as building one takes a while.
var sharedPipeline = sync.OnceValues(func() (*pipeline.Pipeline, error) {
	return newPipeline(clocktest.New(epoch()), nil)
})

// loop is a runner whose ruralzd is a launchtest.Node on a loopback of the
// test's own.
type loop struct {
	*runner
	t      *testing.T
	clk    *clocktest.Fake
	net    *launchtest.Loopback
	node   *launchtest.Node
	stdout *syncBuffer
	stderr *syncBuffer
	read   int
}

// newLoop returns the loop of a ruralz dev run of the source content that has
// printed its readiness block. The renderer rewrites the source as req says.
func newLoop(t *testing.T, content string, asJSON bool, req launch.Request) *loop {
	t.Helper()
	tmp := t.TempDir()
	// os.TempDir reads TMPDIR on Unix and TMP, then TEMP, on Windows.
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TMP", tmp)
	t.Setenv("TEMP", tmp)
	p, err := sharedPipeline()
	if err != nil {
		t.Fatal(err)
	}
	ws, err := launch.NewWorkspace(workspacePrefix, nil)
	if err != nil {
		t.Fatal(err)
	}
	l := &loop{t: t, clk: clocktest.New(epoch()), net: launchtest.NewLoopback(t), stdout: &syncBuffer{}, stderr: &syncBuffer{}}
	l.node = launchtest.NewNode(t, l.net, ws.DataDir())
	o := testOptions(l.clk)
	o.Launch.Dial = l.net.Dial
	lo := o.launchOptions()
	req.Source = writeFile(t, t.TempDir(), "bundle.yaml", content)
	l.runner = &runner{
		sio: command.NewIO(l.stdout, l.stderr, nil, epoch, "linux"), clock: l.clk, ws: ws, src: req.Source,
		json: asJSON, readyTimeout: launch.DefaultReadyTimeout,
		out: command.NewLineWriter(l.stdout), errw: command.NewLineWriter(l.stderr),
		sup:      launch.NewSupervisor(ws, "ruralzd", lo, nil, nil),
		renderer: launch.NewRenderer(p, ws, req),
	}
	rend, err := l.render(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := l.sup.Swap(l.renderer, rend); err != nil {
		t.Fatal(err)
	}
	l.serves(rend)
	l.active, l.swapped = rend, rend
	if err := l.printReady(rend); err != nil {
		t.Fatal(err)
	}
	l.printed()
	return l
}

// serves has ruralzd serve rend from now on, on its admin port.
func (l *loop) serves(rend *launch.Render) {
	l.node.Move(rend.Admin.TestPort)
	l.node.Name(rend.TestDigest.Short())
}

// change writes content to the source and returns the test render that was
// swapped in for it, nil when none was.
func (l *loop) change(content string) *launch.Render {
	l.t.Helper()
	if err := os.WriteFile(l.src, []byte(content), 0o600); err != nil {
		l.t.Fatal(err)
	}
	before := l.swapped
	if err := l.rerender(l.t.Context()); err != nil {
		l.t.Fatal(err)
	}
	if l.watch == nil || l.swapped == before {
		return nil
	}
	return l.swapped
}

// poll moves the clock by after, as serve asks ruralzd again once the time has
// come, and returns what the command printed since the last call.
func (l *loop) poll(after time.Duration) string {
	l.t.Helper()
	l.clk.Advance(after)
	if l.watch != nil {
		select {
		case <-l.watch.timer.C():
			if err := l.checkActivation(l.t.Context()); err != nil {
				l.t.Fatal(err)
			}
		default:
		}
	}
	return l.printed()
}

// expect polls after that time and fails unless the command printed want.
func (l *loop) expect(when string, after time.Duration, want string) {
	l.t.Helper()
	if got := l.poll(after); got != want {
		l.t.Fatalf("%s the command printed\n%s\nwant\n%s", when, got, want)
	}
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

// ephemeral is a request that rewrites every port.
func ephemeral() launch.Request { return launch.Request{EphemeralPorts: true} }

// otherBundle is helloBundle with another Upstream address.
func otherBundle(port string) string {
	return strings.Replace(helloBundle, `"127.0.0.1:9000"`, `"127.0.0.1:`+port+`"`, 1)
}

// adminBundle is helloBundle with admin.port port, or without admin for 0.
func adminBundle(port int) string {
	if port == 0 {
		return helloBundle
	}
	return strings.Replace(helloBundle, "  listeners:\n", "  admin: {port: "+strconv.Itoa(port)+"}\n  listeners:\n", 1)
}

// active is what the command prints of a test render that ruralzd has
// activated, whose addresses are those of the one before.
func active(rend *launch.Render) string { return "active " + rend.Revision.Short() + "\n" }

// moved is what the command prints of a test render that ruralzd has activated
// and that moved its admin port to port.
func (l *loop) moved(rend *launch.Render, port int) string {
	url := "http://127.0.0.1:" + strconv.Itoa(port)
	return active(rend) + "admin: " + url + "\nruralz dev tap --admin " + url + " --admin-token-file " + shellWord(l.ws.TokenFile()) + "\n"
}

// rejected is what the command prints of a swap that ruralzd does not serve,
// which has the cause cause, while ruralzd serves rend.
func rejected(rend *launch.Render, cause string) string {
	if cause != "" {
		cause = ": " + cause
	}
	return "rejected, still serving " + rend.Revision.Short() + cause + "\n"
}

// refuse has ruralzd reject rend at at, and try it again when retry is set.
func (l *loop) refuse(rend *launch.Render, at, code, message string, retry bool) {
	digest := rend.TestDigest.String()
	rej := &adminapi.Rejection{Digest: &digest, Code: code, Message: message, At: at}
	if retry {
		later := at + "+1s"
		rej.RetryAt = &later
	}
	l.node.Reject(rej)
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
// rejection that is not the swap's. It watches the swap until ruralzd serves
// it, also after the ready timeout.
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
	}
	const (
		tick     = launch.ReadyInterval
		timeout  = launch.DefaultReadyTimeout
		rejected = "rejected, still serving <active>"
	)
	unserved := refusal(ofTheSwap, "t2", "RZ-CFG-040", `field "example" is not served by this release (Planned (M5))`, false)
	const unservedText = `: RZ-CFG-040 field "example" is not served by this release (Planned (M5))`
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
			{after: tick, active: true, want: "active <swap>\n"},
		}},
		{name: "refused for good", steps: []step{
			{after: tick},
			{after: tick, rejected: unserved, want: rejected + unservedText + "\n"},
			{after: tick},
			{after: timeout},
			{after: timeout},
		}},
		{name: "refused for good after another rejection", before: refusal(ofAnother, "t1", "RZ-CFG-040", "older", false), steps: []step{
			{after: tick},
			{after: tick, rejected: unserved, want: rejected + unservedText + "\n"},
		}},
		{name: "refused before it had a digest", steps: []step{
			{after: tick, rejected: refusal(ofNoDigest, "t2", "RZ-CFG-063", "the file is gone", false), want: rejected + ": RZ-CFG-063 the file is gone\n"},
			{after: timeout},
		}},
		{name: "an older load refused, then the swap active", steps: []step{
			{after: tick, rejected: refusal(ofNoDigest, "t2", "RZ-CFG-063", "the file is gone", false), want: rejected + ": RZ-CFG-063 the file is gone\n"},
			{after: tick, active: true, want: "active <swap>\n"},
		}},
		{name: "refused twice", steps: []step{
			{after: tick, rejected: refusal(ofNoDigest, "t2", "RZ-CFG-063", "the file is gone", false), want: rejected + ": RZ-CFG-063 the file is gone\n"},
			{after: tick, rejected: refusal(ofTheSwap, "t3", "RZ-CFG-040", "not served", false), want: rejected + ": RZ-CFG-040 not served\n"},
		}},
		{name: "tried again until the timeout and after it", steps: []step{
			{after: tick, rejected: refusal(ofTheSwap, "t2", "RZ-CFG-026", "the file is missing", true)},
			{after: tick, rejected: refusal(ofTheSwap, "t3", "RZ-CFG-026", "the file is still missing", true)},
			{after: timeout, want: rejected + ": RZ-CFG-026 the file is still missing\n"},
			{after: tick, rejected: refusal(ofTheSwap, "t4", "RZ-CFG-026", "the file is still missing", true)},
			{after: timeout, rejected: refusal(ofTheSwap, "t5", "RZ-CFG-026", "the file is still missing", true)},
		}},
		{name: "no answer at the timeout, after a load that is tried again", steps: []step{
			{after: tick, rejected: refusal(ofTheSwap, "t2", "RZ-CFG-026", "the file is missing", true)},
			{after: timeout, down: true, want: rejected + ": RZ-CFG-026 the file is missing\n"},
			{after: tick},
		}},
		{name: "tried again, then active", steps: []step{
			{after: tick, rejected: refusal(ofTheSwap, "t2", "RZ-CFG-026", "the file is missing", true)},
			{after: tick, active: true, want: "active <swap>\n"},
		}},
		{name: "tried again, active after the timeout", steps: []step{
			{after: tick, rejected: refusal(ofTheSwap, "t2", "RZ-CFG-026", "the file is missing", true)},
			{after: timeout, want: rejected + ": RZ-CFG-026 the file is missing\n"},
			{after: timeout},
			{after: tick, active: true, want: "active <swap>\n"},
		}},
		{name: "tried again, then refused for good", steps: []step{
			{after: tick, rejected: refusal(ofTheSwap, "t2", "RZ-CFG-026", "the file is missing", true)},
			{after: tick, rejected: refusal(ofTheSwap, "t3", "RZ-CFG-040", "not served", false), want: rejected + ": RZ-CFG-040 not served\n"},
		}},
		{name: "tried again, refused for good after the timeout", steps: []step{
			{after: timeout, rejected: refusal(ofTheSwap, "t2", "RZ-CFG-026", "the file is missing", true), want: rejected + ": RZ-CFG-026 the file is missing\n"},
			{after: tick, rejected: refusal(ofTheSwap, "t3", "RZ-CFG-040", "not served", false), want: rejected + ": RZ-CFG-040 not served\n"},
			{after: tick},
		}},
		{name: "slower than the timeout", steps: []step{
			{after: timeout, want: rejected + "\n"},
			{after: timeout},
			{after: tick, active: true, want: "active <swap>\n"},
		}},
		{name: "refused only after the timeout", steps: []step{
			{after: timeout, want: rejected + "\n"},
			{after: tick, rejected: refusal(ofTheSwap, "t2", "RZ-CFG-026", "the file is missing", true), want: rejected + ": RZ-CFG-026 the file is missing\n"},
			{after: tick, rejected: refusal(ofTheSwap, "t3", "RZ-CFG-026", "the file is missing", true)},
		}},
		{name: "another Revision refused", steps: []step{
			{after: tick, rejected: refusal(ofAnother, "t2", "RZ-CFG-040", "not served", false)},
			{after: timeout, want: rejected + "\n"},
		}},
		{name: "a rejection from before the swap", before: refusal(ofNoDigest, "t1", "RZ-CFG-001", "older", false), steps: []step{
			{after: tick},
			{after: timeout, want: rejected + "\n"},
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
			l := newLoop(t, helloBundle, false, ephemeral())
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
				l.node.Reject(&rej)
			}
			tell(tc.before)
			l.node.Break(tc.hidden)
			before := l.active.Revision.Short()
			rend := l.change(otherBundle("9001"))
			if rend == nil {
				t.Fatal("the change was not swapped in")
			}
			own = rend.TestDigest.String()
			names := strings.NewReplacer("<active>", before, "<swap>", rend.Revision.Short())
			for i, s := range tc.steps {
				tell(s.rejected)
				l.node.Break(s.down)
				if s.active {
					l.serves(rend)
				}
				if out, watched := l.poll(s.after), l.watch != nil; out != names.Replace(s.want) || watched == s.active {
					t.Fatalf("poll %d printed %q, still watched %v; want %q, %v", i+1, out, watched, names.Replace(s.want), !s.active)
				}
			}
		})
	}
}

// TestFollowsTheAdminPort: without --ephemeral-ports a change of admin.port
// moves ruralzd's admin API, and the command finds it there: it reports the
// change, prints the new admin URL, and asks there from then on. The admin API
// stays where it was while ruralzd refuses a change.
func TestFollowsTheAdminPort(t *testing.T) {
	const (
		tick                 = launch.ReadyInterval
		timeout              = launch.DefaultReadyTimeout
		first, second, third = 9911, 9912, 9913
		busy                 = "admin port 9912: the address is already in use"
	)
	// other is the admin API of another ruralzd.
	other := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ready","revision":"rev-0123456789ab"}`))
	})
	for _, tc := range []struct {
		name string
		// port is admin.port at the start, 0 without admin.
		port int
		run  func(l *loop)
	}{
		{"edited", first, func(l *loop) {
			rend := l.change(adminBundle(second))
			l.expect("before ruralzd serves the change", tick, "")
			l.serves(rend)
			l.expect("once ruralzd serves the change", tick, l.moved(rend, second))
			next := l.change(otherBundle("9001"))
			l.refuse(next, "t2", "RZ-CFG-040", "not served", false)
			l.expect("after a refusal told at the new port", tick, rejected(rend, "RZ-CFG-040 not served"))
		}},
		{"added", 0, func(l *loop) {
			rend := l.change(adminBundle(second))
			l.serves(rend)
			l.expect("once ruralzd serves the change", tick, l.moved(rend, second))
		}},
		{"removed", first, func(l *loop) {
			rend := l.change(adminBundle(0))
			l.serves(rend)
			l.expect("once ruralzd serves the change", tick, l.moved(rend, launch.DefaultAdminPort))
		}},
		{"kept", first, func(l *loop) {
			rend := l.change(strings.Replace(adminBundle(first), "9000", "9001", 1))
			l.serves(rend)
			l.expect("once ruralzd serves the change", tick, active(rend))
		}},
		{"edited twice, ruralzd serves only the second", first, func(l *loop) {
			l.change(adminBundle(second))
			rend := l.change(adminBundle(third))
			l.expect("before ruralzd serves a change", tick, "")
			l.serves(rend)
			l.expect("once ruralzd serves the second change", tick, l.moved(rend, third))
		}},
		{"edited twice, ruralzd serves one after the other", first, func(l *loop) {
			one := l.change(adminBundle(second))
			two := l.change(adminBundle(third))
			l.serves(one)
			l.expect("while ruralzd serves the first change", tick, l.moved(one, second))
			l.serves(two)
			l.expect("once ruralzd serves the second change", tick, l.moved(two, third))
		}},
		{"edited twice, ruralzd serves the first and refuses the second", first, func(l *loop) {
			one := l.change(adminBundle(second))
			two := l.change(adminBundle(third))
			l.serves(one)
			l.refuse(two, "t2", "RZ-CFG-040", "not served", false)
			l.expect("while ruralzd serves the first change", tick, l.moved(one, second)+rejected(one, "RZ-CFG-040 not served"))
		}},
		{"edited again before the command saw the first change active", first, func(l *loop) {
			one := l.change(adminBundle(second))
			l.serves(one)
			two := l.change(adminBundle(third))
			if out := l.printed(); out != l.moved(one, second) {
				l.t.Fatalf("at the second change the command printed\n%s\nwant\n%s", out, l.moved(one, second))
			}
			// The command knows that no older rejection stands before this one,
			// since it asked at the port of the first change.
			l.refuse(two, "t2", "RZ-CFG-040", "not served", false)
			l.expect("after the refusal", tick, rejected(one, "RZ-CFG-040 not served"))
		}},
		{"refused, as another process has the port", first, func(l *loop) {
			before := l.active
			l.net.Listen(second, other)
			rend := l.change(adminBundle(second))
			l.refuse(rend, "t2", "RZ-CFG-039", busy, true)
			l.expect("before the ready timeout", tick, "")
			l.expect("once the ready timeout has passed", timeout, rejected(before, "RZ-CFG-039 "+busy))
			for _, c := range l.net.Calls() {
				if c.Port != first {
					l.t.Errorf("the command asked port %d for %s while ruralzd answers at %d", c.Port, c.Path, first)
				}
			}
			// ruralzd tries again, and the port is free one day.
			l.refuse(rend, "t3", "RZ-CFG-039", busy, true)
			l.expect("while the port is busy", timeout, "")
			l.serves(rend)
			l.expect("once ruralzd has the port", tick, l.moved(rend, second))
		}},
		{"edited, and another process takes the port that ruralzd left", first, func(l *loop) {
			rend := l.change(adminBundle(second))
			l.serves(rend)
			l.net.Listen(first, other)
			l.net.Calls()
			l.expect("once ruralzd serves the change", tick, l.moved(rend, second))
			for _, c := range l.net.Calls() {
				if c.Port != second {
					l.t.Errorf("another process was asked for %s, with the token: %v", c.Path, c.Token)
				}
			}
		}},
		{"edited back, once ruralzd serves the change", first, func(l *loop) {
			rend := l.change(adminBundle(second))
			l.serves(rend)
			l.expect("once ruralzd serves the change", tick, l.moved(rend, second))
			back := l.change(adminBundle(first))
			l.expect("before ruralzd serves the change back", tick, "")
			l.serves(back)
			l.expect("once ruralzd serves the change back", tick, l.moved(back, first))
		}},
		{"edited back, after ruralzd refused the change", first, func(l *loop) {
			before := l.active
			rend := l.change(adminBundle(second))
			l.refuse(rend, "t2", "RZ-CFG-040", "not served", false)
			l.expect("after the refusal", tick, rejected(before, "RZ-CFG-040 not served"))
			l.change(adminBundle(first))
			l.expect("after the change back", tick, active(before))
		}},
		{"edited back, before ruralzd serves the change", first, func(l *loop) {
			before := l.active
			l.change(adminBundle(second))
			l.change(adminBundle(first))
			l.expect("after the change back", tick, active(before))
		}},
		{"edited back, while ruralzd takes the change", first, func(l *loop) {
			rend := l.change(adminBundle(second))
			back := l.change(adminBundle(first))
			l.serves(rend)
			l.expect("while ruralzd serves the change", tick, l.moved(rend, second))
			l.serves(back)
			l.expect("once ruralzd serves the change back", tick, l.moved(back, first))
		}},
		{"named only after the move", first, func(l *loop) {
			before := l.active
			rend := l.change(adminBundle(second))
			// ruralzd serves its new admin port just before /readyz names the
			// new Revision.
			l.node.Move(second)
			l.expect("while /readyz names the Revision before", tick, "")
			l.node.Name(rend.TestDigest.Short())
			l.expect("once /readyz names the change", tick, l.moved(rend, second))
			if before == l.active {
				l.t.Error("the command holds the Revision before the change for the active one")
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLoop(t, adminBundle(tc.port), false, launch.Request{})
			tc.run(l)
			if watched := l.watch != nil; watched != (l.active != l.swapped) {
				t.Errorf("the command watches ruralzd: %v", watched)
			}
		})
	}
}

// TestMovedAdminInEvents: the events of --output json give the admin URL where
// ruralzd answers, in active as in a later rejected.
func TestMovedAdminInEvents(t *testing.T) {
	l := newLoop(t, adminBundle(9911), true, launch.Request{})
	admin := func(out string) (string, string) {
		t.Helper()
		var ev runEvent
		if err := json.Unmarshal([]byte(out), &ev); err != nil {
			t.Fatalf("%v:\n%s", err, out)
		}
		return ev.Event, ev.Admin
	}
	rend := l.change(adminBundle(9912))
	l.serves(rend)
	if event, url := admin(l.poll(launch.ReadyInterval)); event != eventActive || url != "http://127.0.0.1:9912" {
		t.Errorf("after the change: %s with admin %s", event, url)
	}
	next := l.change(adminBundle(9913))
	l.refuse(next, "t2", "RZ-CFG-040", "not served", false)
	if event, url := admin(l.poll(launch.ReadyInterval)); event != eventRejected || url != "http://127.0.0.1:9912" {
		t.Errorf("after the refused change: %s with admin %s", event, url)
	}
}

// httpPort is content with port as that of the listener http.
func httpPort(content string, port int) string {
	return strings.Replace(content, "port: 8080\n", "port: "+strconv.Itoa(port)+"\n", 1)
}

// twoListeners is helloBundle with the listener second before the listener http.
func twoListeners() string {
	return strings.Replace(helloBundle, "  listeners:\n", "  listeners:\n    - name: second\n      protocol: http\n      port: 8090\n", 1)
}

// tlsBundle is helloBundle whose listener http has the protocol https.
func tlsBundle() string {
	return strings.Replace(helloBundle, "      protocol: http\n      port: 8080\n", "      protocol: https\n      port: 8080\n      tls:\n        certificates:\n"+
		"          - name: main\n            certificate: {secretRef: {provider: env, name: RURALZ_SECRET_CERT}}\n"+
		"            privateKey: {secretRef: {provider: env, name: RURALZ_SECRET_KEY}}\n", 1)
}

// deviceBundle is helloBundle with listeners for devices beside the listener http.
func deviceBundle() string {
	devices := strings.NewReplacer("    - name: http\n", "    - name: meters\n      protocol: mqtt\n      port: 1883\n      mqtt: {authentication: key}\n"+
		"    - name: sensors\n      protocol: mqtts\n      port: 8883\n      mqtt: {authentication: key}\n      tls:\n        certificates:\n"+
		"          - name: main\n            certificate: {secretRef: {provider: env, name: RURALZ_SECRET_CERT}}\n"+
		"            privateKey: {secretRef: {provider: env, name: RURALZ_SECRET_KEY}}\n    - name: http\n")
	return devices.Replace(helloBundle) + "---\napiVersion: ruralz/v1beta1\nkind: Policy\nmetadata:\n  name: key\nspec:\n  type: auth.api-key\n  config: {}\n"
}

// topicBundle is helloBundle with a topic in place of its listener.
func topicBundle() string {
	return strings.NewReplacer(
		"  listeners:\n    - name: http\n      protocol: http\n      port: 8080\n",
		"  eventSources:\n    - name: orders\n      upstream: events\n      topics: [orders]\n      group: shop\n",
		"  match:\n    path: {prefix: /}\n", "  eventSources: [orders]\n  match:\n    topic: orders\n",
	).Replace(helloBundle) + "---\napiVersion: ruralz/v1beta1\nkind: Upstream\nmetadata:\n  name: events\nspec:\n  protocol: kafka\n  endpoints:\n    - address: \"127.0.0.1:9092\"\n"
}

// redisBundle is helloBundle with a redis State Store whose URL is in the
// variable name.
func redisBundle(name string) string {
	return strings.Replace(helloBundle, "  listeners:\n", "  stateStore:\n    driver: redis\n    url: {secretRef: {provider: env, name: "+name+"}}\n  listeners:\n", 1)
}

// TestActiveURLs: with the active line the command prints the URL of each port
// that the change touched and, for rewritten ports, their mapping. A change that
// ruralzd has to load is active once ruralzd serves it, and one that the rewrite
// hides from ruralzd at once.
func TestActiveURLs(t *testing.T) {
	fixed := launch.Request{}
	for _, tc := range []struct {
		name          string
		req           launch.Request
		before, after string
		// loads says that ruralzd has to load the change.
		loads bool
		// want follows the active line: <http>, <second> and <admin> stand for
		// the ports in ruralzd.
		want string
	}{
		{
			name: "a listener's port, rewritten", req: ephemeral(), before: helloBundle, after: httpPort(helloBundle, 8081),
			want: "listener http: http://127.0.0.1:<http>\nhttp: 8081 -> <http>\nadmin: 9901 -> <admin>\n",
		},
		{
			name: "admin.port, rewritten", req: ephemeral(), before: helloBundle, after: adminBundle(9902),
			want: "admin: http://127.0.0.1:<admin>\nhttp: 8080 -> <http>\nadmin: 9902 -> <admin>\n",
		},
		{
			name: "both ports, rewritten", req: ephemeral(), before: helloBundle, after: httpPort(adminBundle(9902), 8081),
			want: "admin: http://127.0.0.1:<admin>\nlistener http: http://127.0.0.1:<http>\nhttp: 8081 -> <http>\nadmin: 9902 -> <admin>\n",
		},
		{
			name: "one listener's port of two, rewritten", req: ephemeral(), before: twoListeners(), after: httpPort(twoListeners(), 8081),
			want: "listener http: http://127.0.0.1:<http>\nsecond: 8090 -> <second>\nhttp: 8081 -> <http>\nadmin: 9901 -> <admin>\n",
		},
		{
			name: "a listener's port with another change, rewritten", req: ephemeral(), before: helloBundle, after: httpPort(otherBundle("9001"), 8081), loads: true,
			want: "listener http: http://127.0.0.1:<http>\nhttp: 8081 -> <http>\nadmin: 9901 -> <admin>\n",
		},
		{
			name: "a new listener, rewritten", req: ephemeral(), before: helloBundle, after: twoListeners(), loads: true,
			want: "listener second: http://127.0.0.1:<second>\nsecond: 8090 -> <second>\nhttp: 8080 -> <http>\nadmin: 9901 -> <admin>\n",
		},
		{
			name: "a listener less, rewritten", req: ephemeral(), before: twoListeners(), after: helloBundle, loads: true,
			want: "http: 8080 -> <http>\nadmin: 9901 -> <admin>\n",
		},
		{
			name: "a listener's protocol, rewritten", req: ephemeral(), before: helloBundle, after: tlsBundle(), loads: true,
			want: "listener http: https://127.0.0.1:<http>\n",
		},
		{
			name: "listeners for devices, rewritten", req: ephemeral(), before: helloBundle, after: deviceBundle(), loads: true,
			want: "listener meters: mqtt://127.0.0.1:<meters>\nlistener sensors: mqtts://127.0.0.1:<sensors>\nmeters: 1883 -> <meters>\nsensors: 8883 -> <sensors>\nhttp: 8080 -> <http>\nadmin: 9901 -> <admin>\n",
		},
		{
			name: "listeners for devices", req: fixed, before: helloBundle, after: deviceBundle(), loads: true,
			want: "listener meters: mqtt://127.0.0.1:1883\nlistener sensors: mqtts://127.0.0.1:8883\n",
		},
		{
			name: "topics in place of the last listener, rewritten", req: ephemeral(), before: helloBundle, after: topicBundle(), loads: true,
			want: "admin: 9901 -> <admin>\n",
		},
		{name: "topics in place of the last listener", req: fixed, before: helloBundle, after: topicBundle(), loads: true},
		{name: "the first listener", req: fixed, before: topicBundle(), after: helloBundle, loads: true, want: "listener http: http://127.0.0.1:8080\n"},
		{name: "no port, rewritten", req: ephemeral(), before: helloBundle, after: otherBundle("9001"), loads: true},
		{name: "a listener's port", req: fixed, before: helloBundle, after: httpPort(helloBundle, 8081), loads: true, want: "listener http: http://127.0.0.1:8081\n"},
		{name: "a new listener", req: fixed, before: helloBundle, after: twoListeners(), loads: true, want: "listener second: http://127.0.0.1:8090\n"},
		{name: "a listener less", req: fixed, before: twoListeners(), after: helloBundle, loads: true},
		{name: "a listener's protocol", req: fixed, before: helloBundle, after: tlsBundle(), loads: true, want: "listener http: https://127.0.0.1:8080\n"},
		{name: "no port", req: fixed, before: helloBundle, after: otherBundle("9001"), loads: true},
		{
			name: "the State Store, replaced with memory", req: launch.Request{MemoryStateStore: true},
			before: redisBundle("RURALZ_SECRET_ONE"), after: redisBundle("RURALZ_SECRET_TWO"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLoop(t, tc.before, false, tc.req)
			before := l.active
			l.replaced()
			rend := l.change(tc.after)
			if swapped := rend != nil; swapped != tc.loads || l.replaced() != tc.loads {
				t.Fatalf("ruralzd got the change to load: %v, want %v", swapped, tc.loads)
			}
			if tc.loads {
				if out := l.printed(); out != "" {
					t.Errorf("before ruralzd serves the change the command printed %q", out)
				}
				l.serves(rend)
			}
			out := l.poll(launch.ReadyInterval)
			if l.active == before || l.active.Revision == before.Revision || l.watch != nil {
				t.Errorf("the active Revision is %s, that before the change %s", l.active.Revision.Short(), before.Revision.Short())
			}
			ports := []string{"<admin>", strconv.Itoa(l.active.Admin.TestPort)}
			for _, ls := range slices.Concat(before.Listeners, l.active.Listeners) {
				ports = append(ports, "<"+ls.Name+">", strconv.Itoa(ls.TestPort))
			}
			if want := active(l.active) + strings.NewReplacer(ports...).Replace(tc.want); out != want {
				t.Errorf("the command printed\n%s\nwant\n%s", out, want)
			}
		})
	}
}

// TestActiveWithoutALoadInEvents: with --output json a change that only the
// rewrite of the ports hides from ruralzd is an active event, with the ports of
// the Bundle beside those that ruralzd serves.
func TestActiveWithoutALoadInEvents(t *testing.T) {
	l := newLoop(t, helloBundle, true, ephemeral())
	listener, admin := l.active.Listeners[0].TestPort, l.active.Admin.TestPort
	if l.change(httpPort(helloBundle, 8081)) != nil {
		t.Fatal("the change was swapped in")
	}
	var ev runEvent
	out := l.printed()
	if err := json.Unmarshal([]byte(out), &ev); err != nil {
		t.Fatalf("%v:\n%s", err, out)
	}
	if ev.Event != eventActive || ev.Revision != l.active.Revision.Short() || ev.Digest != l.active.Revision.String() || ev.TestDigest != l.active.TestDigest.String() {
		t.Errorf("the event is %+v", ev)
	}
	if want := []eventListener{{Name: "http", URL: "http://127.0.0.1:" + strconv.Itoa(listener)}}; !slices.Equal(ev.Listeners, want) {
		t.Errorf("listeners %+v, want %+v", ev.Listeners, want)
	}
	if want := []eventPort{{Name: "http", Port: 8081, TestPort: listener}, {Name: "admin", Port: 9901, TestPort: admin}}; !slices.Equal(ev.Ports, want) {
		t.Errorf("ports %+v, want %+v", ev.Ports, want)
	}
}

// TestEventsWithoutListeners: the event of a Gateway that only reads topics has an
// empty list of listeners, and the port of the admin API alone.
func TestEventsWithoutListeners(t *testing.T) {
	l := newLoop(t, helloBundle, true, ephemeral())
	l.serves(l.change(topicBundle()))
	out := l.poll(launch.ReadyInterval)
	if want := `"listeners":[],"ports":[{"name":"admin","port":9901,"testPort":` + strconv.Itoa(l.active.Admin.TestPort) + `}]`; !strings.Contains(out, want) {
		t.Errorf("the event is %s, want %s in it", out, want)
	}
}

// TestActiveWithoutALoad: what follows a change that ruralzd did not have to
// load: a changed comment prints nothing, and a later refusal names the
// Revision of the newest active change.
func TestActiveWithoutALoad(t *testing.T) {
	l := newLoop(t, helloBundle, false, ephemeral())
	listener, admin := strconv.Itoa(l.active.Listeners[0].TestPort), strconv.Itoa(l.active.Admin.TestPort)
	// edited is what the command prints once rend is active, whose listener http
	// has another port than the active Bundle before.
	edited := func(rend *launch.Render) string {
		return active(rend) + "listener http: http://127.0.0.1:" + listener +
			"\nhttp: " + strconv.Itoa(rend.Listeners[0].Port.Port) + " -> " + listener + "\nadmin: 9901 -> " + admin + "\n"
	}
	l.change(httpPort(helloBundle, 8081))
	served := l.active
	if out := l.printed(); out != edited(served) {
		t.Fatalf("after the edit of the port the command printed\n%s\nwant\n%s", out, edited(served))
	}
	if l.change(httpPort(helloBundle, 8081)+"# a comment\n") != nil || l.printed() != "" {
		t.Error("a changed comment was swapped in or printed")
	}
	l.refuse(l.change(httpPort(otherBundle("9001"), 8081)), "t2", "RZ-CFG-040", "not served", false)
	l.expect("after a refused change", launch.ReadyInterval, rejected(served, "RZ-CFG-040 not served"))

	// An edit of the port of a Bundle that ruralzd refused is refused again.
	again := l.change(httpPort(otherBundle("9001"), 8082))
	if again == nil {
		t.Fatal("while ruralzd refuses the newest change another one was not swapped in")
	}
	l.refuse(again, "t3", "RZ-CFG-040", "not served", false)
	l.expect("after an edit of the port in the refused change", launch.ReadyInterval, rejected(served, "RZ-CFG-040 not served"))

	// The change back, with an edit of the port, has the test render that
	// ruralzd serves, though ruralzd has to find it in its source again.
	back := l.change(httpPort(helloBundle, 8083))
	if back == nil || back.TestDigest != served.TestDigest {
		t.Fatal("the change back was not swapped in, or is not what ruralzd serves")
	}
	l.expect("after the change back", launch.ReadyInterval, edited(back))
}

// TestSecretFileNotCopied: a change that ruralzd need not load is not active
// while the secret files cannot be copied: the command says why, and the next
// change is active once they can.
func TestSecretFileNotCopied(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "url", "redis://127.0.0.1:6379")
	overrides := writeFile(t, dir, "overrides.yaml", "env:RURALZ_SECRET_ONE: url\n")
	bundle := redisBundle("RURALZ_SECRET_ONE")
	l := newLoop(t, bundle, false, launch.Request{EphemeralPorts: true, Overrides: overrides})
	served := l.active
	// A file stands where the directory of the copies belongs.
	if err := os.RemoveAll(l.ws.SecretRoot()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.ws.SecretRoot(), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if l.change(httpPort(bundle, 8081)) != nil || l.printed() != "" || l.active != served {
		t.Error("the change is active, though its secret file could not be copied")
	}
	if msg := l.stderr.String(); !strings.HasPrefix(msg, "ruralz dev run: copy secret file "+filepath.Join(dir, "url")+": ") || strings.Count(msg, "\n") != 1 {
		t.Errorf("standard error holds %q", msg)
	}
	if err := os.Remove(l.ws.SecretRoot()); err != nil {
		t.Fatal(err)
	}
	if l.change(httpPort(bundle, 8082)) != nil || l.active == served || !strings.HasPrefix(l.printed(), active(l.active)+"listener http: ") {
		t.Error("the change is not active, though its secret file can be copied")
	}
}

// TestRejectedEvent checks the rejected event of --output json: the test render
// that ruralzd still serves, then the code and the message as received, or
// neither while ruralzd has told no cause.
func TestRejectedEvent(t *testing.T) {
	l := newLoop(t, helloBundle, true, ephemeral())
	served, err := json.Marshal(l.event(eventRejected, l.active))
	if err != nil {
		t.Fatal(err)
	}
	l.change(otherBundle("9001"))
	l.expect("without a cause", launch.DefaultReadyTimeout, string(served)+"\n")
	l.refuse(l.change(otherBundle("9002")), "t2", "RZ-CFG-019", "line one\nline two", false)
	l.expect("with a cause", launch.ReadyInterval,
		strings.TrimSuffix(string(served), "}")+`,"code":"RZ-CFG-019","message":"line one\nline two"}`+"\n")
}

// TestRefusedFirstBundle: a first Bundle that ruralzd refuses for good ends the
// wait at its first poll, with exit 2 and the cause. --output json has a
// rejected event with the cause as received, which names no test render, as
// ruralzd serves none; the text form prints nothing on standard output.
func TestRefusedFirstBundle(t *testing.T) {
	for name, tc := range map[string]struct {
		json   bool
		stdout string
	}{
		"text": {},
		"JSON": {json: true, stdout: `{"event":"rejected","revision":"","digest":"","testDigest":"","admin":"","adminTokenFile":"",` +
			`"listeners":[],"ports":[],"code":"RZ-CFG-019","message":"line one\nline two"}` + "\n"},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLoop(t, helloBundle, tc.json, ephemeral())
			first := l.active
			l.active, l.swapped = nil, nil
			l.node.Name("")
			l.refuse(first, "t1", "RZ-CFG-019", "line one\nline two", false)
			launchtest.Hold(t, l.ws.DataDir(), testVersion)
			done := make(chan error, 1)
			go func() { done <- l.awaitReady(t.Context()) }()
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			if err := l.clk.BlockUntilDue(ctx, l.clk.Now().Add(launch.ReadyInterval)); err != nil {
				t.Fatal(err)
			}
			l.clk.Advance(launch.ReadyInterval)
			var err error
			select {
			case err = <-done:
			case <-ctx.Done():
				t.Fatal("the wait goes on")
			}
			const want = "ruralzd refused the Bundle: RZ-CFG-019 line one\ufffdline two"
			if command.Code(t.Context(), err) != command.ExitNoResult || err.Error() != want {
				t.Errorf("awaitReady = %v, want exit 2 with %q", err, want)
			}
			if got := l.printed(); got != tc.stdout {
				t.Errorf("standard output is\n%s\nwant\n%s", got, tc.stdout)
			}
		})
	}
}

// TestChangeAfterARefusal: once ruralzd has refused a change, one that returns
// to the Bundle it serves is swapped in and reported active, so ruralzd does not
// keep the refused one as its source.
func TestChangeAfterARefusal(t *testing.T) {
	l := newLoop(t, helloBundle, false, ephemeral())
	served := l.active
	l.change(otherBundle("9001"))
	l.node.Reject(&adminapi.Rejection{Code: "RZ-CFG-040", Message: "not served", At: "t2"})
	l.expect("after the refused change", launch.ReadyInterval, rejected(served, "RZ-CFG-040 not served"))
	l.replaced()
	if l.change(helloBundle) == nil || !l.replaced() {
		t.Fatal("the change back was not swapped in")
	}
	l.expect("after the change back", launch.ReadyInterval, active(served))
	if l.watch != nil {
		t.Error("the command watches the change back once it is active")
	}
}

// TestSameTestRenderAgain: sources that render the same test render are swapped
// in again while ruralzd does not serve it, with a wait of their own, and only
// refresh the secret files while it does.
func TestSameTestRenderAgain(t *testing.T) {
	l := newLoop(t, helloBundle, false, ephemeral())
	l.replaced()
	if l.change(helloBundle+"# a comment\n") != nil || l.replaced() {
		t.Error("the active test render was swapped in again")
	}
	changed := otherBundle("9001")
	if l.change(changed) == nil || !l.replaced() {
		t.Fatal("the change was not swapped in")
	}
	l.clk.Advance(launch.DefaultReadyTimeout - launch.ReadyInterval)
	again := l.change(changed + "# a comment\n")
	if again == nil || !l.replaced() {
		t.Fatal("the test render that ruralzd does not serve was not swapped in again")
	}
	l.expect("after the second swap, whose wait is its own,", launch.ReadyInterval, "")
	l.serves(again)
	l.expect("once ruralzd serves the second swap", launch.ReadyInterval, active(again))
	if l.change(changed) != nil || l.replaced() {
		t.Error("the test render was swapped in again once it was active")
	}
}
