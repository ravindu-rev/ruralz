// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build !unix

package fdlimit

// Limit reports no limit: the platform has no RLIMIT_NOFILE.
func Limit() (uint64, bool) { return 0, false }
