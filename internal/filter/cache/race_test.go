// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build race

package cache

// raceEnabled reports a -race build, in which small allocations take what they do not
// take in a Node.
const raceEnabled = true
