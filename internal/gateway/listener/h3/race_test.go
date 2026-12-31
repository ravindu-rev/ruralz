// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build race

package h3

// raceEnabled reports a -race build: every small allocation then takes a block
// of its own, so what a piece takes in the heap is not measured.
const raceEnabled = true
