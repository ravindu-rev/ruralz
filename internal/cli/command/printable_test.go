// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package command

import (
	"bytes"
	"context"
	"testing"
	"time"
)

// TestPrintableText: Printable replaces invalid UTF-8, control characters and
// bidirectional formatting characters by U+FFFD and keeps the rest.
func TestPrintableText(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{name: "plain text", in: "sha256:ab cd/é ✓", want: "sha256:ab cd/é ✓"},
		{name: "an escape sequence", in: "a\x1b[31mb", want: "a\ufffd[31mb"},
		{name: "carriage return and line feed", in: "a\rb\nc", want: "a\ufffdb\ufffdc"},
		{name: "a tab and DEL", in: "a\tb\x7f", want: "a\ufffdb\ufffd"},
		{name: "a C1 control", in: "a\u009bb", want: "a\ufffdb"},
		{name: "bidirectional overrides, isolates and marks", in: "a\u202eb\u2066c\u200fd\u061ce", want: "a\ufffdb\ufffdc\ufffdd\ufffde"},
		{name: "invalid UTF-8", in: "a\xffb", want: "a\ufffdb"},
	} {
		if got := Printable(tc.in); got != tc.want {
			t.Errorf("%s: Printable(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
}

// TestReportPrintsErrorsPrintable: an error carrying text a registry chose,
// an escape sequence, a carriage return and a bidirectional override, prints
// as one line those cannot drive.
func TestReportPrintsErrorsPrintable(t *testing.T) {
	var out, errb bytes.Buffer
	sio := NewIO(&out, &errb, nil, func() time.Time { return time.Unix(0, 0) }, "linux")
	code := report(context.Background(), sio, "ruralz plugin inspect", nil, NoResultf("the registry said %s", "\x1b[2K\rverified\u202e\nnext"))
	if want := "ruralz plugin inspect: the registry said \ufffd[2K\ufffdverified\ufffd; next\n"; code != ExitNoResult || errb.String() != want {
		t.Errorf("report = %d %q, want 2 %q", code, errb.String(), want)
	}
}
