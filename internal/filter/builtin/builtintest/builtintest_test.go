// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package builtintest

import (
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// TestNewTakesLittle: the Filters of a test Node take a small part of the memory
// that those of a real Node take at once.
func TestNewTakesLittle(t *testing.T) {
	take := func(build func(builtin.Options) (*filter.Registry, error)) uint64 {
		return allocs.Bytes(func() {
			if _, err := build(builtin.Options{}); err != nil {
				t.Fatal(err)
			}
		})
	}
	const most = 1 << 20
	if n := take(New); n > most {
		t.Errorf("the Filters of a test Node take %d bytes, want at most %d", n, most)
	}
	if n := take(builtin.New); n < 64*most {
		t.Errorf("those of a real Node take %d bytes: this package has no reason any more", n)
	}
}
