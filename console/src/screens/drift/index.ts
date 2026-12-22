// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Screen } from "../../app/screen";
import { DriftList } from "./DriftList";

/** What runs that differs from what its sources say, and what operators do about a Node. */
export const driftScreen: Screen = {
  path: "drift",
  title: "Drift",
  group: "Fleet",
  reads: ["drift.list"],
  Component: DriftList,
};
