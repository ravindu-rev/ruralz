// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { HeldOnlineKey } from "../../api/schema.gen";
import type { State } from "../../ui/Badge";

/** What each state of an online key means. */
export const keyStates: Readonly<
  Record<HeldOnlineKey["state"], State & { readonly meaning: string }>
> = {
  active: { tone: "ok", text: "Active", meaning: "Signs everything." },
  pending: {
    tone: "info",
    text: "Pending",
    meaning: "Signs once every connected Node has the accepted anchor set.",
  },
  new: { tone: "warn", text: "New", meaning: "Waits for an anchor set that adds it." },
  retiring: {
    tone: "neutral",
    text: "Retiring",
    meaning: "Signs nothing more, and goes once no Node and no signature names it.",
  },
};
