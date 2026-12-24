// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package restclient

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
)

// Tests for an answer that comes once its call has ended. A server that
// sees its client leave may end its answer as if it were whole, and
// net/http's transport can still read that while it closes the connection;
// these transports always do.

// roundTripper is a transport over a function.
type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// endingBody delivers data, then waits for the end of its request and ends
// as if it were whole.
type endingBody struct {
	data io.Reader
	hold <-chan struct{}
}

func (b *endingBody) Read(p []byte) (int, error) {
	if n, _ := b.data.Read(p); n > 0 {
		return n, nil
	}
	<-b.hold
	return 0, io.EOF
}

func (*endingBody) Close() error { return nil }

// lateClient returns a client on clk whose answers send makes.
func lateClient(t *testing.T, clk *clocktest.Fake, send roundTripper) *Client {
	t.Helper()
	c, err := New(Config{URL: "https://control.example:8090", TokenFile: tokenFile(t, token)}, Options{Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	c.http.Transport = send
	return c
}

// TestLateAnswerIsNoAnswer checks that a call which ended, interrupted or
// past DefaultTimeout, fails although an empty 200 or a body that looks
// whole still came: the first is final, the second may pass.
func TestLateAnswerIsNoAnswer(t *testing.T) {
	for _, tt := range []struct {
		name string
		// end ends the call while it waits for its answer.
		end  func(clk *clocktest.Fake, interrupt context.CancelFunc)
		want string
		// cause is the error's cause, nil when the text alone tells it.
		cause     error
		temporary bool
	}{
		{"interrupted", func(_ *clocktest.Fake, interrupt context.CancelFunc) { interrupt() }, "", context.Canceled, false},
		{"past DefaultTimeout", func(clk *clocktest.Fake, _ context.CancelFunc) { clk.Advance(DefaultTimeout) }, "no whole answer within 5m0s", nil, true},
	} {
		for _, body := range []string{"", `{"version":"0.3"}`} {
			t.Run(tt.name+" "+body, func(t *testing.T) {
				clk := clocktest.New(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
				waiting := make(chan struct{}, 1)
				c := lateClient(t, clk, func(r *http.Request) (*http.Response, error) {
					waiting <- struct{}{}
					if body == "" {
						<-r.Context().Done()
					}
					return &http.Response{
						StatusCode: http.StatusOK, Header: http.Header{}, ContentLength: -1, Request: r,
						Body: &endingBody{data: strings.NewReader(body), hold: r.Context().Done()},
					}, nil
				})
				ctx, interrupt := context.WithCancel(t.Context())
				defer interrupt()
				done := make(chan error, 1)
				var out struct{ Version string }
				go func() { done <- c.Call(ctx, http.MethodPost, "/api/v1/x", nil, &out) }()
				<-waiting
				tt.end(clk, interrupt)
				err := <-done
				if err == nil || !strings.Contains(err.Error(), tt.want) || (tt.cause != nil && !errors.Is(err, tt.cause)) || Temporary(err) != tt.temporary {
					t.Errorf("Call = %v (temporary %v), want %q %v (temporary %v)", err, Temporary(err), tt.want, tt.cause, tt.temporary)
				}
				if out.Version != "" {
					t.Errorf("Call decoded %q from the late answer", out.Version)
				}
			})
		}
	}
}

// TestDownloadCutOff checks that a download which ended, interrupted or
// silent for DefaultTimeout, fails although its answer then ended as if it
// were whole.
func TestDownloadCutOff(t *testing.T) {
	for _, tt := range []struct {
		name string
		end  func(clk *clocktest.Fake, interrupt context.CancelFunc)
		want string
	}{
		{"interrupted", func(_ *clocktest.Fake, interrupt context.CancelFunc) { interrupt() }, "the answer broke off: context canceled"},
		{"silent", func(clk *clocktest.Fake, _ context.CancelFunc) { clk.Advance(DefaultTimeout) }, "the answer broke off: no byte arrived for 5m0s"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clk := clocktest.New(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
			c := lateClient(t, clk, func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK, Header: http.Header{}, ContentLength: -1, Request: r,
					Body: &endingBody{data: strings.NewReader("half"), hold: r.Context().Done()},
				}, nil
			})
			ctx, interrupt := context.WithCancel(t.Context())
			defer interrupt()
			got, done := make(writes), make(chan error, 1)
			go func() {
				_, err := c.Download(ctx, http.MethodPost, "/api/v1/backup", got)
				done <- err
			}()
			if p := <-got; p != "half" {
				t.Errorf("the writer got %q, want what came", p)
			}
			tt.end(clk, interrupt)
			if err := <-done; err == nil || !strings.Contains(err.Error(), tt.want) || command.Code(t.Context(), err) != command.ExitNoResult {
				t.Errorf("Download = %v, want exit 2 with %q", err, tt.want)
			}
		})
	}
}
