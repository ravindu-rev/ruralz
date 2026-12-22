// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Screen } from "../app/screen";
import { accessScreen } from "./access";
import { auditScreen } from "./audit";
import { overviewScreen } from "./overview";
import { settingsScreen } from "./settings";

/** The screens of the Console, in the order of the navigation within their groups. */
export const screens: readonly Screen[] = [
  overviewScreen,
  accessScreen,
  auditScreen,
  settingsScreen,
];
