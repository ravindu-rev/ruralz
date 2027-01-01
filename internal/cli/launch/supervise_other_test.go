// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build !unix

package launch

// actAsNode acts as no ruralzd with an admin port: the tests that start one stop it with
// SIGTERM, which this platform does not have.
func actAsNode() (code int, ok bool) { return 0, false }
