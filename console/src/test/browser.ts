// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { vi } from "vitest";

/** When every test begins, a whole second as the Date header has it. */
export const now = Date.UTC(2026, 11, 22, 14, 0, 0);

const minute = 60_000;

/** Returns the RFC 3339 time some minutes from when the test began. */
export function inMinutes(minutes: number): string {
  return new Date(now + minutes * minute).toISOString();
}

let width = 0;
const watchers = new Set<() => void>();

/** Gives the window another width, in rem, which the media queries follow. */
export function setWidth(rem: number): void {
  width = rem;
  for (const watcher of watchers) {
    watcher();
  }
}

// jsdom has no matchMedia. This one knows the queries of src/ui/media.ts, (width < Nrem).
Object.defineProperty(window, "matchMedia", {
  value: (query: string) => {
    const limit = Number(/^\(width < ([0-9.]+)rem\)$/.exec(query)?.[1]);
    if (Number.isNaN(limit)) {
      throw new Error(`matchMedia knows no ${query}`);
    }
    return {
      matches: width < limit,
      addEventListener: (_: string, watcher: () => void) => watchers.add(watcher),
      removeEventListener: (_: string, watcher: () => void) => watchers.delete(watcher),
    };
  },
});

/** Hides or shows the tab. */
export function setHidden(hidden: boolean): void {
  vi.spyOn(document, "visibilityState", "get").mockReturnValue(hidden ? "hidden" : "visible");
  document.dispatchEvent(new Event("visibilitychange"));
}

/** Lets what waits for promises run, for the tests whose timers are fake. */
export async function settled(): Promise<void> {
  await vi.advanceTimersByTimeAsync(0);
}
