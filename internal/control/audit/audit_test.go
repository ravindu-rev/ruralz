// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package audit

import (
	"testing"
	"time"
)

// TestEncode writes canonical JSON in UTC and refuses an entry without an
// actor, action, time or known result.
func TestEncode(t *testing.T) {
	e := Entry{
		Time: time.Date(2027, 1, 2, 3, 4, 5, 0, time.FixedZone("x", 3600)), Actor: Actor{Kind: ActorSystem, Name: "r1"},
		Action: ActionConfigApplied, Target: "replica r1", Digests: []string{"sha256:ab"}, Result: ResultSuccess,
	}
	b, err := e.Encode()
	if err != nil {
		t.Fatal(err)
	}
	want := `{"action":"control.config.applied","actor":{"kind":"system","name":"r1"},"digests":["sha256:ab"],"result":"success","target":"replica r1","time":"2027-01-02T02:04:05Z"}`
	if string(b) != want {
		t.Errorf("Encode = %s, want %s", b, want)
	}
	for name, bad := range map[string]Entry{
		"no actor":  {Time: e.Time, Action: e.Action, Result: ResultSuccess},
		"no action": {Time: e.Time, Actor: e.Actor, Result: ResultSuccess},
		"no time":   {Actor: e.Actor, Action: e.Action, Result: ResultSuccess},
		"no result": {Time: e.Time, Actor: e.Actor, Action: e.Action},
		"a guess":   {Time: e.Time, Actor: e.Actor, Action: e.Action, Result: "maybe"},
	} {
		if _, err := bad.Encode(); err == nil {
			t.Errorf("%s: Encode passed", name)
		}
	}
}
