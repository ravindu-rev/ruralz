// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build race

package modelcall

// RaceEnabled reports a -race build, under which small allocations take more memory
// and slices.Concat makes its result twice: tests that measure the heap skip there.
const RaceEnabled = true
