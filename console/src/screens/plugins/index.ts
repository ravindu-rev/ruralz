// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Screen } from "../../app/screen";
import { Plugins } from "./Plugins";

/** The Plugins that a Revision holds, what each may do and who signed it. */
export const pluginsScreen: Screen = {
  path: "plugins",
  title: "Plugins",
  group: "Fleet",
  reads: ["revisions.resources.list"],
  Component: Plugins,
};
