// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Screen } from "../../app/screen";
import { Editor } from "./Editor";

/** The Bundle editor: the files of an Environment's Bundle, the check of an edit and its submission. */
export const editorScreen: Screen = {
  path: "editor",
  title: "Bundle editor",
  group: "Delivery",
  reads: ["changes.files"],
  Component: Editor,
};
