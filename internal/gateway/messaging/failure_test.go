// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package messaging

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

// TestLogAttrs checks what a line of the process log has of an error: its kind, the reason
// of a refusal, and the words of the broker, cut and on one line.
func TestLogAttrs(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  *Error
		want string
	}{
		{"no connection", &Error{Kind: resilience.KindConnect, Err: errors.New("connection refused")}, `error_type=connect error="connection refused"`},
		{"a refusal", Refused(ReasonUnknownTopic, errors.New("no\r\nsuch topic")), `error_type=refused reason="the broker has no such topic" error="no such topic"`},
		{"many words", Refused(ReasonBusy, errors.New(strings.Repeat("a", 300))), `error_type=refused reason="the broker cannot do this now" error=` + strings.Repeat("a", 256)},
		{"no cause", Refused(ReasonSignIn, nil), `error_type=refused reason="the broker refused the sign-in of the Node"`},
	} {
		var b bytes.Buffer
		log := slog.New(slog.NewTextHandler(&b, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey || a.Key == slog.LevelKey || a.Key == slog.MessageKey {
				return slog.Attr{}
			}
			return a
		}}))
		log.Warn("", tc.err.LogAttrs()...)
		if got := strings.TrimSpace(b.String()); got != tc.want {
			t.Errorf("%s: the line has\n%s\nwant\n%s", tc.name, got, tc.want)
		}
	}
}
