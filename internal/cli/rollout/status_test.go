// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"context"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient/resttest"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
)

// getRollout is the pattern of rollouts.get.
const getRollout = "GET /api/v1/rollouts/{id}"

// start is when a followed Rollout is asked for first.
var start = time.Date(2026, 6, 1, 10, 10, 0, 0, time.UTC)

// TestStatus prints a Rollout with its batches, their gates and the Nodes
// that keep it from going on.
func TestStatus(t *testing.T) {
	canary := aRollout(
		t, rolloutID, "canary", `"nodes":10`, `"batches":3`, `"dispatched":2`,
		`"plan":[{"nodes":1,"dispatched":true,"acked":1,"waiting":0,"lagging":0,"requests":1200,"serverErrors":3},`+
			`{"nodes":3,"dispatched":true,"acked":1,"waiting":1,"lagging":1,"requests":40,"serverErrors":0,"gateEndsAt":"2026-06-01T10:15:00Z"},`+
			`{"nodes":6,"dispatched":false,"acked":0,"waiting":0,"lagging":0,"requests":0,"serverErrors":0}]`,
		`"gates":[{"batch":0,"outcome":"thin","reason":"40 of 100 requests","at":"2026-06-01T10:10:00Z","requests":1200,"serverErrors":3,`+
			`"external":[{"name":"checkout-errors","value":"0.2","holds":true},{"name":"latency","holds":false,"error":"no sample"}]}]`,
		`"waitsFor":{"reason":"1 of the 3 Nodes of batch 2 have not acknowledged the Revision","external":[{"name":"checkout-errors","value":"0.4","holds":false},{"name":"latency","holds":false}]}`,
		`"outstanding":[{"nodeId":"01JNACK","batch":1,"state":"nack","code":"RZ-CFG-024","detail":"schema level 3 is not served","at":"2026-06-01T10:11:00Z","connected":true,"ready":true},`+
			`{"nodeId":"01JHELD","batch":1,"state":"quarantined","quarantine":"nack","code":"RZ-CFG-024","detail":"it refused the Revision twice","connected":true,"ready":true},`+
			`{"nodeId":"01JLATE","batch":0,"late":true,"state":"waiting","connected":true,"ready":false}]`,
		`"outstandingCount":5`,
	)
	for _, tc := range []struct {
		name, answer, want string
	}{
		{
			"canary", canary, `rollout       01J9ZK3M7Q8R2T4V6X8Y0A1B2C
cluster       prod-eu of Environment prod
revision      rev-bbbbbbbbbbbb, replacing rev-aaaaaaaaaaaa
digest        ` + current + `
source        commit 9fceb02d0ae5 "Raise the checkout timeout" of https://git.shop.example/platform.git, directory gateway
authors       ana; Bo <bo@shop.example>, not verified
state         canary
waiting       1 of the 3 Nodes of batch 2 have not acknowledged the Revision
strategy      canary
nodes         10 in 3 batches, 2 dispatched
started       2026-06-01T10:00:00.000Z by promotion 01J9ZJ00000000000000000000
updated       2026-06-01T10:05:00.000Z
gate values   checkout-errors is 0.4, which does not hold; latency has no value yet

BATCH  NODES  ACK  WAITING  LAGGING  REQUESTS  5XX  GATE
1      1      1    0        0        1200      3    thin: 40 of 100 requests (latency has no value: no sample)
2      3      1    1        1        40        0    until 2026-06-01T10:15:00.000Z
3      6      0    0        0        0         0    not dispatched

NODE     BATCH  STATE        SINCE                     REASON
01JNACK  2      nack         2026-06-01T10:11:00.000Z  schema level 3 is not served (RZ-CFG-024)
01JHELD  2      quarantined  -                         nack: it refused the Revision twice (RZ-CFG-024)
01JLATE  late   waiting      -                         -
and 2 Nodes more
`,
		},
		{
			"held revert", aRollout(t, rolloutID, "pending", append(held(`[]`), `"waitsFor":{"code":"RZ-CP-006","reason":"the revert waits for 1 of 1 approvals","external":[]}`)...), `rollout       01J9ZK3M7Q8R2T4V6X8Y0A1B2C
cluster       prod-eu of Environment prod
revision      rev-bbbbbbbbbbbb, replacing rev-aaaaaaaaaaaa
digest        ` + current + `
source        commit 9fceb02d0ae5 "Raise the checkout timeout" of https://git.shop.example/platform.git, directory gateway
authors       ana; Bo <bo@shop.example>, not verified
state         pending
waiting       an approver decides, 0 of 1 approval, as it is held for older-target, security-impact
strategy      canary
nodes         no plan yet
started       2026-06-01T10:00:00.000Z by omar
updated       2026-06-01T10:05:00.000Z
changes       impact routing, security, grants a Capability
`,
		},
		{
			"rolled back, the Cluster's first, of a push",
			aRollout(t, rolloutID, "rolled-back", `"code":"RZ-CP-005"`, `"reason":"RZ-CP-005: 20 of 100 requests failed"`, `"revert":{"at":"2026-06-01T10:06:00Z"}`,
				`"waitsFor":{"reason":"nothing","external":[]}`, `"previous":null`, `"nodes":1`, `"batches":1`, `"dispatched":1`,
				`"source":{"kind":"push","name":"ci","ref":"`+old+`","time":"2026-06-01T09:00:00Z"}`), `rollout       01J9ZK3M7Q8R2T4V6X8Y0A1B2C
cluster       prod-eu of Environment prod
revision      rev-bbbbbbbbbbbb, the Cluster's first
digest        ` + current + `
source        push aaaaaaaaaaaa by ci
state         rolled-back: 20 of 100 requests failed (RZ-CP-005)
strategy      canary
nodes         1 in 1 batch, 1 dispatched
started       2026-06-01T10:00:00.000Z by promotion 01J9ZJ00000000000000000000
updated       2026-06-01T10:05:00.000Z
`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := resttest.New(t, map[string]http.HandlerFunc{getRollout: answers(tc.answer)})
			run(t, Options{}, c, "status", rolloutID).want(t, "text", command.ExitOK, tc.want, "")
			run(t, Options{}, c, "status", rolloutID, "--output", "json").want(t, "json", command.ExitOK, indented(t, tc.answer), "")
		})
	}
}

