// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Screen } from "../../app/screen";
import { Access } from "./Access";

/** The users with their role bindings, API tokens and commit signing keys. */
export const accessScreen: Screen = {
  path: "access",
  title: "Access",
  group: "Security",
  reads: ["access.get"],
  Component: Access,
};
