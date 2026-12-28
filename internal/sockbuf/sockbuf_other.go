// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package sockbuf

// limitUnsent does nothing: the bounds are Linux only.
func limitUnsent(int) {}

// limitUnread does nothing.
func limitUnread(int, int) {}
