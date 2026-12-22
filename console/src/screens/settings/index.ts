// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Screen } from "../../app/screen";
import { sections } from "./sections";
import { Settings } from "./Settings";

/** The replicas and the Control Store of Ruralz Control. */
export const settingsScreen: Screen = {
  path: "settings",
  title: "Settings",
  group: "Operations",
  reads: sections.flatMap(({ reads }) => reads),
  Component: Settings,
};