// TestStatusPrintable prints what a commit's author chose without the
// characters that drive a terminal, and as received in JSON.
func TestStatusPrintable(t *testing.T) {
	answer := aRollout(t, rolloutID, "complete", `"source":{"kind":"git","name":"r","ref":"abc","subject":"a\u001b[2Jb\nc\u202e","time":"2026-06-01T09:00:00Z"}`)
	c := resttest.New(t, map[string]http.HandlerFunc{getRollout: answers(answer)})
	r := run(t, Options{}, c, "status", rolloutID)
	if strings.ContainsAny(r.stdout, "\x1b\u202e") || !strings.Contains(r.stdout, "\nsource        commit abc ") {
		t.Errorf("stdout %q", r.stdout)
	}
}

// TestStatusCluster means a Cluster's active Rollout, or else its latest.
func TestStatusCluster(t *testing.T) {
	for _, tc := range []struct {
		name, list, want string
	}{
		{"active", aRollout(t, rolloutID, "complete") + "," + aRollout(t, olderID, "paused"), olderID},
		{"latest", aRollout(t, rolloutID, "rolled-back") + "," + aRollout(t, olderID, "complete"), rolloutID},
	} {
		c := resttest.New(t, map[string]http.HandlerFunc{
			"GET /api/v1/rollouts": answers(`{"rollouts":[` + tc.list + `]}`),
			getRollout:             answers(aRollout(t, tc.want, "complete")),
		})
		r := run(t, Options{}, c, "status", "prod-eu")
		if r.code != command.ExitOK || !strings.HasPrefix(r.stdout, "rollout       "+tc.want+"\n") {
			t.Errorf("%s: exit %d, stdout %q, stderr %q", tc.name, r.code, r.stdout, r.stderr)
		}
		if got, want := c.Lines(), []string{"GET /api/v1/rollouts?cluster=prod-eu", "GET /api/v1/rollouts/" + tc.want}; !slices.Equal(got, want) {
			t.Errorf("%s: requests %q, want %q", tc.name, got, want)
		}
	}
	c := resttest.New(t, map[string]http.HandlerFunc{"GET /api/v1/rollouts": answers(`{"rollouts":[]}`)})
	run(t, Options{}, c, "status", "prod-eu").want(t, "none", command.ExitNoResult, "",
		"ruralz rollout status: Cluster prod-eu has no Rollout that this token may read\n")
}

