// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Screen } from "../../app/screen";
import { AuditLog } from "./AuditLog";

/** The audit log, its verification and its export. */
export const auditScreen: Screen = {
  path: "audit",
  title: "Audit log",
  group: "Security",
  reads: ["audit.list"],
  Component: AuditLog,
};
