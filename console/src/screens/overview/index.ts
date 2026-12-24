// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Screen } from "../../app/screen";
import { Overview } from "./Overview";

/** The screen the Console opens with, which every user has. */
export const overviewScreen: Screen = {
  path: "",
  title: "Overview",
  reads: [],
  Component: Overview,
};
