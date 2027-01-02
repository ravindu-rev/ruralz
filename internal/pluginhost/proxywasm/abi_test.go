// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package proxywasm

import "testing"

// TestVersionMarkers pins the marker of every version that the adapter serves:
// it is all that a module says about the version it was built for.
func TestVersionMarkers(t *testing.T) {
	want := []struct{ version, marker string }{
		{"0.1.0", "proxy_abi_version_0_1_0"},
		{"0.2.0", "proxy_abi_version_0_2_0"},
		{"0.2.1", "proxy_abi_version_0_2_1"},
	}
	got := Versions()
	if len(got) != len(want) {
		t.Fatalf("Versions() returns %d versions, want %d", len(got), len(want))
	}
	for i, v := range got {
		if v.String() != want[i].version || v.Marker() != want[i].marker {
			t.Errorf("version %d is %q with the marker %q, want %q with %q", i, v, v.Marker(), want[i].version, want[i].marker)
		}
		if !IsMarker(v.Marker()) {
			t.Errorf("IsMarker(%q) = false, want true", v.Marker())
		}
	}
	if s := Version(0).String(); s != "" {
		t.Errorf("Version(0).String() = %q, want no version", s)
	}
}

// TestIsMarker tells the marker of a version that the adapter does not serve from
// an export that names no version.
func TestIsMarker(t *testing.T) {
	for export, want := range map[string]bool{
		"proxy_abi_version_0_3_0": true,
		"proxy_abi_version":       false,
		"proxy_on_log":            false,
		"":                        false,
	} {
		if got := IsMarker(export); got != want {
			t.Errorf("IsMarker(%q) = %v, want %v", export, got, want)
		}
	}
}
