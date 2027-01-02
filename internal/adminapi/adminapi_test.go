// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package adminapi

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// Tests for the JSON goldens of the admin wire shapes (/readyz,
// /debug/snapshots, /test/messages and /tap events with their member order),
// plus the {"dropped":N} notice and the "readers ignore unknown members" rule.

func golden(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name)) //nolint:gosec // G304: the test reads its own golden files.
	if err != nil {
		t.Fatal(err)
	}
	return bytes.TrimSuffix(b, []byte("\n"))
}

func ptr(s string) *string { return &s }

func count(n int64) *int64 { return &n }

func TestGoldens(t *testing.T) {
	tests := []struct {
		file string
		v    any
	}{
		{"readyz-ready.json", Readyz{Status: "ready", Revision: "rev-162af81f5de4"}},
		{"readyz-not-ready.json", Readyz{Status: "not_ready", Reasons: []ReadyReason{
			{Reason: ReasonNoRevision},
			{Reason: ReasonSecretsUnresolved, Code: "RZ-CFG-026", Detail: "file:/run/secrets/tls.pem is unreadable"},
			{Reason: ReasonListenersUnbound, Code: "RZ-CFG-039"},
			{Reason: ReasonDraining},
		}}},
		{"tap-event.json", TapEvent{
			Time: "2026-09-26T12:00:00.123Z", TraceID: "0af7651916cd43dd8448eb211c80319c", Listener: "public",
			Protocol: "http2", Route: "orders", Method: "GET", Host: "api.example", Path: "/orders/7",
			Status: 429, Code: "RZ-RL-002", DurationMs: 1.25, RequestBytes: 0, ResponseBytes: 121,
			Upstream: "inventory", Endpoint: "10.0.0.7:8080", Consumer: "acme",
			RequestHeaders:  map[string][]string{"authorization": {"[REDACTED]"}, "accept": {"application/json"}},
			ResponseHeaders: map[string][]string{"retry-after": {"1"}},
		}},
		{"tap-event-sparse.json", TapEvent{
			Time: "2026-09-26T12:00:01Z", TraceID: "4bf92f3577b34da6a3ce929d0e0e4736", Listener: "public",
			Protocol: "http1", Route: "_unmatched", Method: "POST", Host: "api.example", Path: "/nowhere",
			Status: 404, DurationMs: 0.05, RequestBytes: 12, ResponseBytes: 110,
		}},
		{"tap-event-session.json", TapEvent{
			Time: "2026-09-26T12:00:02Z", TraceID: "4bf92f3577b34da6a3ce929d0e0e4736", Listener: "public",
			Protocol: "sse", Route: "prices", Method: "GET", Host: "api.example", Path: "/prices",
			Status: 200, DurationMs: 61000, ResponseBytes: 4096, MessagesIn: new(int64), MessagesOut: count(128),
			Upstream: "quotes", Endpoint: "10.0.0.9:8080",
		}},
		{"tap-event-model.json", TapEvent{
			Time: "2026-09-26T12:00:03Z", TraceID: "4bf92f3577b34da6a3ce929d0e0e4736", Listener: "public",
			Protocol: "http2", Route: "support-chat", Method: "POST", Host: "api.example", Path: "/v1/chat/completions",
			Status: 200, DurationMs: 1840.5, RequestBytes: 96, ResponseBytes: 512, InputTokens: count(812), OutputTokens: new(int64),
			Upstream: "llm", Endpoint: "api.openai.com:443",
		}},
		{"tap-dropped.json", TapDropped{Dropped: 3}},
		{"snapshots.json", Snapshots{
			Snapshots: []SnapshotInfo{
				{
					State: StateActive, Revision: "rev-68f782530463",
					Digest: "sha256:68f782530463d5c1f0e2b9a7c4d8e6f1a3b5c7d9e0f2a4b6c8d0e2f4a6b8c0d2",
					Pins:   12, ActivatedAt: "2026-09-26T12:00:00Z",
				},
				{
					State: StateRetired, Revision: "rev-162af81f5de4",
					Digest: "sha256:162af81f5de482d540e09cf25205ffe39b705fd2dcf5eca88eb42e92b098a85e",
					Pins:   1, ActivatedAt: "2026-09-26T11:00:00Z", RetiredAt: "2026-09-26T12:00:00Z", GraceEndsAt: "2026-09-26T12:00:30Z",
				},
			},
			Pending:       ptr("sha256:0e1f2d3c4b5a69788796a5b4c3d2e1f00f1e2d3c4b5a69788796a5b4c3d2e1f0"),
			LastKnownGood: ptr("sha256:68f782530463d5c1f0e2b9a7c4d8e6f1a3b5c7d9e0f2a4b6c8d0e2f4a6b8c0d2"),
			LastRejected: &Rejection{
				Digest: ptr("sha256:9a8b7c6d5e4f30211203f4e5d6c7b8a99a8b7c6d5e4f30211203f4e5d6c7b8a9"),
				Code:   "RZ-CFG-026", Message: "env:RURALZ_SECRET_REDIS_URL: environment variable is not set",
				At: "2026-09-26T12:05:00Z", RetryAt: ptr("2026-09-26T12:05:01.5Z"),
			},
		}},
		{"snapshots-no-pending.json", Snapshots{Snapshots: []SnapshotInfo{}}},
		// A load that failed before it had a digest, such as a parse
		// failure: lastRejected.digest is null.
		{"snapshots-rejected-parse.json", Snapshots{Snapshots: []SnapshotInfo{}, LastRejected: &Rejection{
			Code: "RZ-CFG-001", Message: "the document is not valid YAML", At: "2026-09-26T12:05:00.25Z",
		}}},
		{"test-message.json", TestMessage{
			Source: "orders", Topic: "shop.orders", Key: []byte("42"), Value: []byte{0xff, 0x00},
			Headers: []TestHeader{{Name: "ce-type", Value: []byte("order.created")}, {Name: "empty", Value: []byte{}}},
			Time:    time.Date(2027, 1, 31, 8, 0, 0, 250e6, time.UTC),
		}},
		{"test-message-mqtt.json", TestMessage{Source: "alarms", Topic: "sensors/7", Value: []byte{}, ContentType: "application/cbor"}},
		// A record of Kafka with neither key nor value.
		{"test-message-null.json", TestMessage{Source: "orders", Topic: "shop.orders"}},
		{"test-outcome-waits.json", TestOutcome{Attempts: 1, Status: 503, Code: "RZ-UP-004"}},
		{"test-outcome-held.json", TestOutcome{Attempts: 1, Status: 400, Held: true, LetterCode: "RZ-RT-004"}},
		{"test-outcome-pause.json", TestOutcome{
			Attempts: 1, Status: 400, LetterCode: "RZ-RT-015", LetterDetail: "messaging.topicExpression: the expression failed", Result: TestPause,
		}},
		{"test-outcome-dead-letter.json", TestOutcome{Attempts: 5, Status: 500, Result: TestDeadLetter, DeadLetter: &TestLetter{
			Upstream: "rejected", Topic: "shop.orders.dead", Key: []byte("42"), Value: []byte{0xff, 0x00},
			Headers: []TestHeader{{Name: "ruralz-dead-letter-source", Value: []byte("orders")}},
		}}},
		// Without an attempt, a key, a value or a header.
		{"test-outcome-dead-letter-null.json", TestOutcome{Code: "RZ-RT-003", Result: TestDeadLetter, DeadLetter: &TestLetter{Upstream: "rejected", Topic: "dead"}}},
	}
	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			got, err := json.Marshal(tt.v)
			if err != nil {
				t.Fatal(err)
			}
			want := golden(t, tt.file)
			if !bytes.Equal(got, want) {
				t.Fatalf("json.Marshal =\n%s\nwant\n%s", got, want)
			}
			// Decoding the golden gives back the value.
			back := reflect.New(reflect.TypeOf(tt.v))
			if err := json.Unmarshal(want, back.Interface()); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(back.Elem().Interface(), tt.v) {
				t.Fatalf("round trip = %+v, want %+v", back.Elem().Interface(), tt.v)
			}
		})
	}
}

