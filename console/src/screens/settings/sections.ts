// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Screen } from "../../app/screen";
import { Backups } from "./Backups";
import { ControlStore } from "./ControlStore";
import { Keys } from "./Keys";
import { Replicas } from "./Replicas";
import { Sources } from "./Sources";

/** The parts of Settings, each a module of its own. */
export const sections: readonly Screen[] = [
  { path: "replicas", title: "Replicas", reads: ["replicas.health"], Component: Replicas },
  {
    path: "control-store",
    title: "Control Store",
    reads: ["replicas.health"],
    Component: ControlStore,
  },
  { path: "sources", title: "Git source", reads: ["sources.list"], Component: Sources },
  { path: "keys", title: "Keys", reads: ["trust.get"], Component: Keys },
  { path: "backups", title: "Backups", reads: ["backup.list"], Component: Backups },
];
