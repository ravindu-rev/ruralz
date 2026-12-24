// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Screen } from "../../app/screen";
import { Environments } from "./Environments";
import { sections } from "./sections";

/** The promotion chain and the promotions. */
export const environmentsScreen: Screen = {
  path: "environments",
  title: "Environments",
  group: "Delivery",
  reads: sections.flatMap(({ reads }) => reads),
  Component: Environments,
};
