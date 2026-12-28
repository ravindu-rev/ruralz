// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package buildinfo

import "testing"

// TestGetDefaults: a binary built without the release's linker flags still
// names itself.
func TestGetDefaults(t *testing.T) {
	if got, want := Get(), (Info{Version: "0.0.0-dev", Commit: "unknown", Flavor: "default"}); got != want {
		t.Errorf("Get() = %+v, want %+v", got, want)
	}
}
