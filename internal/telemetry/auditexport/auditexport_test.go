// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package auditexport

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"

	"github.com/ravindu-rev/ruralz/internal/testkit/otlpsink"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// sink starts a TLS sink and returns it with its CA file.
func sink(t *testing.T) (*otlpsink.Sink, string) {
	t.Helper()
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Server("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	serverTLS, err := leaf.ServerTLS(nil)
	if err != nil {
		t.Fatal(err)
	}
	s, err := otlpsink.Start(t.Context(), otlpsink.Config{TLS: serverTLS})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	caFile := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(caFile, ca.CertPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return s, caFile
}

// records are two audit entries.
func records() []Record {
	at := time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC)
	return []Record{
		{Seq: 7, Index: 41, At: at, Action: "control.config.applied", Result: "success", Data: []byte(`{"action":"control.config.applied"}`)},
		{Seq: 8, Index: 42, At: at.Add(time.Second), Action: "session.failed", Result: "failure", Data: []byte(`{"action":"session.failed"}`)},
	}
}

// TestExport sends one log record per entry, its body the entry and its
// attributes the sequence, index, action and result.
func TestExport(t *testing.T) {
	s, caFile := sink(t)
	e, err := New(Options{Endpoint: "https://" + s.Addr(), CAFile: caFile, ServerID: "01JR", Version: "0.2.0"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = e.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := e.Export(ctx, records()); err != nil {
		t.Fatal(err)
	}
	logs := s.Logs()
	if len(logs) != 2 {
		t.Fatalf("the sink holds %d records, want 2", len(logs))
	}
	r := logs[0]
	if body := r.Body(); body != `{"action":"control.config.applied"}` {
		t.Errorf("body = %q", body)
	}
	if v, _ := otlpsink.Attr(r.Proto.GetAttributes(), AttrIndex); v.GetIntValue() != 41 {
		t.Errorf("index attribute = %v", v)
	}
	if v, _ := otlpsink.Attr(r.Proto.GetAttributes(), AttrAction); otlpsink.ValueString(v) != "control.config.applied" {
		t.Errorf("action attribute = %v", v)
	}
	reqs := s.Requests()
	if len(reqs) != 1 || reqs[0].Logs == nil {
		t.Fatalf("requests = %d", len(reqs))
	}
	if v, _ := otlpsink.ResourceAttr(reqs[0].Logs.GetResourceLogs()[0].GetResource(), "service.instance.id"); otlpsink.ValueString(v) != "01JR" {
		t.Errorf("service.instance.id = %v", v)
	}
	if err := e.Export(ctx, nil); err != nil {
		t.Errorf("an empty export = %v", err)
	}
}

// TestExportFailures: a partial success or a refusal is an error.
func TestExportFailures(t *testing.T) {
	s, caFile := sink(t)
	e, err := New(Options{Endpoint: "https://" + s.Addr(), CAFile: caFile})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = e.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := s.SetMode(otlpsink.Partial{Rejected: 1, Message: "one bad record"}); err != nil {
		t.Fatal(err)
	}
	if err := e.Export(ctx, records()); err == nil || !strings.Contains(err.Error(), "rejected 1 of 2") {
		t.Errorf("a partial success = %v, want an error", err)
	}
	if err := s.SetMode(otlpsink.Reject{Code: codes.Unavailable}); err != nil {
		t.Fatal(err)
	}
	if err := e.Export(ctx, records()); err == nil {
		t.Error("a refusal passed")
	}
}

// TestNewRefuses a cleartext endpoint and an unreadable CA file.
func TestNewRefuses(t *testing.T) {
	for name, o := range map[string]Options{
		"cleartext":    {Endpoint: "http://sink:4317"},
		"no URL":       {Endpoint: "sink:4317"},
		"a missing CA": {Endpoint: "https://sink:4317", CAFile: filepath.Join(t.TempDir(), "absent")},
	} {
		if _, err := New(o); err == nil {
			t.Errorf("%s: New passed", name)
		}
	}
}
