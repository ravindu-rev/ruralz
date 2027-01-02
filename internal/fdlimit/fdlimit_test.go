// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package fdlimit

import (
	"bytes"
	"log/slog"
	"runtime"
	"strings"
	"testing"
)

// TestCheck warns where the limit is below the need, and is silent where it is
// not and where nothing limits the process.
func TestCheck(t *testing.T) {
	for name, tt := range map[string]struct {
		limit   uint64
		limited bool
		want    string
	}{
		"below":    {99, true, `level=WARN msg="file descriptor limit is below the connection ceilings" limit=99 needed=100`},
		"equal":    {100, true, ""},
		"no limit": {0, false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			log := slog.New(slog.NewTextHandler(&out, nil))
			Check(t.Context(), log, func() (uint64, bool) { return tt.limit, tt.limited }, 100)
			if got := out.String(); (got == "") != (tt.want == "") || !strings.Contains(got, tt.want) {
				t.Errorf("the log says %q, want %q", got, tt.want)
			}
		})
	}
}

// TestLimitOfTheProcess reads the limit of the process itself, which Unix
// systems have and others do not.
func TestLimitOfTheProcess(t *testing.T) {
	n, ok := Limit()
	if unix := runtime.GOOS != "windows" && runtime.GOOS != "plan9"; ok != unix || ok && n < 3 {
		t.Errorf("Limit = %d, %v", n, ok)
	}
	var out bytes.Buffer
	log := slog.New(slog.NewTextHandler(&out, nil))
	Check(t.Context(), log, nil, 1)
	if out.Len() != 0 {
		t.Errorf("a process that may have one file open is warned: %s", out.String())
	}
	Check(t.Context(), log, nil, 1<<63)
	if (out.Len() != 0) != (ok && n < 1<<63) {
		t.Errorf("the limit %d, %v is warned of as %q", n, ok, out.String())
	}
}
