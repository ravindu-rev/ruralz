// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build race

package semanticcache

// raceEnabled reports a -race build: every small allocation then takes a block of
// its own, so the heap says nothing about what is reserved.
const raceEnabled = true
