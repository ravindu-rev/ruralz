// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build !integration || !unix

package testrun

import "testing"

// runTests runs the tests, which need no ruralzd of this repository.
func runTests(m *testing.M) int { return m.Run() }
