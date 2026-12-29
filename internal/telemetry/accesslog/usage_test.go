// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package accesslog

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Tests for the member ai of a record: the usage records of a request, one
// per model call (docs/architecture/10-observability.md "Usage in the access
// log").

// calls are the usage records of a request whose guardrail asked a moderation
// endpoint, whose Semantic Cache embedded it and found nothing, and whose
// first candidate failed. They have every member of an object, of an attempt
// and of a guardrail decision that a Node writes for a call.
func calls(t testing.TB) []usage.Record {
	t.Helper()
	cost, err := price.ParseCost("0.0071148")
	if err != nil {
		t.Fatal(err)
	}
	return []usage.Record{
		{Attempts: []usage.Attempt{{Provider: "openai-prod", Model: "omni-moderation-latest", Settlement: usage.SettlementReported}}},
		{Attempts: []usage.Attempt{{Provider: "openai-prod", Model: "text-embedding-3-small", Settlement: usage.SettlementReported, Usage: ai.Usage{Input: 9}}}},
		{
			Step: "answer", AIModel: "support-chat", Cache: usage.CacheMiss,
			Attempts: []usage.Attempt{
				{Candidate: "primary", Provider: "openai-prod", Model: "gpt-4.1-mini", Settlement: usage.SettlementFailed},
				{
					Candidate: "backup", Provider: "anthropic-prod", Model: "claude-sonnet-4-5", Settlement: usage.SettlementReported,
					Usage: ai.Usage{
						Input: 812, CacheRead: 4096, CacheWrite: 7, ExtendedCacheWrite: 5, Output: 230, Reasoning: 64, WebSearches: 2, WebFetches: 1,
					},
					Currency: "USD", PricingVersion: "2026-09-01", Cost: cost, Approximate: true,
				},
			},
			Guardrails: []usage.Guardrail{
				{Policy: "redact-pii", Phase: phase.OnRequestBody, Action: usage.GuardrailRedact, Detectors: []string{"card-number", "email"}},
				{Policy: "media", Phase: phase.OnRequestBody, Action: usage.GuardrailFlag},
			},
		},
	}
}

// TestAccessUsage: the member ai is the last of a line, holds what usage.Append
// writes for the calls, and reads back as they were; without a call there is
// none.
func TestAccessUsage(t *testing.T) {
	r := &emit.AccessRecord{}
	fullRecord(r)
	plain := encode(r)
	r.AI = calls(t)
	line := encode(r)
	if want := strings.TrimSuffix(plain, "}") + `,"ai":` + string(usage.Append(nil, calls(t))) + "}"; line != want {
		t.Fatalf("line\n%s\nwant\n%s", line, want)
	}
	names := keys(t, line)
	if names[len(names)-1] != "ai" || slices.Contains(keys(t, plain), "ai") {
		t.Errorf("members %v, and without a call %v; want ai last, and none", names, keys(t, plain))
	}
	_, list, _ := strings.Cut(line, `,"ai":`)
	got, err := usage.Decode([]byte(strings.TrimSuffix(list, "}")))
	if err != nil || !reflect.DeepEqual(got, calls(t)) {
		t.Errorf("the line holds %+v, %v; want %+v", got, err, calls(t))
	}
}

// TestUsageBesideTheRecordCap: usage records take nothing of the 4 KiB that
// the strings of a record share, and are whole in a record whose strings take
// all of them.
func TestUsageBesideTheRecordCap(t *testing.T) {
	r := &emit.AccessRecord{Route: strings.Repeat("r", 2*MaxRecordBytes), AI: calls(t)}
	line := encode(r)
	m := object(t, line)
	if got := len(m["route"].(string)); got != MaxRecordBytes {
		t.Errorf("route has %d bytes, want the whole budget of %d", got, MaxRecordBytes)
	}
	if want := `,"ai":` + string(usage.Append(nil, calls(t))) + "}"; !strings.HasSuffix(line, want) {
		t.Errorf("line ends %s\nwant         %s", line[len(line)-len(want):], want)
	}
}

// TestUsageReservesItsSize: the queue counts the usage records of a record in
// the size it reserves until the line is written, and drops from stdout, not
// from the bridge, a record they make too large for its budget.
func TestUsageReservesItsSize(t *testing.T) {
	list := usage.Append(nil, calls(t))
	submit := func(w *Writer) {
		r := w.Acquire()
		r.Route = "chat"
		r.AI = calls(t)
		w.Submit(r)
	}
	size := int64(entryOverhead + len("chat") + len(list))
	w := New(Options{QueueBytes: size})
	submit(w)
	if got := w.bytes.Load(); got != size {
		t.Errorf("reserved %d, want %d", got, size)
	}
	if lines := drainLines(w, 0); len(lines) != 1 || !strings.Contains(lines[0], string(list)) {
		t.Errorf("lines = %q", lines)
	}
	if got := w.bytes.Load(); got != 0 {
		t.Errorf("reserved %d after the write", got)
	}

	b := &holdingBridge{}
	w = New(Options{QueueBytes: size - 1})
	submit(w)
	w.SetBridge(b)
	submit(w)
	if st := w.Stats(); st != (Stats{Produced: 2, QueueFull: 2}) || w.Pending() != 0 || w.bytes.Load() != 0 {
		t.Errorf("stats = %+v, %d pending, %d reserved; want both dropped from stdout", st, w.Pending(), w.bytes.Load())
	}
	if b.held() != 1 {
		t.Fatalf("bridged %d records, want 1", b.held())
	}
	p := b.records()[0]
	if p.Size() != size || !strings.Contains(string(p.AppendLine(nil)), string(list)) {
		t.Errorf("the bridge got %d bytes, want %d with the usage records", p.Size(), size)
	}
	b.releaseAll()
}

// TestUsageLeavesThePool: an entry goes back to the pool without the usage
// records of its request, with their buffer unless it is large, and the record
// without the list of its caller.
func TestUsageLeavesThePool(t *testing.T) {
	w := New(Options{})
	r := w.Acquire()
	r.AI = calls(t)
	w.Submit(r)
	if r.AI != nil {
		t.Errorf("the submitted record keeps %+v", r.AI)
	}
	e := <-w.q
	w.release(e)
	if len(e.usage) != 0 || cap(e.usage) == 0 {
		t.Errorf("a pooled entry has %d of %d bytes, want an empty buffer", len(e.usage), cap(e.usage))
	}
	e.fill(&emit.AccessRecord{Route: "orders"})
	if line := string(e.appendLine(nil, nil)); strings.Contains(line, `"ai"`) {
		t.Errorf("the line of a request without a call: %s", line)
	}

	r = &emit.AccessRecord{}
	for range 16 {
		r.AI = append(r.AI, calls(t)...)
	}
	e.reset()
	e.fill(r)
	if cap(e.usage) <= keptUsageBytes {
		t.Fatalf("%d bytes of usage records, want more than %d", cap(e.usage), keptUsageBytes)
	}
	if e.reset(); e.usage != nil {
		t.Errorf("a pooled entry keeps a buffer of %d bytes", cap(e.usage))
	}
}
