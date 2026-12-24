// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"net/http"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient/resttest"
)

// TestOperate acts on a Rollout and prints where it stands, or the Rollout
// as it was answered.
func TestOperate(t *testing.T) {
	for _, tc := range []struct {
		verb, state string
		more        []string
		want        string
	}{
		{"pause", "paused", []string{`"pausedFrom":"canary"`, `"pausedBy":"omar"`}, "paused from canary by omar"},
		{"resume", "canary", nil, "canary"},
		{
			"rollback", "progressing",
			[]string{`"revert":{"at":"2026-06-01T10:06:00Z","by":"omar"}`},
			"progressing, returning to rev-aaaaaaaaaaaa for omar",
		},
	} {
		t.Run(tc.verb, func(t *testing.T) {
			answer := aRollout(t, rolloutID, tc.state, tc.more...)
			c := resttest.New(t, map[string]http.HandlerFunc{"POST /api/v1/rollouts/{id}/" + tc.verb: answers(answer)})
			run(t, Options{}, c, tc.verb, rolloutID).want(t, "text", command.ExitOK, "rollout "+rolloutID+" "+tc.want+"\n", "")
			run(t, Options{}, c, tc.verb, rolloutID, "--output", "json").want(t, "json", command.ExitOK, indented(t, answer), "")
			line := "POST /api/v1/rollouts/" + rolloutID + "/" + tc.verb
			if got := c.Lines(); !slices.Equal(got, []string{line, line}) {
				t.Errorf("requests %q, want %q twice", got, line)
			}
		})
	}
}

// TestOperateRefused exits 2 for what is no Rollout ID, before any request,
// and for a refusal of the API.
func TestOperateRefused(t *testing.T) {
	for _, verb := range []string{"pause", "resume", "rollback"} {
		c := resttest.New(t, map[string]http.HandlerFunc{
			"POST /api/v1/rollouts/{id}/" + verb: resttest.Problem(http.StatusConflict, "RZ-CP-008", "rollout is complete"),
		})
		name := "ruralz rollout " + verb
		run(t, Options{}, c, verb, "prod-eu").want(t, verb+" of a Cluster", command.ExitNoResult, "",
			name+": prod-eu is no Rollout ID, a ULID such as 01J9ZK3M7Q8R2T4V6X8Y0A1B2C: ruralz rollout status CLUSTER prints a Cluster's\nRun '"+name+" --help' for usage.\n")
		if got := c.Lines(); len(got) != 0 {
			t.Errorf("%s of a Cluster asked %q", verb, got)
		}
		run(t, Options{}, c, verb, rolloutID).want(t, verb+" refused", command.ExitNoResult, "", name+": RZ-CP-008: rollout is complete\n")
	}
}
