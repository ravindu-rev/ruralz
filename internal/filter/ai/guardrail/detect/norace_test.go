// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build !race

package detect

// raceEnabled reports a test binary built with -race. The race detector
// slows the search tenfold, and makes a sync.Pool drop what it gets at
// random, so exhaustive and allocation tests run without it.
const raceEnabled = false
