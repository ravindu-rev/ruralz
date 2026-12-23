// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build race

package revocation

// raceEnabled reports a -race build, which takes minutes to read a full
// feed: TestFullFeed then holds a twentieth of one.
const raceEnabled = true