// TestStatusUsage refuses --timeout without --wait.
func TestStatusUsage(t *testing.T) {
	run(t, Options{}, resttest.New(t, nil), "status", rolloutID, "--timeout", "1m").want(t, "timeout", command.ExitNoResult, "",
		"ruralz rollout status: --timeout serves --wait\nRun 'ruralz rollout status --help' for usage.\n")
}

// TestWait follows a Rollout to its end, or to the pause that a person ends:
// a line on standard error for each change, the Rollout on standard output
// and its state in the exit code.
func TestWait(t *testing.T) {
	const id = "rollout " + rolloutID + " "
	returning := `"revert":{"at":"2026-06-01T10:06:00Z","by":"omar"}`
	plan := func(acked, waiting string) string {
		return `"plan":[{"nodes":2,"dispatched":true,"acked":` + acked + `,"waiting":` + waiting + `,"lagging":0,"requests":0,"serverErrors":0}]`
	}
	running := func(acked, waiting string, more ...string) string {
		return aRollout(t, rolloutID, "progressing", append([]string{`"nodes":2`, `"batches":1`, `"dispatched":1`, plan(acked, waiting)}, more...)...)
	}
	waiting := `"waitsFor":{"reason":"2 of the 2 Nodes of batch 1 have not acknowledged the Revision","external":[{"name":"latency","value":"3","holds":true}]}`
	for _, tc := range []struct {
		name    string
		answers []string
		code    int
		told    []string
	}{
		{
			"complete",
			[]string{
				aRollout(t, rolloutID, "pending"),
				running("0", "2", waiting, `"outstanding":[{"nodeId":"a","state":"waiting"},{"nodeId":"b","state":"waiting"}]`, `"outstandingCount":2`),
				running("0", "2", waiting, `"outstanding":[{"nodeId":"a","state":"waiting"},{"nodeId":"b","state":"waiting"}]`, `"outstandingCount":2`),
				aRollout(t, rolloutID, "complete", `"nodes":2`, `"batches":1`, `"dispatched":1`, plan("2", "0")),
			},
			command.ExitOK,
			[]string{
				id + "pending",
				id + "progressing; 1 of 1 batch dispatched, 0 of 2 Nodes acknowledged, 2 waiting; waiting: 2 of the 2 Nodes of batch 1 have not acknowledged the Revision",
				id + "complete; 1 of 1 batch dispatched, 2 of 2 Nodes acknowledged",
			},
		},
		{
			"rolled back",
			[]string{aRollout(t, rolloutID, "canary"), aRollout(t, rolloutID, "rolled-back", `"code":"RZ-CP-005"`, `"reason":"the gate failed"`)},
			command.ExitNegative,
			[]string{id + "canary", id + "rolled-back: the gate failed (RZ-CP-005)"},
		},
		{
			"failed",
			[]string{aRollout(t, rolloutID, "failed", `"reason":"2 Nodes never returned"`)},
			command.ExitNegative,
			[]string{id + "failed: 2 Nodes never returned"},
		},
		{
			"paused",
			[]string{aRollout(t, rolloutID, "canary"), aRollout(t, rolloutID, "paused", `"pausedFrom":"canary"`, `"code":"RZ-CP-005"`, `"reason":"the gate failed"`)},
			command.ExitWaiting,
			[]string{id + "canary", id + "paused from canary: the gate failed (RZ-CP-005)"},
		},
		{
			"paused and returning",
			[]string{aRollout(t, rolloutID, "paused", returning), aRollout(t, rolloutID, "rolled-back", returning, `"reason":"rolled back by omar"`)},
			command.ExitNegative,
			[]string{id + "paused, returning to rev-aaaaaaaaaaaa for omar", id + "rolled-back: rolled back by omar"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var turns []http.HandlerFunc
			for _, a := range tc.answers {
				turns = append(turns, answers(a))
			}
			c := resttest.New(t, map[string]http.HandlerFunc{getRollout: resttest.InTurn(turns...)})
			r := follow(t.Context(), t, clocktest.New(start), c, rolloutID, "--output", "json")
			r.want(t, tc.name, tc.code, indented(t, tc.answers[len(tc.answers)-1]), strings.Join(tc.told, "\n")+"\n")
			if got := len(c.Lines()); got != len(tc.answers) {
				t.Errorf("%d requests, want %d", got, len(tc.answers))
			}
		})
	}
}

