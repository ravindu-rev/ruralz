// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build race

package composition

// raceEnabled reports a -race build: every small allocation then takes a block
// of its own, so the heap in use is not compared with what is reserved for it.
const raceEnabled = true
