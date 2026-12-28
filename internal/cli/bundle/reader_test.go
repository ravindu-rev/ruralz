// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package bundle

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/envflags"
)

// TestReaderDiagnostics prints the findings of a Bundle that a command of
// another noun reads as ruralz bundle validate words them, their severity
// colored on a terminal and plain anywhere else.
func TestReaderDiagnostics(t *testing.T) {
	files := simpleBundle()
	files["routes/orders.yaml"] = routeDoc("orders", "ordres", "")
	dir := writeBundle(t, files)
	plain := run(t, "bundle", "validate", dir).stdout
	if !strings.Contains(plain, " error RZ-CFG-009 Route/orders ") {
		t.Fatalf("ruralz bundle validate printed %q", plain)
	}
	for _, tc := range []struct {
		name     string
		terminal bool
		want     string
	}{
		{"a pipe", false, plain},
		{"a terminal", true, strings.Replace(plain, " error ", " "+ansiRed+"error"+ansiReset+" ", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := testOptions()
			o.terminal = func(io.Writer) bool { return tc.terminal }
			var out, errOut bytes.Buffer
			r, err := NewReader(command.NewIO(&out, &errOut, nil, epoch, "linux"), o, &envflags.Flags{})
			if err != nil {
				t.Fatal(err)
			}
			res, err := r.Dir(t.Context(), dir)
			if err != nil || !res.HasErrors() {
				t.Fatalf("Dir = %v, errors %v", err, res != nil && res.HasErrors())
			}
			r.Diagnostics(res.Diagnostics)
			if errOut.String() != tc.want || out.Len() != 0 {
				t.Errorf("printed %q on standard error and %q on standard output, want %q and nothing", errOut.String(), out.String(), tc.want)
			}
		})
	}
}