// polls answers rollouts.get with each of turns and then with the last one,
// and keeps how long after start each request came.
type polls struct {
	clk *clocktest.Fake
	h   http.HandlerFunc

	mu sync.Mutex
	at []time.Duration
}

func newPolls(clk *clocktest.Fake, turns ...http.HandlerFunc) *polls {
	return &polls{clk: clk, h: resttest.InTurn(turns...)}
}

func (p *polls) serve(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.at = append(p.at, p.clk.Since(start)/time.Second)
	p.mu.Unlock()
	p.h(w, r)
}

// seconds returns when the requests came.
func (p *polls) seconds() []time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.at)
}

// TestWaitInterval asks after 5 seconds, then less often up to every 30
// seconds while the Rollout stands still, and after 5 seconds again once it
// changed.
func TestWaitInterval(t *testing.T) {
	canary, progressing := answers(aRollout(t, rolloutID, "canary")), answers(aRollout(t, rolloutID, "progressing"))
	clk := clocktest.New(start)
	p := newPolls(clk, canary, canary, canary, canary, canary, progressing, answers(aRollout(t, rolloutID, "complete")))
	c := resttest.New(t, map[string]http.HandlerFunc{getRollout: p.serve})
	if r := follow(t.Context(), t, clk, c, rolloutID); r.code != command.ExitOK {
		t.Fatalf("exit %d, stderr %s", r.code, r.stderr)
	}
	if got, want := p.seconds(), []time.Duration{0, 5, 15, 35, 65, 95, 100}; !slices.Equal(got, want) {
		t.Errorf("asked after %d seconds, want %d", got, want)
	}
}

// TestWaitGoesOn asks again after a failure that passes by itself, no
// earlier than the answer says, and gives up on any other.
func TestWaitGoesOn(t *testing.T) {
	canary, complete := answers(aRollout(t, rolloutID, "canary")), answers(aRollout(t, rolloutID, "complete"))
	noLeader := resttest.Problem(http.StatusServiceUnavailable, "RZ-CP-004", "no leader")
	busy := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "45")
		resttest.Problem(http.StatusTooManyRequests, "RZ-CP-010", "overloaded")(w, r)
	}
	broken := func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
	refused := resttest.Problem(http.StatusForbidden, "RZ-CP-007", "the role ended")
	for _, tc := range []struct {
		name  string
		turns []http.HandlerFunc
		code  int
		at    []time.Duration
		told  string
	}{
		{"no leader at first", []http.HandlerFunc{noLeader, noLeader, complete}, command.ExitOK, []time.Duration{0, 5, 15}, "asking again: RZ-CP-004: no leader\n"},
		{"a shed request", []http.HandlerFunc{canary, busy, complete}, command.ExitOK, []time.Duration{0, 5, 50}, "asking again: RZ-CP-010: overloaded\n"},
		{"a replica that is gone", []http.HandlerFunc{canary, broken, complete}, command.ExitOK, []time.Duration{0, 5, 15}, "asking again: GET /api/v1/rollouts/" + rolloutID},
		{"no answer at first", []http.HandlerFunc{broken}, command.ExitNoResult, []time.Duration{0}, "ruralz rollout status: GET /api/v1/rollouts/" + rolloutID},
		{"a refusal", []http.HandlerFunc{canary, refused}, command.ExitNoResult, []time.Duration{0, 5}, "ruralz rollout status: RZ-CP-007: the role ended\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := clocktest.New(start)
			p := newPolls(clk, tc.turns...)
			c := resttest.New(t, map[string]http.HandlerFunc{getRollout: p.serve})
			r := follow(t.Context(), t, clk, c, rolloutID)
			if r.code != tc.code || strings.Count(r.stderr, tc.told) != 1 {
				t.Errorf("exit %d, want %d; stderr %q, want %q in it once", r.code, tc.code, r.stderr, tc.told)
			}
			if got := p.seconds(); !slices.Equal(got, tc.at) {
				t.Errorf("asked after %d seconds, want %d", got, tc.at)
			}
		})
	}
}

