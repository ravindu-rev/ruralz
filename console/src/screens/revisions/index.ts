// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Screen } from "../../app/screen";
import { Revisions } from "./Revisions";

/** What every Environment built: where each Revision comes from and what it changes. */
export const revisionsScreen: Screen = {
  path: "revisions",
  title: "Revisions",
  group: "Delivery",
  reads: ["revisions.list"],
  Component: Revisions,
};
