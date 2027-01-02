// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"testing"

	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// TestInParallelFault checks a panic where entries are read on several processors: it goes
// on where the entries are applied (docs/architecture/03-data-plane.md "Goroutines").
func TestInParallelFault(t *testing.T) {
	goroutinetest.Check(t, goroutinetest.Run(t, "the reading of the entries", func() {
		inParallel(10_000, func(i int) {
			if i == 5_000 {
				goroutinetest.Panic()
			}
		})
	})())
}
