// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Screen } from "../../app/screen";
import { Nodes } from "./Nodes";

/** The enrolled Nodes, what each runs, and how one joins or leaves for good. */
export const nodesScreen: Screen = {
  path: "nodes",
  title: "Nodes",
  group: "Fleet",
  reads: ["nodes.list"],
  Component: Nodes,
};
