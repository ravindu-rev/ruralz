// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package accesslog

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

var update = flag.Bool("update", false, "rewrite the golden files under testdata")

func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.MkdirAll("testdata", 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path) //nolint:gosec // G304: a fixed testdata path.
	if err != nil {
		t.Fatalf("%v (run with -update to create it)", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("output differs from %s:\ngot:\n%s\nwant:\n%s", path, got, want)
	}
}

// TestAccessGolden pins the access log encoder's golden bytes for a full
// record, a minimal one, a truncated one, an unmatched one, one of a
// request that called models and one of a message.
func TestAccessGolden(t *testing.T) {
	var buf bytes.Buffer
	full := &emit.AccessRecord{}
	fullRecord(full)
	buf.WriteString(encode(full) + "\n")

	minimal := &emit.AccessRecord{
		Start: time.Date(2026, 9, 26, 0, 0, 0, 0, time.UTC), Revision: "rev-4f2a9c01b7de",
		Listener: "public", Protocol: "http1", Route: "health", Method: "GET", Host: "gw.local",
		Path: "/healthz", Status: 200, Duration: 250 * time.Microsecond, ClientAddress: "192.0.2.10",
	}
	buf.WriteString(encode(minimal) + "\n")

	cut := &emit.AccessRecord{}
	fullRecord(cut)
	cut.Host = strings.Repeat("h", 300)
	cut.Path = "/" + strings.Repeat("p", 1100) + "?q=never"
	cut.UserAgent = strings.Repeat("u", 257)
	cut.GatewayDurationSkipped = true
	cut.TLSVersion = ""
	buf.WriteString(encode(cut) + "\n")

	unmatched := &emit.AccessRecord{
		Start: time.Date(2026, 9, 26, 0, 0, 0, 1000, time.UTC), Revision: "rev-4f2a9c01b7de",
		Listener: "public", Protocol: "http1", Route: "_unmatched", Method: "POST", Host: "gw.local",
		Path: "/nope?token=secret", Status: 404, Code: "RZ-RT-001", ClientAddress: "2001:db8::1",
		UserAgent: "ua \"quoted\"\n\xff",
	}
	buf.WriteString(encode(unmatched) + "\n")

	model := &emit.AccessRecord{}
	fullRecord(model)
	model.AI = calls(t)
	buf.WriteString(encode(model) + "\n")

	message := &emit.AccessRecord{
		Start: time.Date(2026, 9, 26, 0, 0, 0, 0, time.UTC), Revision: "rev-4f2a9c01b7de",
		Listener: "orders-events", Protocol: "kafka", Route: "orders", Method: "POST", Path: "/orders.created",
		Status: 502, Duration: 250 * time.Microsecond, RequestBytes: 312, Upstream: "orders", Endpoint: "10.0.4.17:8080", Attempts: 1,
		MessagePosition: "orders.created/3/42", MessageAttempt: 2,
	}
	buf.WriteString(encode(message) + "\n")
	golden(t, "access.golden", buf.Bytes())
}

// TestAccessMessage: the record of a message of an event source says where the broker has
// it, unless that is an MQTT broker, and which attempt it is of. Any other record has
// neither member, as TestAccessFieldOrder and TestAccessOmissions show.
func TestAccessMessage(t *testing.T) {
	for _, tt := range []struct {
		name string
		in   emit.AccessRecord
		want string
	}{
		{"Kafka", emit.AccessRecord{MessagePosition: "orders.created/3/42", MessageAttempt: 2}, `"response_bytes":0,"message_position":"orders.created/3/42","message_attempt":2,"gateway_duration":`},
		{"MQTT", emit.AccessRecord{MessageAttempt: 1}, `"response_bytes":0,"message_attempt":1,"gateway_duration":`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			line := encode(&tt.in)
			if !strings.Contains(line, tt.want) {
				t.Errorf("line %s\nlacks %s", line, tt.want)
			}
			object(t, line)
		})
	}
	long := encode(&emit.AccessRecord{Route: strings.Repeat("r", MaxRecordBytes), MessagePosition: "orders.created/3/42", MessageAttempt: 1})
	if got := object(t, long); got["message_position"] != "" || fmt.Sprint(got["truncated"]) != "[message_position]" {
		t.Errorf("a position without room reads %v, with %v in truncated", got["message_position"], got["truncated"])
	}
}

