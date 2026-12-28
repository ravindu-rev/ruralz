// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"bytes"
	"context"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/otlpsink"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// nodeLogs submits records to the telemetry of a Node and returns what it
// writes: its standard output, and the log records that a collector got from
// it, as the lines of OTLP JSON that the Collector's file exporter writes.
func nodeLogs(t *testing.T, records ...emit.AccessRecord) (stdout, exported string) {
	t.Helper()
	sink, err := otlpsink.Start(t.Context(), otlpsink.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sink.Close() }()
	var out bytes.Buffer
	r, err := telemetry.New(telemetry.Options{
		Service: telemetry.ServiceGateway, NodeID: "01JABCDEFGHJKMNPQRSTVWXYZ0", Version: "0.0.0-test", Stdout: &out, Level: slog.LevelInfo,
		Clock: clocktest.New(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)),
	})
	if err != nil {
		t.Fatal(err)
	}
	settings, err := telemetry.CompileSettings(&v1alpha1.Telemetry{OTLP: &v1alpha1.OTLP{Endpoint: "http://" + sink.Addr()}}, nil)
	if err == nil {
		err = r.Apply(t.Context(), settings)
	}
	if err != nil {
		t.Fatal(err)
	}
	r.Logger("loader").Info("activated")
	for i := range records {
		rec := r.AccessLog().Acquire()
		*rec = records[i]
		r.AccessLog().Submit(rec)
	}
	// The end of the Node writes and exports what is queued. Only a hang
	// reaches the bound.
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if err := r.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	var lines strings.Builder
	for _, req := range sink.Requests() {
		if req.Logs == nil {
			continue
		}
		line, err := protojson.Marshal(req.Logs)
		if err != nil {
			t.Fatal(err)
		}
		lines.Write(append(line, '\n'))
	}
	return out.String(), lines.String()
}

// TestReadWhatANodeWrites: the usage records of a request, with every member
// they can have, are the same in the line that a Node writes to standard output
// and in the log record that it exports, and ruralz ai cost reads both.
func TestReadWhatANodeWrites(t *testing.T) {
	calls := []usage.Record{
		{Attempts: []usage.Attempt{{Provider: "openai-prod", Model: "omni-moderation-latest", Settlement: usage.SettlementReported}}},
		{
			Step: "answer", AIModel: "support-chat", Cache: usage.CacheMiss,
			Attempts: []usage.Attempt{
				{Candidate: "backup", Provider: "openai-prod", Model: "gpt-4.1-mini", Settlement: usage.SettlementFailed},
				{Candidate: "eu", Provider: "mistral-eu", Model: "mistral-small-latest", Settlement: usage.SettlementInterrupted, Usage: ai.Usage{Input: 700}},
				{
					Candidate: "primary", Provider: "anthropic-prod", Model: "claude-sonnet-4-5", Settlement: usage.SettlementReported,
					Usage:    ai.Usage{Input: 1000, CacheRead: 5000, CacheWrite: 100, ExtendedCacheWrite: 10, Output: 300, Reasoning: 50, WebSearches: 2, WebFetches: 1},
					Currency: "USD", PricingVersion: "2026-09-01", Cost: cost(t, "0.029435"), Approximate: true,
				},
			},
			Guardrails: []usage.Guardrail{
				{Policy: "redact-pii", Phase: phase.OnRequestBody, Action: usage.GuardrailRedact, Detectors: []string{"card-number", "email"}},
				{Policy: "media", Phase: phase.OnRequestBody, Action: usage.GuardrailFlag},
			},
		},
	}
	// More attempts than fit, which the record adds up.
	var many usage.Record
	for range 40 {
		many.Attempts = append(many.Attempts, call(t, 100, 10, "0.00045").Attempts...)
	}
	request := emit.AccessRecord{
		Start: time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC), Route: "chat", Method: "POST", Path: "/v1/chat/completions",
		Status: 200, Consumer: "acme", Tier: "gold", Sampled: true,
	}
	with := func(calls ...usage.Record) emit.AccessRecord {
		r := request
		r.AI = calls
		return r
	}
	stdout, exported := nodeLogs(t, with(calls...), request, with(many))
	fits, err := usage.Decode(usage.Append(nil, []usage.Record{many}))
	if err != nil || len(fits[0].Truncated) == 0 {
		t.Fatalf("Decode = %+v, %v; want attempts added up", fits, err)
	}
	want := []accessRecord{
		{consumer: "acme", tier: "gold", route: "chat", calls: calls},
		{consumer: "acme", tier: "gold", route: "chat", calls: fits},
	}
	for form, log := range map[string]string{"standard output": stdout, "OTLP": exported} {
		records, read := readAll(t, strings.NewReader(log))
		if read.damaged != 0 || read.skipped == 0 {
			t.Errorf("%s: %d damaged (%v) and %d skipped, want none and the process records", form, read.damaged, read.first, read.skipped)
		}
		if !reflect.DeepEqual(records, want) {
			t.Errorf("%s holds\n%+v\nwant\n%+v\nin\n%s", form, records, want, log)
		}
	}
}
