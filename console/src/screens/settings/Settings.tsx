// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { ScreenProps } from "../../app/screen";
import { Sections } from "../../app/Sections";
import { sections } from "./sections";

/** What Ruralz Control runs on: a viewer reads its health, and an admin operates it. */
export function Settings({ rest }: ScreenProps) {
  return <Sections title="Settings" path="settings" sections={sections} rest={rest} />;
}