// The members and their order for a full record.
func TestAccessFieldOrder(t *testing.T) {
	r := &emit.AccessRecord{}
	fullRecord(r)
	line := encode(r)
	want := []string{
		"time", "level", "msg", "trace_id", "span_id", "sampled", "node_id", "revision",
		"listener", "protocol", "route", "method", "host", "path", "status", "code",
		"duration", "request_bytes", "response_bytes", "gateway_duration", "upstream_duration",
		"state_store_duration", "client_address", "user_agent", "tls_version", "consumer", "tier",
		"auth_method", "upstream", "endpoint", "attempts", "short_circuit", "failure_modes", "cache",
	}
	if got := keys(t, line); !slices.Equal(got, want) {
		t.Fatalf("keys = %v\nwant   %v", got, want)
	}
	m := object(t, line)
	checks := map[string]any{
		"time": "2026-09-26T06:46:12.345678Z", "level": "INFO", "msg": "access",
		"trace_id": "4bf92f3577b34da6a3ce929d0e0e4736", "span_id": "00f067aa0ba902b7", "sampled": true,
		"node_id": testNode, "status": float64(429), "duration": 0.012345, "gateway_duration": 0.000143,
		"attempts": float64(2), "tls_version": "1.3",
	}
	for k, v := range checks {
		if m[k] != v {
			t.Errorf("%s = %#v, want %#v", k, m[k], v)
		}
	}
	if got := fmt.Sprint(m["short_circuit"]); got != "map[phase:onRequestHeaders policy:ratelimit-per-consumer]" {
		t.Errorf("short_circuit = %s", got)
	}
	if got := fmt.Sprint(m["failure_modes"]); got != "[map[mode:open phase:onRequestHeaders policy:quota-monthly]]" {
		t.Errorf("failure_modes = %s", got)
	}
	if !strings.Contains(line, `"duration":0.012345,`) {
		t.Errorf("duration not written with six decimals: %s", line)
	}
}

// Optional members are omitted when empty; the always-present ones are
// written even when empty.
func TestAccessOmissions(t *testing.T) {
	r := &emit.AccessRecord{Status: 499, GatewayDurationSkipped: true, Endpoint: "ignored without upstream"}
	line := encode(r)
	want := []string{
		"time", "level", "msg", "trace_id", "span_id", "sampled", "node_id", "revision",
		"listener", "protocol", "route", "method", "host", "path", "status",
		"duration", "request_bytes", "response_bytes", "upstream_duration",
		"state_store_duration", "client_address", "user_agent",
	}
	if got := keys(t, line); !slices.Equal(got, want) {
		t.Fatalf("keys = %v\nwant   %v", got, want)
	}
	r2 := &emit.AccessRecord{Upstream: "orders"}
	if got := keys(t, encode(r2)); !slices.Contains(got, "attempts") || slices.Contains(got, "endpoint") {
		t.Fatalf("upstream without endpoint: %v", got)
	}
}

// The record of a stream or session whose messages were counted has both
// counts behind its bytes, one of 0 too; any other record has neither, as
// TestAccessFieldOrder and TestAccessOmissions show.
func TestAccessMessageCounts(t *testing.T) {
	line := encode(&emit.AccessRecord{Protocol: "sse", ResponseBytes: 187, Messages: true, MessagesOut: 12})
	if want := `"response_bytes":187,"messages_in":0,"messages_out":12,"gateway_duration":`; !strings.Contains(line, want) {
		t.Errorf("line %s\nlacks %s", line, want)
	}
	object(t, line)
}

