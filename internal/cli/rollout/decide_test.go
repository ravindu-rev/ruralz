// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient/resttest"
)

// shownPromotion is what a person sees of aPromotion with an impact.
var shownPromotion = `promotion     01J9ZJ00000000000000000000
environment   prod
revision      rev-bbbbbbbbbbbb
digest        ` + current + `
source        commit 9fceb02d0ae5 "Raise the checkout timeout" of https://git.shop.example/platform.git, directory gateway
authors       ana; Bo <bo@shop.example>, not verified
retried by    omar
approvals     0 of 2 approvals
changes       prod-eu: replacing rev-aaaaaaaaaaaa, impact routing, security, grants a Capability
changes       prod-us: its first Revision, no impact
changes       prod-ap: replacing rev-aaaaaaaaaaaa, unknown impact: one of the two Revisions fails today's validation
`

// promotions answers the promotions of an Environment: pages is the member
// promotions of promotions.list by state, one is that of promotions.get, and
// decided answers the verb.
func promotions(t *testing.T, pages map[string]string, one, verb string, decided http.HandlerFunc) *resttest.Control {
	t.Helper()
	return resttest.New(t, map[string]http.HandlerFunc{
		"GET /api/v1/promotions": func(w http.ResponseWriter, r *http.Request) {
			if got := r.URL.Query().Get("environment"); got != "prod" {
				t.Errorf("promotions of %q", got)
			}
			answers(`{"promotions":[`+pages[r.URL.Query().Get("state")]+`]}`)(w, r)
		},
		"GET /api/v1/promotions/" + promotionID:               answers(one),
		"POST /api/v1/promotions/" + promotionID + "/" + verb: decided,
	})
}

// awaiting is a promotion that awaits approval, with what it changes.
func awaiting(t *testing.T) string {
	return aPromotion(t, "awaiting-approval", `"requestedBy":"omar"`,
		`"impact":[{"cluster":"prod-eu","from":"`+old+`","impacts":["routing","security"],"grantsCapability":true,"unknown":false},`+
			`{"cluster":"prod-us","impacts":[],"grantsCapability":false,"unknown":false},`+
			`{"cluster":"prod-ap","from":"`+old+`","impacts":[],"grantsCapability":false,"unknown":true}]`)
}

// TestApprovePromotion shows the promotion of an Environment, asks the
// person who sees it for a code and approves the digest it showed. A
// promotion of definitions beside it does not count.
func TestApprovePromotion(t *testing.T) {
	one := awaiting(t)
	definitions := aPromotion(t, "awaiting-approval", `"id":"01J9ZJZZZZZZZZZZZZZZZZZZZZ"`, `"kind":"definitions"`, `"digest":null`)
	approved := aPromotion(t, "awaiting-approval", `"approvals":[{"user":"ravi","at":"2026-06-01T10:10:00Z"}]`)
	c := promotions(t, map[string]string{"awaiting-approval": definitions + "," + one}, one, "approve", resttest.StepUp(answers(approved)))
	p := person{answers: []string{resttest.TOTP}}
	run(t, p.options(), c, "approve", "--env", "prod").want(t, "approve", command.ExitOK,
		"promotion 01J9ZJ00000000000000000000 awaiting-approval, 1 of 2 approvals, by ravi\n", shownPromotion)
	if want := []string{"TOTP code: "}; !slices.Equal(p.prompts, want) {
		t.Errorf("prompts %q, want %q", p.prompts, want)
	}
	for _, r := range posts(c) {
		if want := `{"digest":"` + current + `"}`; r.Body != want {
			t.Errorf("%s with %s, want %s", r.Line, r.Body, want)
		}
	}
	if got := len(posts(c)); got != 2 {
		t.Errorf("%d decisions sent, want one without and one with the code", got)
	}
}

// TestApproveNamedDigest approves only the digest --digest names where no
// person sees the record, and none that differs from the record's.
func TestApproveNamedDigest(t *testing.T) {
	one := awaiting(t)
	queued := aPromotion(t, "queued", `"approvals":[{"user":"ravi"},{"user":"ana"}]`)
	c := promotions(t, map[string]string{"awaiting-approval": one}, one, "approve", resttest.StepUp(answers(queued)))
	run(t, Options{Prompt: totp}, c, "approve", "--env", "prod").want(t, "no digest", command.ExitNoResult, "",
		"ruralz rollout approve: --digest is required where no person sees what is decided: name the Revision by its full digest\n"+
			"Run 'ruralz rollout approve --help' for usage.\n")
	if got := c.Lines(); len(got) != 0 {
		t.Errorf("without --digest: requests %q", got)
	}
	run(t, Options{Prompt: totp}, c, "approve", "--env", "prod", "--digest", old).want(t, "another digest", command.ExitNoResult, "",
		shownPromotion+"ruralz rollout approve: promotion "+promotionID+" delivers "+current+", not "+old+" of --digest: a newer change may have replaced it\n")
	if got := posts(c); len(got) != 0 {
		t.Errorf("another digest: decisions %q", got)
	}
	run(t, Options{Prompt: totp}, c, "approve", "--env", "prod", "--digest", current, "--output", "json").want(t, "its digest", command.ExitOK, indented(t, queued), shownPromotion)
}

