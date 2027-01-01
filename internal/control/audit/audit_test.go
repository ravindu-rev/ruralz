// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package audit

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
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

// TestActionRegistry: the action registry is the Compliance table of
// the security document, and holds every action this package names.
func TestActionRegistry(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "architecture", "08-security-and-identity.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	start := strings.Index(doc, "## Compliance")
	end := strings.Index(doc[start:], "\n## ")
	if start < 0 || end < 0 {
		t.Fatal("no Compliance section")
	}
	var documented []string
	for _, line := range strings.Split(doc[start:start+end], "\n") {
		if !strings.HasPrefix(line, "| `") {
			continue
		}
		first := strings.SplitN(line, "|", 3)[1]
		for _, part := range strings.Split(first, ",") {
			documented = append(documented, strings.Trim(strings.TrimSpace(part), "`"))
		}
	}
	registry := catalog.ControlAuditActions()
	slices.Sort(documented)
	sorted := slices.Sorted(slices.Values(registry))
	if !slices.Equal(documented, sorted) {
		t.Errorf("Compliance table %v, registry %v", documented, sorted)
	}
	for _, a := range []string{
		ActionConfigApplied, ActionCACreated, ActionReplicaJoined, ActionReplicaChanged, ActionTrustPolicyChanged, ActionFinalized, ActionJoinTokenIssued,
		ActionReplicaRemoved, ActionLeadershipTransferred, ActionSessionCreated, ActionSessionFailed, ActionSessionRevoked,
		ActionTokenCreated, ActionUserChanged, ActionBindingChanged, ActionBackupCreated, ActionRestored, ActionConfirmed,
		ActionSourceChanged, ActionCRDChanged, ActionDefinitionChanged, ActionRevisionRecorded, ActionRevisionPushed,
		ActionRevisionRejected, ActionRevisionTombstoned, ActionWritebackSubmitted, ActionRolloutChanged, ActionNodeTokenIssued,
		ActionNodeEnrolled, ActionNodeRevoked, ActionNodeQuarantined, ActionNodeRedelivered, ActionCredentialRevoked,
		ActionSignatureFailed,
	} {
		if !slices.Contains(registry, a) {
			t.Errorf("action %s is not in the registry", a)
		}
	}
}

// TestSegment encodes a gapless segment canonically and refuses a gap.
func TestSegment(t *testing.T) {
	at := time.Date(2027, 1, 4, 0, 0, 0, 0, time.FixedZone("x", 3600))
	s := Segment{FirstSeq: 3, LastSeq: 4, Entries: []SealedEntry{{Seq: 3, Index: 9, At: at, Data: json.RawMessage(`{"a":1}`)}, {Seq: 4, Index: 9, At: at, Data: json.RawMessage(`{"b":2}`)}}}
	b, err := EncodeSegment(s)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeSegment(b)
	if err != nil || got.FirstSeq != 3 || len(got.Entries) != 2 || !got.Entries[0].At.Equal(at) || got.Entries[0].At.Location() != time.UTC {
		t.Errorf("DecodeSegment = %+v, %v", got, err)
	}
	s.Entries[1].Seq = 5
	if _, err := EncodeSegment(s); err == nil {
		t.Error("a segment with a gap was encoded")
	}
}
