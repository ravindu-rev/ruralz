// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package launch

import (
	"os"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/launch/launchtest"
)

// TestMain has the test binary act as the ruralzd that a test starts, and else runs the tests.
func TestMain(m *testing.M) {
	for _, act := range []func() (int, bool){launchtest.Act, actAsNode} {
		if code, ok := act(); ok {
			os.Exit(code)
		}
	}
	os.Exit(m.Run())
}
