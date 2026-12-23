// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient/resttest"
)

// TestStart starts a revert with step-up and prints its Rollout's ID, or
// the Rollout as it was answered.
func TestStart(t *testing.T) {
	c := resttest.New(t, map[string]http.HandlerFunc{
		"POST /api/v1/rollouts": resttest.StepUp(resttest.JSON(http.StatusCreated, `{"id":"`+rolloutID+`","state":"pending"}`)),
	})
	args := []string{"start", "--cluster", "prod-eu", "--revision", old}
	run(t, Options{Prompt: totp}, c, args...).want(t, "text", command.ExitOK, rolloutID+"\n", "")
	run(t, Options{Prompt: totp}, c, append(args, "--output", "json")...).want(t, "json", command.ExitOK,
		"{\n  \"id\": \""+rolloutID+"\",\n  \"state\": \"pending\"\n}\n", "")
	for _, r := range posts(c) {
		if want := `{"cluster":"prod-eu","digest":"` + old + `"}`; r.Line != "POST /api/v1/rollouts" || r.Body != want {
			t.Errorf("request %s %s, want POST /api/v1/rollouts %s", r.Line, r.Body, want)
		}
	}
}

// TestStartHeld prints the ID of a revert that waits for an approval, why
// it waits, and exits 3, with the problem document under --output json.
func TestStartHeld(t *testing.T) {
	c := resttest.New(t, map[string]http.HandlerFunc{
		"POST /api/v1/rollouts": resttest.ProblemWith(http.StatusConflict, "RZ-CP-006", "the revert needs an approval: older-target", `"rollout":"`+rolloutID+`"`),
	})
	args := []string{"start", "--cluster", "prod-eu", "--revision", old}
	const why = "ruralz rollout start: RZ-CP-006: the revert needs an approval: older-target\n"
	run(t, Options{}, c, args...).want(t, "text", command.ExitWaiting, rolloutID+"\n", why)
	run(t, Options{}, c, append(args, "--output", "json")...).want(t, "json", command.ExitWaiting,
		`{"title":"Conflict","status":409,"code":"RZ-CP-006","requestId":"r1","detail":"the revert needs an approval: older-target","rollout":"`+rolloutID+`"}`+"\n", why)
}

// TestStartRefused exits 2 for every other refusal and prints no ID.
func TestStartRefused(t *testing.T) {
	args := []string{"start", "--cluster", "prod-eu", "--revision", old}
	active := resttest.New(t, map[string]http.HandlerFunc{
		"POST /api/v1/rollouts": resttest.Problem(http.StatusConflict, "RZ-CP-009", "Cluster prod-eu has an active Rollout"),
	})
	run(t, Options{}, active, args...).want(t, "active Rollout", command.ExitNoResult, "",
		"ruralz rollout start: RZ-CP-009: Cluster prod-eu has an active Rollout\n")
	stepUp := resttest.New(t, map[string]http.HandlerFunc{"POST /api/v1/rollouts": resttest.StepUp(answers("{}"))})
	nobody := person{}
	r := run(t, nobody.options(), stepUp, args...)
	if r.code != command.ExitNoResult || r.stdout != "" || !strings.Contains(r.stderr, "needs step-up TOTP") {
		t.Errorf("without a TOTP code: exit %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
}

// TestStartUsage refuses a command line that does not name the Cluster and
// the Revision's full digest, before any request.
func TestStartUsage(t *testing.T) {
	c := resttest.New(t, nil)
	const both = "name the Cluster with --cluster and the Revision it returns to with --revision"
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"nothing", nil, both},
		{"no Revision", []string{"--cluster", "prod-eu"}, both},
		{"no Cluster", []string{"--revision", old}, both},
		{
			"a short digest",
			[]string{"--cluster", "prod-eu", "--revision", "rev-aaaaaaaaaaaa"},
			"--revision rev-aaaaaaaaaaaa: name the Revision by its full digest, sha256:<64 hex>, which no other Revision shares",
		},
	} {
		run(t, Options{}, c, append([]string{"start"}, tc.args...)...).want(t, tc.name, command.ExitNoResult, "",
			"ruralz rollout start: "+tc.want+"\nRun 'ruralz rollout start --help' for usage.\n")
	}
}