// TestAccessTruncation covers the host, path and user_agent caps:
// truncated names the cut fields, and no query string is written.
func TestAccessTruncation(t *testing.T) {
	r := &emit.AccessRecord{
		Host:      strings.Repeat("h", MaxHostBytes+1),
		Path:      "/" + strings.Repeat("p", MaxPathBytes) + "?secret=1",
		UserAgent: strings.Repeat("u", MaxUserAgentBytes+10),
	}
	m := object(t, encode(r))
	if got := len(m["host"].(string)); got != MaxHostBytes {
		t.Errorf("host length %d", got)
	}
	if got := len(m["path"].(string)); got != MaxPathBytes {
		t.Errorf("path length %d", got)
	}
	if got := len(m["user_agent"].(string)); got != MaxUserAgentBytes {
		t.Errorf("user_agent length %d", got)
	}
	if got := fmt.Sprint(m["truncated"]); got != "[host path user_agent]" {
		t.Errorf("truncated = %s", got)
	}

	exact := &emit.AccessRecord{Host: strings.Repeat("h", MaxHostBytes), Path: "/a?b=c&d=e"}
	m = object(t, encode(exact))
	if _, ok := m["truncated"]; ok {
		t.Errorf("fields at their cap or without a query are not truncated: %v", m["truncated"])
	}
	if m["path"] != "/a" {
		t.Errorf("path = %v, the query string must never be logged", m["path"])
	}
}

// A multi-byte character is never split by a cap.
func TestAccessTruncationUTF8(t *testing.T) {
	r := &emit.AccessRecord{Host: strings.Repeat("h", MaxHostBytes-1) + "é"}
	m := object(t, encode(r))
	if got := m["host"].(string); got != strings.Repeat("h", MaxHostBytes-1) {
		t.Errorf("host = %q", got)
	}
}

// TestAccessRecordCap checks that string values take at most 4 KiB once
// escaped; later fields are cut and named, and still present.
func TestAccessRecordCap(t *testing.T) {
	long := strings.Repeat("r", 1500)
	r := &emit.AccessRecord{
		Listener: long, Route: long, Method: long, AuthMethod: "jwt", Upstream: "u",
		ShortCircuitPolicy: "sc", ShortCircuitPhase: phase.OnRoute,
	}
	e := &entry{}
	e.fill(r)
	if used := MaxRecordBytes - e.budget; used != MaxRecordBytes {
		t.Fatalf("used %d escaped bytes", used)
	}
	m := object(t, encode(r))
	if got := len(m["method"].(string)); got != MaxRecordBytes-3000 {
		t.Errorf("method length %d", got)
	}
	if m["auth_method"] != "" || m["upstream"] != "" {
		t.Errorf("fields past the cap must be present and empty: %v %v", m["auth_method"], m["upstream"])
	}
	if got := fmt.Sprint(m["truncated"]); got != "[method auth_method upstream short_circuit]" {
		t.Errorf("truncated = %s", got)
	}

	// Escaping counts: 700 control bytes escape to 4,200 bytes.
	esc := &emit.AccessRecord{Route: strings.Repeat("\x01", 700)}
	m = object(t, encode(esc))
	if got := len(m["route"].(string)); got != MaxRecordBytes/6 {
		t.Errorf("escaped route kept %d bytes, want %d", got, MaxRecordBytes/6)
	}
}

// TestAccessConsumerAndTierFirst: a record over 4 KiB keeps its consumer and
// tier whole, since they get their room before the others, and has its members
// where they always are. Only what the two do not leave each other is cut.
func TestAccessConsumerAndTierFirst(t *testing.T) {
	r := &emit.AccessRecord{}
	fullRecord(r)
	order := keys(t, encode(r))
	r.Listener, r.Method = strings.Repeat("l", MaxRecordBytes), strings.Repeat("m", MaxRecordBytes)
	r.Consumer, r.Tier = "acme-\"mobile\"", "gold\n"
	line := encode(r)
	m := object(t, line)
	if m["consumer"] != r.Consumer || m["tier"] != r.Tier {
		t.Errorf("consumer %q and tier %q, want %q and %q", m["consumer"], m["tier"], r.Consumer, r.Tier)
	}
	// Three of their characters are escaped with a second byte.
	room := MaxRecordBytes - len(r.Consumer) - len(r.Tier) - 3 - len(r.Revision)
	if got := len(m["listener"].(string)); got != room {
		t.Errorf("listener has %d bytes, want the %d that are left", got, room)
	}
	const cut = "[listener protocol route method host path code client_address user_agent tls_version auth_method upstream endpoint short_circuit failure_modes cache]"
	if got := fmt.Sprint(m["truncated"]); got != cut {
		t.Errorf("truncated = %s\nwant        %s", got, cut)
	}
	got := slices.DeleteFunc(keys(t, line), func(name string) bool { return name == "truncated" })
	if !slices.Equal(got, order) {
		t.Errorf("members %v\nwant    %v", got, order)
	}

	r.Tier = strings.Repeat("t", MaxRecordBytes)
	m = object(t, encode(r))
	if room = MaxRecordBytes - len(r.Consumer) - 2; m["consumer"] != r.Consumer || m["tier"] != r.Tier[:room] {
		t.Errorf("consumer %q and a tier of %d bytes, want %q and %d", m["consumer"], len(m["tier"].(string)), r.Consumer, room)
	}
	if got := fmt.Sprint(m["truncated"]); !strings.Contains(got, " tier ") || strings.Contains(got, "consumer") {
		t.Errorf("truncated = %s, want tier in it and no consumer", got)
	}
}