// TestApproveRevert shows a held revert and approves it.
func TestApproveRevert(t *testing.T) {
	c := resttest.New(t, map[string]http.HandlerFunc{
		getRollout:                           answers(aRollout(t, rolloutID, "pending", held(`[]`)...)),
		"POST /api/v1/rollouts/{id}/approve": resttest.StepUp(answers(aRollout(t, rolloutID, "pending", held(`[{"user":"ravi"}]`)...))),
	})
	p := person{answers: []string{resttest.TOTP}}
	r := run(t, p.options(), c, "approve", "--rollout", rolloutID)
	if r.code != command.ExitOK || r.stdout != "rollout "+rolloutID+" pending\n" {
		t.Errorf("exit %d, stdout %q", r.code, r.stdout)
	}
	for _, want := range []string{
		"rollout       " + rolloutID + "\n", "digest        " + current + "\n", "changes       impact routing, security, grants a Capability\n",
		"waiting       an approver decides, 0 of 1 approval, as it is held for older-target, security-impact\n",
	} {
		if !strings.Contains(r.stderr, want) {
			t.Errorf("stderr %q lacks %q", r.stderr, want)
		}
	}
	if got := posts(c); len(got) != 2 || got[1].Body != `{"digest":"`+current+`"}` {
		t.Errorf("decisions %q", got)
	}
}

// TestReject discards what a person sees once they said so, or what
// --digest names without asking, with its reason: a promotion that awaits
// approval, else one that is queued, or a held revert.
func TestReject(t *testing.T) {
	rejected := aPromotion(t, "rejected", `"reason":"rejected by ravi: too late today"`)
	one, queued := awaiting(t), aPromotion(t, "queued")
	const ask = "Reject promotion 01J9ZJ00000000000000000000 of rev-bbbbbbbbbbbb? [y/N] "
	shownQueued := strings.Split(shownPromotion, "retried by")[0] + "approvals     0 of 2 approvals\n"
	for _, tc := range []struct {
		name    string
		pages   map[string]string
		one     string
		person  person
		opts    func(*person) Options
		args    []string
		code    int
		stdout  string
		stderr  string
		prompts []string
		body    string
	}{
		{
			"asked",
			map[string]string{"awaiting-approval": one, "queued": queued},
			one,
			person{answers: []string{"Yes\n"}},
			(*person).options,
			[]string{"--reason", "too late today"},
			command.ExitOK, "promotion 01J9ZJ00000000000000000000 rejected: rejected by ravi: too late today\n", shownPromotion,
			[]string{ask},
			`{"digest":"` + current + `","reason":"too late today"}`,
		},
		{
			"queued, named",
			map[string]string{"queued": queued},
			queued,
			person{},
			func(*person) Options { return Options{} },
			[]string{"--digest", current},
			command.ExitOK, "promotion 01J9ZJ00000000000000000000 rejected: rejected by ravi: too late today\n", shownQueued, nil,
			`{"digest":"` + current + `"}`,
		},
		{
			"declined",
			map[string]string{"awaiting-approval": one},
			one,
			person{answers: []string{"\n"}},
			(*person).options, nil,
			command.ExitNoResult, "", shownPromotion + "ruralz rollout reject: promotion 01J9ZJ00000000000000000000 stays as it is\n",
			[]string{ask},
			"",
		},
		{
			"no answer",
			map[string]string{"awaiting-approval": one},
			one,
			person{},
			(*person).options, nil,
			command.ExitNoResult, "", shownPromotion + "ruralz rollout reject: EOF\n",
			[]string{ask},
			"",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := promotions(t, tc.pages, tc.one, "reject", answers(rejected))
			run(t, tc.opts(&tc.person), c, append([]string{"reject", "--env", "prod"}, tc.args...)...).want(t, tc.name, tc.code, tc.stdout, tc.stderr)
			if !slices.Equal(tc.person.prompts, tc.prompts) {
				t.Errorf("prompts %q, want %q", tc.person.prompts, tc.prompts)
			}
			got := posts(c)
			if tc.body == "" && len(got) != 0 || tc.body != "" && (len(got) != 1 || got[0].Body != tc.body) {
				t.Errorf("decisions %q, want %q", got, tc.body)
			}
		})
	}
}

