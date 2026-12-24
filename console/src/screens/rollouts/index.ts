// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Screen } from "../../app/screen";
import { Rollouts } from "./Rollouts";

/** The Rollouts of Revisions to Clusters, how far each came, and what operators do about them. */
export const rolloutsScreen: Screen = {
  path: "rollouts",
  title: "Rollouts",
  group: "Delivery",
  reads: ["rollouts.list"],
  Component: Rollouts,
};
