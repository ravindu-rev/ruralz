// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { createContext } from "react";

/**
 * The most room that a table has where it stands, however wide the window is: that of a page in a
 * window this wide, in rem. A page sets no limit, and a dialog, which grows to a width of its own,
 * does.
 */
export const RoomContext = createContext(Number.POSITIVE_INFINITY);
