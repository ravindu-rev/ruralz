// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//! State of the guest's one thread.

/// A static of a guest, which runs one thread, so no other reaches it.
pub struct Local<T>(pub T);

unsafe impl<T> Sync for Local<T> {}
