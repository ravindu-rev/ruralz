// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package launchtest is what the tests of the CLI's local ruralzd launcher
// share. NodeClock drives the clock of a controllable-clock ruralzd that the
// CLI launches (docs/engineering/03-testing-and-quality-strategy.md "Hermetic
// rule scope"): the test holds one end of a stream socket, the child inherits
// the other as file descriptor 3 (launch.Options.ExtraFiles) and its clock
// moves only when the test advances it. Node is the admin API of a ruralzd
// that no test launches, on a Loopback of the test's own
// (launch.Options.Dial), which it names in its admin.json. Program is a ruralzd
// that the CLI does start, which only keeps how it was started. Only tests import
// this package.
package launchtest
