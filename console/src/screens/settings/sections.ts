// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Screen } from "../../app/screen";
import { ControlStore } from "./ControlStore";
import { Replicas } from "./Replicas";

/** The parts of Settings, each a module of its own. */
export const sections: readonly Screen[] = [
  { path: "replicas", title: "Replicas", reads: ["replicas.health"], Component: Replicas },
  {
    path: "control-store",
    title: "Control Store",
    reads: ["replicas.health"],
    Component: ControlStore,
  },
];
