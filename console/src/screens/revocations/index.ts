// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Screen } from "../../app/screen";
import { Revocations } from "./Revocations";

/** The credentials that the Nodes of each Cluster refuse before those end by themselves. */
export const revocationsScreen: Screen = {
  path: "revocations",
  title: "Revocations",
  group: "Security",
  reads: ["revocations.list"],
  Component: Revocations,
};
