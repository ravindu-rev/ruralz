// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package restclient

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient/resttest"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
)

// TestCallPath sends an escaped path and its query below the path of
// --control, so a name that holds a slash or a question mark stays one
// segment.
func TestCallPath(t *testing.T) {
	c := resttest.New(t, map[string]http.HandlerFunc{
		"GET /gw/api/v1/environments/{name}": func(w http.ResponseWriter, r *http.Request) {
			resttest.JSON(http.StatusOK, `{"name":"`+r.PathValue("name")+`","v":"`+r.URL.Query().Get("v")+`"}`)(w, r)
		},
	})
	c.URL += "/gw/"
	var out struct{ Name, V string }
	if err := client(t, c, Options{}).Call(t.Context(), http.MethodGet, "/api/v1/environments/a%2Fb%3F?v=1%262", nil, &out); err != nil || out.Name != "a/b?" || out.V != "1&2" {
		t.Errorf("Call = %+v, %v", out, err)
	}
	if got := c.Lines()[0]; got != "GET /gw/api/v1/environments/a%2Fb%3F?v=1%262" {
		t.Errorf("request %q", got)
	}
}

// TestProblemError keeps a problem document as it came, for --output json,
// and the members a command acts on.
func TestProblemError(t *testing.T) {
	c := resttest.New(t, map[string]http.HandlerFunc{"POST /api/v1/rollouts": resttest.ProblemWith(http.StatusConflict, "RZ-CP-006", "held", `"rollout":"01J","diagnostics":[{"code":"RZ-CFG-013"}]`)})
	err := client(t, c, Options{}).Call(t.Context(), http.MethodPost, "/api/v1/rollouts", struct{}{}, nil)
	var pe *ProblemError
	if !errors.As(err, &pe) || pe.Status != http.StatusConflict || pe.Rollout != "01J" || string(pe.Diagnostics) != `[{"code":"RZ-CFG-013"}]` {
		t.Fatalf("Call = %+v", err)
	}
	if doc := string(pe.ProblemJSON()); !strings.HasPrefix(doc, `{"title":"Conflict","status":409,`) || !strings.HasSuffix(doc, `"diagnostics":[{"code":"RZ-CFG-013"}]}`) {
		t.Errorf("ProblemJSON = %s", doc)
	}
}

// TestRetryAfter reads how long an answer asks to wait: seconds, or a date
// by the client's clock.
func TestRetryAfter(t *testing.T) {
	clk := clocktest.New(time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC))
	for _, tt := range []struct {
		name, header string
		want         time.Duration
	}{
		{"none", "", 0},
		{"seconds", "7", 7 * time.Second},
		{"a date", "Sun, 01 Mar 2026 12:00:20 GMT", 20 * time.Second},
		{"a date gone by", "Sun, 01 Mar 2026 11:00:00 GMT", 0},
		{"neither", "soon", 0},
		{"a negative number", "-3", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := resttest.New(t, map[string]http.HandlerFunc{"GET /x": func(w http.ResponseWriter, r *http.Request) {
				if tt.header != "" {
					w.Header().Set("Retry-After", tt.header)
				}
				resttest.Problem(http.StatusServiceUnavailable, "RZ-CP-010", "busy")(w, r)
			}})
			err := client(t, c, Options{Clock: clk}).Call(t.Context(), http.MethodGet, "/x", nil, nil)
			if pe, ok := errors.AsType[*ProblemError](err); !ok || pe.RetryAfter != tt.want {
				t.Errorf("Retry-After %q = %+v, want %v", tt.header, err, tt.want)
			}
		})
	}
}

// TestTemporary tells what passes by itself, no answer, no leader and a
// replica that sheds load, from what a caller must act on.
func TestTemporary(t *testing.T) {
	for _, tt := range []struct {
		name string
		h    http.HandlerFunc
		want bool
	}{
		{"no leader", resttest.Problem(http.StatusServiceUnavailable, "RZ-CP-004", "no leader"), true},
		{"overloaded", resttest.Problem(http.StatusServiceUnavailable, "RZ-CP-010", "busy"), true},
		{"a proxy without a replica", resttest.JSON(http.StatusBadGateway, "<html>"), true},
		{"an answer that breaks off", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write([]byte("{"))
		}, true},
		{"the restore hold", resttest.Problem(http.StatusServiceUnavailable, "RZ-CP-008", "held"), false},
		{"a refusal", resttest.Problem(http.StatusForbidden, "RZ-CP-007", "no"), false},
		{"not found", resttest.JSON(http.StatusNotFound, "<html>"), false},
		{"an answer that is no JSON", resttest.JSON(http.StatusOK, "<html>"), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out struct{}
			c := resttest.New(t, map[string]http.HandlerFunc{"GET /x": tt.h})
			err := client(t, c, Options{}).Call(t.Context(), http.MethodGet, "/x", nil, &out)
			if err == nil || Temporary(err) != tt.want || command.Code(t.Context(), err) != command.ExitNoResult {
				t.Errorf("Temporary(%v) = %v, want %v and exit 2", err, Temporary(err), tt.want)
			}
		})
	}

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c := resttest.New(t, nil)
	c.URL = "http://" + l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if err := client(t, c, Options{}).Call(t.Context(), http.MethodGet, "/x", nil, nil); !Temporary(err) {
		t.Errorf("no replica answers: Temporary(%v) = false", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := client(t, c, Options{}).Call(ctx, http.MethodGet, "/x", nil, nil); err == nil || Temporary(err) {
		t.Errorf("a canceled call: Temporary(%v) = true", err)
	}
}

// TestCallAnswerTooLong refuses an answer past the size bound rather than
// reading a cut one as JSON.
func TestCallAnswerTooLong(t *testing.T) {
	c := resttest.New(t, map[string]http.HandlerFunc{"GET /x": resttest.JSON(http.StatusOK, `"`+strings.Repeat("a", maxBody)+`"`)})
	var out string
	if err := client(t, c, Options{}).Call(t.Context(), http.MethodGet, "/x", nil, &out); err == nil || !strings.Contains(err.Error(), "longer than 16777216 bytes") {
		t.Errorf("Call = %v", err)
	}
}