func TestTapEventMemberOrder(t *testing.T) {
	// The /tap event member order; optional members are omitted when empty.
	full := golden(t, "tap-event.json")
	dec := json.NewDecoder(bytes.NewReader(full))
	if _, err := dec.Token(); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k.(string))
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{
		"time", "traceId", "listener", "protocol", "route", "method", "host", "path", "status", "code",
		"durationMs", "requestBytes", "responseBytes", "upstream", "endpoint", "consumer", "requestHeaders", "responseHeaders",
	}
	if !reflect.DeepEqual(keys, want) {
		t.Fatalf("members %v, want %v", keys, want)
	}
}

func TestSnapshotsPendingNull(t *testing.T) {
	// pending, lastKnownGood and lastRejected are always present: a
	// digest, or a rejection, or null.
	b, err := json.Marshal(Snapshots{Snapshots: []SnapshotInfo{{State: StateEnding, Revision: "rev-a", Digest: "sha256:a", ActivatedAt: "t"}}})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if string(m["pending"]) != "null" || string(m["lastKnownGood"]) != "null" || string(m["lastRejected"]) != "null" {
		t.Fatalf("pending %s, lastKnownGood %s, lastRejected %s; want null", m["pending"], m["lastKnownGood"], m["lastRejected"])
	}
	var s Snapshots
	if err := json.Unmarshal(b, &s); err != nil || s.Pending != nil || s.LastKnownGood != nil || s.LastRejected != nil {
		t.Fatalf("decoded %+v, %v", s, err)
	}
	// A zero pins count is still written.
	var info map[string]json.RawMessage
	if err := json.Unmarshal(mustIndex(t, m["snapshots"]), &info); err != nil {
		t.Fatal(err)
	}
	if string(info["pins"]) != "0" {
		t.Fatalf("pins = %s, want 0", info["pins"])
	}
	if _, ok := info["retiredAt"]; ok {
		t.Fatal("empty retiredAt was written")
	}
}

