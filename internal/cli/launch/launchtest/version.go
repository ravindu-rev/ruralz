// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package launchtest

import (
	debugbuildinfo "debug/buildinfo"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
)

// BinaryVersion returns the build version the linker set in the Go binary
// at path (internal/buildinfo's version), binaries.DefaultVersion when the
// build information names none: the version a launching CLI must carry.
func BinaryVersion(t testing.TB, path string) string {
	t.Helper()
	info, err := debugbuildinfo.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const marker = "/internal/buildinfo.version="
	for _, s := range info.Settings {
		if s.Key != "-ldflags" {
			continue
		}
		for _, f := range strings.Fields(s.Value) {
			if _, v, ok := strings.Cut(f, marker); ok {
				return v
			}
		}
	}
	return binaries.DefaultVersion
}