// TestWaitCluster follows the Rollout it found first, also when a newer one
// of the Cluster starts.
func TestWaitCluster(t *testing.T) {
	c := resttest.New(t, map[string]http.HandlerFunc{
		"GET /api/v1/rollouts": resttest.InTurn(
			resttest.Problem(http.StatusServiceUnavailable, "RZ-CP-004", "no leader"),
			answers(`{"rollouts":[`+aRollout(t, olderID, "canary")+`]}`),
			answers(`{"rollouts":[`+aRollout(t, rolloutID, "canary")+`]}`),
		),
		getRollout: resttest.InTurn(answers(aRollout(t, olderID, "canary")), answers(aRollout(t, olderID, "complete"))),
	})
	if r := follow(t.Context(), t, clocktest.New(start), c, "prod-eu"); r.code != command.ExitOK {
		t.Fatalf("exit %d, stderr %s", r.code, r.stderr)
	}
	list, one := "GET /api/v1/rollouts?cluster=prod-eu", "GET /api/v1/rollouts/"+olderID
	if got, want := c.Lines(), []string{list, list, one, one}; !slices.Equal(got, want) {
		t.Errorf("requests %q, want %q", got, want)
	}
}

// TestWaitRejected ends when the held revert it follows is discarded.
func TestWaitRejected(t *testing.T) {
	c := resttest.New(t, map[string]http.HandlerFunc{getRollout: resttest.InTurn(
		answers(aRollout(t, rolloutID, "pending", held(`[]`)...)),
		resttest.Problem(http.StatusNotFound, "RZ-CP-025", "not found: Rollout "+rolloutID),
	)})
	follow(t.Context(), t, clocktest.New(start), c, rolloutID).want(t, "rejected", command.ExitNoResult, "",
		"rollout "+rolloutID+" pending; waiting: an approver decides, 0 of 1 approval, as it is held for older-target, security-impact\n"+
			"ruralz rollout status: rollout "+rolloutID+" was rejected before it had its approvals\n")
}

// TestWaitTimeout prints the Rollout as it last was and exits 2 once
// --timeout has passed, 60 minutes by default.
func TestWaitTimeout(t *testing.T) {
	canary := aRollout(t, rolloutID, "canary")
	for _, tc := range []struct {
		name string
		args []string
		want time.Duration
		text string
	}{
		{"default", nil, time.Hour, "1h"},
		{"given", []string{"--timeout", "12s"}, 12 * time.Second, "12s"},
	} {
		clk := clocktest.New(start)
		c := resttest.New(t, map[string]http.HandlerFunc{getRollout: answers(canary)})
		r := follow(t.Context(), t, clk, c, append([]string{rolloutID, "--output", "json"}, tc.args...)...)
		r.want(t, tc.name, command.ExitNoResult, indented(t, canary),
			"rollout "+rolloutID+" canary\nruralz rollout status: --timeout of "+tc.text+" has passed and rollout "+rolloutID+" is still canary\n")
		if got := clk.Since(start); got != tc.want {
			t.Errorf("%s: gave up after %v, want %v", tc.name, got, tc.want)
		}
	}
	c := resttest.New(t, map[string]http.HandlerFunc{getRollout: resttest.Problem(http.StatusServiceUnavailable, "RZ-CP-004", "no leader")})
	follow(t.Context(), t, clocktest.New(start), c, rolloutID, "--timeout", "7s").want(t, "no answer", command.ExitNoResult, "",
		"asking again: RZ-CP-004: no leader\nruralz rollout status: --timeout of 7s has passed without an answer\n")
}

// TestWaitInterrupted ends with 128 plus the signal's number and prints no
// status.
func TestWaitInterrupted(t *testing.T) {
	for _, tc := range []struct {
		signal os.Signal
		code   int
	}{
		{os.Interrupt, command.ExitInterrupted},
		{syscall.SIGTERM, command.ExitTerminated},
	} {
		ctx, cancel := context.WithCancelCause(t.Context())
		answer := answers(aRollout(t, rolloutID, "canary"))
		c := resttest.New(t, map[string]http.HandlerFunc{getRollout: resttest.InTurn(answer, func(w http.ResponseWriter, r *http.Request) {
			cancel(command.Interrupted{Signal: tc.signal})
			answer(w, r)
		})})
		follow(ctx, t, clocktest.New(start), c, rolloutID).want(t, tc.signal.String(), tc.code, "", "rollout "+rolloutID+" canary\n")
	}
}
