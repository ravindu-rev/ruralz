// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package proc

import "context"

// linuxHelper has no mode here.
func linuxHelper(context.Context, string) {}
