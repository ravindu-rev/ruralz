// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transport

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/protobuf/proto"

	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/field"
)

const (
	// checkMethod is the procedure that says how a server is
	// (https://github.com/grpc/grpc/blob/master/doc/health-checking.md).
	checkMethod = "/grpc.health.v1.Health/Check"
	// maxCheckReply bounds its reply, one number.
	maxCheckReply = 4 << 10
)

// Check asks the server at host, the authority of its Endpoint, for the health
// of service, the server as a whole when it is empty, and returns nil when the
// answer is that it serves. Any other answer is an error that says it, that of a
// server without the health service included, and so is none before ctx ends.
func (p *Pool) Check(ctx context.Context, host, service string) error {
	msg, err := proto.Marshal(&grpc_health_v1.HealthCheckRequest{Service: service})
	if err != nil {
		return fmt.Errorf("transport: health check of %q: %w", service, err)
	}
	req := (&http.Request{
		Method:        http.MethodPost,
		URL:           &url.URL{Scheme: "http", Host: host, Path: checkMethod},
		Header:        http.Header{},
		Body:          io.NopCloser(bytes.NewReader(msg)),
		ContentLength: int64(len(msg)),
	}).WithContext(With(ctx, &Call{MaxMessage: maxCheckReply}))
	resp, err := p.RoundTrip(req)
	if err != nil {
		return fmt.Errorf("transport: health check: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if st, ok := field.StatusOf(resp.Header); ok {
		return fmt.Errorf("transport: health check ended with %s: %s", st.Code, st.Message)
	}
	reply, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("transport: health check: %w", err)
	}
	var out grpc_health_v1.HealthCheckResponse
	if err := proto.Unmarshal(reply, &out); err != nil {
		return fmt.Errorf("transport: health check: %w", err)
	}
	if s := out.GetStatus(); s != grpc_health_v1.HealthCheckResponse_SERVING {
		return fmt.Errorf("transport: health check: the status is %s", s)
	}
	return nil
}
