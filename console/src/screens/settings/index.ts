// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Screen } from "../../app/screen";
import { sections } from "./sections";
import { Settings } from "./Settings";

/** What Ruralz Control runs on: replicas, Control Store, sources, keys and backups. */
export const settingsScreen: Screen = {
  path: "settings",
  title: "Settings",
  group: "Operations",
  reads: sections.flatMap(({ reads }) => reads),
  Component: Settings,
};
