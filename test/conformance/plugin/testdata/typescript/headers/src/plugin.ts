// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

/**
 * The TypeScript PDK's guest with only `request.headers.read`: it answers
 * CONTINUE when the authorization header is hidden from both header reads,
 * CANNOT_DECIDE when it can read it (test/conformance/plugin).
 */

import { CANNOT_DECIDE, CONTINUE, requestHeader, requestHeaders } from "@ruralz/pdk";
import type { PhaseResult } from "@ruralz/pdk";

export function onRequestHeaders(): PhaseResult {
  if (requestHeader("authorization") !== undefined) {
    return CANNOT_DECIDE;
  }
  return requestHeaders().some((h) => h.name === "authorization") ? CANNOT_DECIDE : CONTINUE;
}
