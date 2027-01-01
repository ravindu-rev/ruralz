// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package gateway

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/admin"
	"github.com/ravindu-rev/ruralz/internal/gateway/drain"
	"github.com/ravindu-rev/ruralz/internal/testkit/otlpsink"
)

// TestRunKeepsTimeForItsLastWrites: an admin request that hangs, here one whose
// body never comes, holds a Drain up for 2 s after the deadline and no longer. The
// Node then flushes its telemetry and exits 0 with 3 s left to the exit bound: the
// clock stands still from there on
// (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md "Drain timeline
// defaults").
func TestRunKeepsTimeForItsLastWrites(t *testing.T) {
	sink, err := otlpsink.Start(context.WithoutCancel(t.Context()), otlpsink.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sink.Close() })
	f := newFixture(t, upstreamServer(t).Listener.Addr().String())
	bundle, err := os.ReadFile(f.bundle)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, f.bundle, strings.Replace(string(bundle), "spec:\n",
		"spec:\n  telemetry:\n    otlp:\n      endpoint: \"http://"+sink.Addr()+"\"\n", 1))
	n := startNode(t, f.env(nil))
	addr := "127.0.0.1:" + strconv.Itoa(f.adminPort)
	n.eventually("/readyz ready", func() bool {
		code, _, _ := get(t.Context(), "http://"+addr+admin.PathReadyz, false)
		return code == http.StatusOK
	})

	n.cancel()
	n.still("the Drain started", func() bool { return len(records(n.logs.String(), "drain started")) == 1 })
	// The admin port gives a body 10 s (docs/architecture/03-data-plane.md "Admin
	// endpoints"), so the request begins 1 s before the deadline: nothing but the Drain
	// ends it then.
	n.clk.Advance(drain.AcceptWindow + drain.Deadline - time.Second)
	var d net.Dialer
	c, err := d.DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	// The server asks for the body once it waits for it.
	if _, err := io.WriteString(c, "GET "+admin.PathHealthz+" HTTP/1.1\r\nHost: "+addr+
		"\r\nContent-Length: 1\r\nExpect: 100-continue\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil || resp.StatusCode != http.StatusContinue {
		t.Fatalf("the request got %+v, %v, want the server to ask for its body", resp, err)
	}
	_ = resp.Body.Close()
	n.clk.Advance(time.Second)
	n.still("the Drain deadline", func() bool { return len(records(n.logs.String(), "drain deadline reached")) == 1 })
	// The clock moves once the admin request alone is left, since it bounds the end of
	// all that stops before: the admin server takes no connection any more then.
	n.still("the end of the admin server", func() bool {
		c, err := d.DialContext(t.Context(), "tcp", addr)
		if err == nil {
			_ = c.Close()
		}
		return err != nil
	})
	n.clk.Advance(drain.EndBound)
	select {
	case <-n.exited:
	case <-time.After(realBound):
		t.Fatalf("the Node still runs %v after the Drain deadline\n%s", drain.EndBound, n.logs.String())
	}
	if n.code != ExitOK {
		t.Errorf("Run() = %d, want %d\n%s", n.code, ExitOK, n.logs.String())
	}
	if got := sink.FindLogs(func(l otlpsink.LogRecord) bool { return l.Body() == "drain deadline reached" }); len(got) != 1 {
		t.Errorf("the collector has %d records of the Drain deadline, want 1", len(got))
	}
	for _, r := range records(n.logs.String(), "drain step failed") {
		if r["step"] != "admin server" {
			t.Errorf("the Drain also failed to %v: %v", r["step"], r["error"])
		}
	}
}
