// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { OperationName } from "../api/schema.gen";
import { usePrincipal } from "./context";
import { refusal } from "./permissions";

/** Tells which role the user lacks to see what an operation answers, and who gives it. */
export function Refused({ name }: { name: OperationName }) {
  return <p>{refusal(usePrincipal(), name)} An admin binds roles under Access.</p>;
}
