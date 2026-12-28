// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

/**
 * The TypeScript PDK's scaffold guest: the Plugin a new project starts from,
 * which needs no Capability (test/conformance/plugin).
 */

import { CONTINUE } from "@ruralz/pdk";
import type { PhaseResult } from "@ruralz/pdk";

export function configure(_config: unknown): boolean {
  return true;
}

export function onRequestHeaders(): PhaseResult {
  return CONTINUE;
}
