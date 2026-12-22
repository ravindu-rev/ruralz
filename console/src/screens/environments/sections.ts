// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Screen } from "../../app/screen";
import { Chain } from "./Chain";
import { Promotions } from "./Promotions";

/** The parts of Environments, each a module of its own. */
export const sections: readonly Screen[] = [
  { path: "chain", title: "Promotion chain", reads: ["environments.list"], Component: Chain },
  { path: "promotions", title: "Promotions", reads: ["promotions.list"], Component: Promotions },
];
