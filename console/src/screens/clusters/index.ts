// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Screen } from "../../app/screen";
import { Clusters } from "./Clusters";

/** The Clusters, what their Nodes run, and how to return one to an earlier Revision. */
export const clustersScreen: Screen = {
  path: "clusters",
  title: "Clusters",
  group: "Fleet",
  reads: ["clusters.list"],
  Component: Clusters,
};
