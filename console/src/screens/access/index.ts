// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Screen } from "../../app/screen";
import { Access } from "./Access";

/** The users, their role bindings and the API tokens. */
export const accessScreen: Screen = {
  path: "access",
  title: "Access",
  group: "Security",
  reads: ["access.get"],
  Component: Access,
};
