// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"os"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/launch/launchtest"
)

// TestMain has the test binary act as the ruralzd that a test starts (launchtest.Program),
// and else runs the tests, as runTests does in this build of them.
func TestMain(m *testing.M) {
	if code, ok := launchtest.Act(); ok {
		os.Exit(code)
	}
	os.Exit(runTests(m))
}
