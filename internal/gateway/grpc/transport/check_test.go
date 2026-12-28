// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transport

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

func TestCheck(t *testing.T) {
	s := server(t, mockgrpc.Config{Health: true})
	for service, h := range map[string]mockgrpc.Health{
		"serving": mockgrpc.HealthServing, "not": mockgrpc.HealthNotServing,
		"unknown": mockgrpc.HealthUnknown, "gone": mockgrpc.HealthServiceUnknown,
	} {
		s.SetHealth(service, h)
	}
	silent := server(t, mockgrpc.Config{Handler: func(c *mockgrpc.Call) error {
		<-c.Context().Done()
		return c.Context().Err()
	}})
	garbage := server(t, mockgrpc.Config{Handler: func(c *mockgrpc.Call) error { return c.Send([]byte("\xff\xff")) }})
	large := server(t, mockgrpc.Config{Handler: func(c *mockgrpc.Call) error { return c.Send(make([]byte, 1<<20)) }})
	page := raw(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	tests := []struct {
		name, addr, service string
		canceled            bool
		err                 string
	}{
		{name: "the server as a whole", addr: s.Addr()},
		{name: "a service that serves", addr: s.Addr(), service: "serving"},
		{name: "a service that does not serve", addr: s.Addr(), service: "not", err: "NOT_SERVING"},
		{name: "a service in an unknown state", addr: s.Addr(), service: "unknown", err: "UNKNOWN"},
		{name: "a service that is gone", addr: s.Addr(), service: "gone", err: "SERVICE_UNKNOWN"},
		{name: "a service that the server does not know", addr: s.Addr(), service: "other", err: "NOT_FOUND"},
		{name: "a server without the health service", addr: server(t, mockgrpc.Config{}).Addr(), err: "UNIMPLEMENTED"},
		{name: "a server that does not answer in time", addr: silent.Addr(), canceled: true, err: "deadline exceeded"},
		{name: "an answer that is no message", addr: garbage.Addr(), err: "cannot parse"},
		{name: "an answer that is too large", addr: large.Addr(), err: "over 4096 bytes"},
		{name: "a server that is not gRPC", addr: page.Addr(), err: "content-type"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t, tt.addr, nil)
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			if tt.canceled {
				go func() {
					eventually(t, "the check to come", func() bool { return silent.Calls() == 1 })
					cancel(context.DeadlineExceeded)
				}()
			}
			err := r.Check(ctx, tt.addr, tt.service)
			if tt.err == "" && err != nil || tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)) {
				t.Errorf("Check(%q) = %v, want an error with %q", tt.service, err, tt.err)
			}
		})
	}
}