// TestRejectRevert discards a held revert, whose record the API then holds
// no more: the output names it all the same.
func TestRejectRevert(t *testing.T) {
	c := resttest.New(t, map[string]http.HandlerFunc{
		getRollout:                          answers(aRollout(t, rolloutID, "pending", held(`[]`)...)),
		"POST /api/v1/rollouts/{id}/reject": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) },
	})
	args := []string{"reject", "--rollout", rolloutID, "--digest", current}
	if r := run(t, Options{}, c, args...); r.code != command.ExitOK || r.stdout != "rollout "+rolloutID+" rejected\n" {
		t.Errorf("text: exit %d, stdout %q", r.code, r.stdout)
	}
	want := "{\n  \"id\": \"" + rolloutID + "\",\n  \"cluster\": \"prod-eu\",\n  \"digest\": \"" + current + "\",\n  \"state\": \"rejected\"\n}\n"
	if r := run(t, Options{}, c, append(args, "--output", "json")...); r.code != command.ExitOK || r.stdout != want {
		t.Errorf("json: exit %d, stdout %q, want %q", r.code, r.stdout, want)
	}
}

// TestNothingToDecide exits 2 when nothing waits that a digest could name.
func TestNothingToDecide(t *testing.T) {
	definitions := aPromotion(t, "awaiting-approval", `"kind":"definitions"`, `"digest":null`)
	for _, tc := range []struct {
		name, verb string
		pages      map[string]string
		want       string
	}{
		{"approve", "approve", map[string]string{"queued": aPromotion(t, "queued")}, "no promotion to Environment prod awaits approval that this token may read"},
		{"reject", "reject", nil, "no promotion to Environment prod waits to start that this token may read"},
		{
			"definitions", "approve",
			map[string]string{"awaiting-approval": definitions},
			"promotion 01J9ZJ00000000000000000000 changes definitions of Environment prod and delivers no Revision, so no digest names what is decided: decide on it in Ruralz Console",
		},
	} {
		c := promotions(t, tc.pages, "{}", tc.verb, answers("{}"))
		run(t, Options{}, c, tc.verb, "--env", "prod", "--digest", current).want(t, tc.name, command.ExitNoResult, "", "ruralz rollout "+tc.verb+": "+tc.want+"\n")
	}
	c := resttest.New(t, map[string]http.HandlerFunc{getRollout: answers(aRollout(t, rolloutID, "paused", `"pausedFrom":"canary"`, `"pausedBy":"omar"`))})
	run(t, Options{}, c, "approve", "--rollout", rolloutID, "--digest", current).want(t, "no held revert", command.ExitNoResult, "",
		"ruralz rollout approve: rollout "+rolloutID+" is paused from canary by omar and awaits no approval\n")
}

// TestDecideRefused exits 2 with the refusal of the API, such as that of an
// author who approves their own change.
func TestDecideRefused(t *testing.T) {
	one := awaiting(t)
	c := promotions(t, map[string]string{"awaiting-approval": one}, one, "approve", resttest.Problem(http.StatusForbidden, "RZ-CP-007", "ana authored the change"))
	run(t, Options{}, c, "approve", "--env", "prod", "--digest", current).want(t, "separation of duties", command.ExitNoResult, "",
		shownPromotion+"ruralz rollout approve: RZ-CP-007: ana authored the change\n")
}

// TestDecideUsage refuses a command line that names no record, two, or one
// in another form, before any request.
func TestDecideUsage(t *testing.T) {
	c := resttest.New(t, nil)
	const one = "name the Environment whose promotion is meant with --env, or a held revert with --rollout"
	for _, verb := range []string{"approve", "reject"} {
		for _, tc := range []struct {
			name string
			args []string
			want string
		}{
			{"nothing", nil, one},
			{"both", []string{"--env", "prod", "--rollout", rolloutID}, one},
			{"no Rollout ID", []string{"--rollout", "prod-eu"}, "prod-eu is no Rollout ID, a ULID such as 01J9ZK3M7Q8R2T4V6X8Y0A1B2C: ruralz rollout status CLUSTER prints a Cluster's"},
			{"a short digest", []string{"--env", "prod", "--digest", "rev-bbbbbbbbbbbb"}, "--digest rev-bbbbbbbbbbbb: name the Revision by its full digest, sha256:<64 hex>, which no other Revision shares"},
		} {
			run(t, Options{}, c, append([]string{verb}, tc.args...)...).want(t, verb+": "+tc.name, command.ExitNoResult, "",
				"ruralz rollout "+verb+": "+tc.want+"\nRun 'ruralz rollout "+verb+" --help' for usage.\n")
		}
	}
}
