// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build race

package opa

// raceEnabled reports a -race build: a library is compiled in another way there, and
// what it allocates is not what a Node does.
const raceEnabled = true