func TestRejectionMembers(t *testing.T) {
	// lastRejected is {"digest","code","message","at","retryAt"}, in that
	// order, every member always present: the digest is null when the load
	// failed before one, and retryAt when the Node does not try it again.
	b, err := json.Marshal(Rejection{Code: "RZ-CFG-005", Message: "not one of the values", At: "2026-09-26T12:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"digest":null,"code":"RZ-CFG-005","message":"not one of the values","at":"2026-09-26T12:00:00Z","retryAt":null}`; string(b) != want {
		t.Fatalf("json.Marshal(Rejection) = %s, want %s", b, want)
	}
}

func mustIndex(t *testing.T, arr json.RawMessage) []byte {
	t.Helper()
	var items []json.RawMessage
	if err := json.Unmarshal(arr, &items); err != nil || len(items) == 0 {
		t.Fatalf("snapshots = %s, %v", arr, err)
	}
	return items[0]
}

func TestReadersIgnoreUnknownMembers(t *testing.T) {
	// Shapes are versioned surfaces: members are only added.
	var r Readyz
	if err := json.Unmarshal([]byte(`{"status":"ready","revision":"rev-1","since":"2026-09-26T12:00:00Z","extra":{"a":1}}`), &r); err != nil {
		t.Fatal(err)
	}
	if r.Status != "ready" || r.Revision != "rev-1" {
		t.Fatalf("Readyz = %+v", r)
	}
	var e TapEvent
	if err := json.Unmarshal([]byte(`{"status":200,"route":"r","newMember":[1,2]}`), &e); err != nil || e.Status != 200 || e.Route != "r" {
		t.Fatalf("TapEvent = %+v, %v", e, err)
	}
}

func TestConstants(t *testing.T) {
	// Readiness reasons and snapshot states.
	got := []string{
		ReasonNoRevision, ReasonSecretsUnresolved, ReasonListenersUnbound, ReasonDraining,
		StateActive, StateRetired, StateClosing, StateEnding,
	}
	want := []string{
		"no_revision", "secrets_unresolved", "listeners_unbound", "draining",
		"active", "retired", "closing", "ending",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("constants %v, want %v", got, want)
	}
}