// TestAccessEscaping covers JSON escaping: invalid UTF-8 becomes U+FFFD
// and control characters are escaped.
func TestAccessEscaping(t *testing.T) {
	r := &emit.AccessRecord{UserAgent: "a\"b\\c\nd\re\tf\x00g\x1f\xff\u2028<&>é"}
	line := encode(r)
	want := `"user_agent":"a\"b\\c\nd\re\tf\u0000g\u001f\ufffd\u2028<&>é"`
	if !strings.Contains(line, want) {
		t.Fatalf("line %s\nlacks %s", line, want)
	}
	if strings.ContainsAny(line, "\n\r") {
		t.Fatal("raw newline in a line")
	}
}

// TestAccessFailureModesCap checks that failure_modes holds at most 8
// entries.
func TestAccessFailureModesCap(t *testing.T) {
	r := &emit.AccessRecord{}
	for i := range 11 {
		r.FailureModes = append(r.FailureModes, emit.FailureModeEntry{Policy: fmt.Sprintf("p%d", i), Phase: phase.OnRoute, Mode: "closed"})
	}
	m := object(t, encode(r))
	fms := m["failure_modes"].([]any)
	if len(fms) != MaxFailureModes {
		t.Fatalf("failure_modes has %d entries", len(fms))
	}
	if got := fmt.Sprint(fms[7]); got != "map[mode:closed phase:onRoute policy:p7]" {
		t.Errorf("entry 8 = %s", got)
	}
	if got := fmt.Sprint(m["truncated"]); got != "[failure_modes]" {
		t.Errorf("truncated = %s", got)
	}
}

// Durations are seconds with microsecond precision.
func TestAppendSeconds(t *testing.T) {
	tests := []struct {
		d    time.Duration
		want string
	}{
		{0, "0.000000"},
		{999 * time.Nanosecond, "0.000000"},
		{time.Microsecond, "0.000001"},
		{150 * time.Microsecond, "0.000150"},
		{1500 * time.Millisecond, "1.500000"},
		{3723*time.Second + 45*time.Microsecond, "3723.000045"},
		{-2500 * time.Microsecond, "-0.002500"},
	}
	for _, tt := range tests {
		if got := string(appendSeconds(nil, tt.d)); got != tt.want {
			t.Errorf("appendSeconds(%v) = %s, want %s", tt.d, got, tt.want)
		}
	}
}

// fit agrees with the encoder on escaped sizes and never splits a rune.
func TestFit(t *testing.T) {
	tests := []struct {
		s              string
		maxRaw, maxEnc int
		n, enc         int
	}{
		{"abc", 10, 10, 3, 3},
		{"abc", 2, 10, 2, 2},
		{"abc", 10, 2, 2, 2},
		{"a\"b", 10, 10, 3, 4},
		{"\x01", 10, 5, 0, 0},
		{"\x01", 10, 6, 1, 6},
		{"éa", 1, 10, 0, 0},
		{"éa", 2, 10, 2, 2},
		{"\xffa", 10, 7, 2, 7},
		{"\u2029", 10, 6, 3, 6},
	}
	for _, tt := range tests {
		n, enc := fit(tt.s, tt.maxRaw, tt.maxEnc)
		if n != tt.n || enc != tt.enc {
			t.Errorf("fit(%q, %d, %d) = %d, %d; want %d, %d", tt.s, tt.maxRaw, tt.maxEnc, n, enc, tt.n, tt.enc)
		}
		if got := len(appendEscaped(nil, []byte(tt.s[:n]))); got != enc {
			t.Errorf("escaped %q is %d bytes, fit said %d", tt.s[:n], got, enc)
		}
	}
}
