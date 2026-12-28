// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package redisserver

import "testing"

// TestContainerLogEndsWithItsTest: what testcontainers logs of a deployment
// reaches the test that started it, the end of its containers included. What
// it logs later, when another deployment replaces the reaper that the first
// one brought, is dropped, where a test that has ended may panic.
func TestContainerLogEndsWithItsTest(t *testing.T) {
	var rec recordTB
	var l *TestLog
	t.Run("deployment", func(t *testing.T) {
		rec.TB = t
		l = NewTestLog(&rec)
		l.Printf("start %s\n", "a")
		t.Cleanup(func() { l.Printf("stop %s\n", "a") })
	})
	l.Printf("stop %s\n", "the reaper")
	if got, want := rec.logs.String(), "start a\nstop a\n"; got != want {
		t.Errorf("logged %q, want %q", got, want)
	}
}
