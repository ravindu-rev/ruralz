// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package telemetry

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// TestNewValidates checks the required options.
func TestNewValidates(t *testing.T) {
	cases := map[string]Options{
		"no stdout":  {Service: ServiceGateway, NodeID: testNodeID},
		"no node":    {Service: ServiceGateway, Stdout: io.Discard},
		"no service": {NodeID: testNodeID, Stdout: io.Discard},
	}
	for name, o := range cases {
		if r, err := New(o); err == nil {
			_ = r.Shutdown(context.Background())
			t.Errorf("%s: New succeeded", name)
		}
	}
}

// TestProcessLogsCarryTheFraming checks a process line: component, node_id,
// the active Revision once set, and redaction of a secret value.
func TestProcessLogsCarryTheFraming(t *testing.T) {
	r, out := newRuntime(t, nil)
	r.Logger("loader").Info("before activation")
	r.SetActiveRevision("rev-0123456789ab")
	r.Logger("loader").Info("activated", slog.Any("token", secret.NewValue([]byte("s3cret"))))
	r.Logger("loader").Debug("below the level")
	flushLogs(t, r)
	lines := out.lines(t)
	if len(lines) != 2 {
		t.Fatalf("lines = %v, want 2", lines)
	}
	for _, l := range lines {
		if l["component"] != "loader" || l["node_id"] != testNodeID {
			t.Errorf("line %v lacks component or node_id", l)
		}
	}
	if _, ok := lines[0]["revision"]; ok {
		t.Errorf("revision before activation: %v", lines[0])
	}
	if lines[1]["revision"] != "rev-0123456789ab" || lines[1]["token"] != "[REDACTED]" {
		t.Errorf("activated line = %v", lines[1])
	}
}

// TestLogCountersReachMetrics checks that the stream counters feed
// ruralz_telemetry_logs_total at collection.
func TestLogCountersReachMetrics(t *testing.T) {
	r, _ := newRuntime(t, nil)
	for range 3 {
		r.Logger("x").Warn("w")
	}
	rec := r.AccessLog().Acquire()
	rec.Method, rec.Path, rec.Status = "GET", "/", 200
	r.AccessLog().Submit(rec)
	set := scrapeAfter(t, r)
	if v := value(t, set, catalog.TelemetryLogsTotal, "stream", "process"); v < 3 {
		t.Errorf("process records = %v, want at least 3", v)
	}
	if v := value(t, set, catalog.TelemetryLogsTotal, "stream", "access"); v != 1 {
		t.Errorf("access records = %v, want 1", v)
	}
	for _, sink := range catalog.LogSinks() {
		for _, stream := range []string{"access", "process"} {
			for _, reason := range []string{"queue_full", "export_error"} {
				if v := value(t, set, catalog.TelemetryLogsDroppedTotal, "stream", stream, "sink", sink, "reason", reason); v != 0 {
					t.Errorf("%s %s %s drops = %v, want an exported 0", stream, sink, reason, v)
				}
			}
		}
	}
}

// TestRuntimeImplementsTheContracts checks the handles the data plane
// takes.
func TestRuntimeImplementsTheContracts(t *testing.T) {
	r, _ := newRuntime(t, nil)
	var (
		_ emit.Meter      = r.Meter()
		_ emit.Tracer     = r.Tracer()
		_ emit.AccessLog  = r.AccessLog()
		_ emit.NodeStatus = r
	)
	if r.ErrorLog("listener") == nil {
		t.Error("no ErrorLog handler")
	}
}

// TestShutdownIsFinal checks that Shutdown is idempotent and that Apply
// afterwards is refused.
func TestShutdownIsFinal(t *testing.T) {
	r, _ := newRuntime(t, nil)
	ctx := context.Background()
	if err := r.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := r.Shutdown(ctx); err != nil {
		t.Errorf("second Shutdown: %v", err)
	}
	if err := r.Apply(ctx, Settings{sampling: 0.5}); !errors.Is(err, ErrClosed) {
		t.Errorf("Apply after Shutdown = %v, want ErrClosed", err)
	}
}

// TestControlRuntimeExportsItsFamilies: Ruralz Control's runtime serves
// its own families and the shared ones on /metrics, none of a Node's, and
// keeps no degraded states.
func TestControlRuntimeExportsItsFamilies(t *testing.T) {
	r, _ := newRuntime(t, func(o *Options) { o.Service = ServiceControl })
	reloads, err := r.Meter().Counter(catalog.ControlConfigReloadsTotal, "refused")
	if err != nil {
		t.Fatal(err)
	}
	reloads.Add(0, 1)
	if err := r.Meter().SetInfo(catalog.ControlConfigInfo, "sha256:ab"); err != nil {
		t.Fatal(err)
	}
	r.SetDegraded(catalog.ReasonTelemetryExportFailing, "test", true)
	r.SetCleartextHops(catalog.HopTelemetry, 1)
	set := scrapeAfter(t, r)
	if got := value(t, set, catalog.ControlConfigReloadsTotal, "result", "refused"); got != 1 {
		t.Errorf("refused reloads = %v, want 1", got)
	}
	if got := value(t, set, catalog.ControlConfigInfo, "digest", "sha256:ab"); got != 1 {
		t.Errorf("config info = %v, want 1", got)
	}
	value(t, set, catalog.RuntimeGoroutines)
	body, _ := scrapeText(t, r, "")
	for _, absent := range []string{catalog.NodeDegradedInfo, catalog.SecurityCleartextHops, catalog.HTTPNodeResponsesTotal, catalog.StateCallsTotal} {
		if strings.Contains(body, absent) {
			t.Errorf("/metrics of Ruralz Control holds %s", absent)
		}
	}
}
