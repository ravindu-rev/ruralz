// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Screen } from "../app/screen";
import { accessScreen } from "./access";
import { auditScreen } from "./audit";
import { clustersScreen } from "./clusters";
import { driftScreen } from "./drift";
import { editorScreen } from "./editor";
import { environmentsScreen } from "./environments";
import { nodesScreen } from "./nodes";
import { overviewScreen } from "./overview";
import { pluginsScreen } from "./plugins";
import { revisionsScreen } from "./revisions";
import { revocationsScreen } from "./revocations";
import { rolloutsScreen } from "./rollouts";
import { settingsScreen } from "./settings";

/** The screens of the Console, in the order of the navigation within their groups. */
export const screens: readonly Screen[] = [
  overviewScreen,
  environmentsScreen,
  revisionsScreen,
  rolloutsScreen,
  editorScreen,
  clustersScreen,
  nodesScreen,
  driftScreen,
  pluginsScreen,
  revocationsScreen,
  accessScreen,
  auditScreen,
  settingsScreen,
];
