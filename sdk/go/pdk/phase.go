// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pdk

// Phase results, what a Phase export returns
// (docs/architecture/05-wasm-plugin-system.md "Contract").
const (
	// Continue passes the request on.
	Continue int32 = 0
	// Respond answers with the response an accepted SendResponse set.
	Respond int32 = 1
	// EndStream ends the stream after this chunk, in onChunk.
	EndStream int32 = 2
	// CannotDecide applies the Policy's failureMode.
	CannotDecide int32 = -1
)
