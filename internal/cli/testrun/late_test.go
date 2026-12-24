// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

// roundTripper is a transport over a function.
type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// endedBody is a body whose end comes as its request ends.
type endedBody struct {
	io.Reader
	end context.CancelFunc
}

func (b endedBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err != nil {
		b.end()
	}
	return n, err
}

func (endedBody) Close() error { return nil }

// TestLateAnswerFailsTheCase checks that what comes once a case's request
// has ended passes no case: an empty 200 past RequestTimeout is no
// response, and a body that ended with the request was not read whole,
// though both match the expectations. The context's deadline stands for
// RequestTimeout.
func TestLateAnswerFailsTheCase(t *testing.T) {
	base, err := url.Parse("https://gateway.example")
	if err != nil {
		t.Fatal(err)
	}
	part := "part"
	for _, tt := range []struct {
		name string
		ctx  func(ctx context.Context) (context.Context, context.CancelFunc)
		exp  expect
		want string
	}{
		{
			name: "an empty 200 past the timeout",
			ctx: func(ctx context.Context) (context.Context, context.CancelFunc) {
				return context.WithDeadline(ctx, time.Unix(0, 0))
			},
			exp:  expect{status: http.StatusOK},
			want: "no response within 30s",
		},
		{
			name: "a body cut short",
			ctx:  context.WithCancel,
			exp:  expect{status: http.StatusOK, bodyContains: &part},
			want: "reading the response body failed: context canceled",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := tt.ctx(t.Context())
			defer cancel()
			tg := newTarget(base, false)
			tg.client.Transport = roundTripper(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK, Header: http.Header{}, ContentLength: -1, Request: r,
					Body: endedBody{strings.NewReader(part), cancel},
				}, nil
			})
			c := &testCase{name: "late", req: request{method: http.MethodGet, path: "/"}, exp: tt.exp}
			if fails := tg.runCase(ctx, c); !slices.Equal(fails, []string{tt.want}) {
				t.Errorf("runCase = %q, want %q", fails, tt.want)
			}
		})
	}
}
