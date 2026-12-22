// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useCallback, useSyncExternalStore } from "react";

/** Reports whether the window matches a media query, and renders again when that changes. */
export function useMedia(query: string): boolean {
  const subscribe = useCallback(
    (listener: () => void) => {
      const list = window.matchMedia(query);
      list.addEventListener("change", listener);
      return () => {
        list.removeEventListener("change", listener);
      };
    },
    [query],
  );
  return useSyncExternalStore(subscribe, () => window.matchMedia(query).matches);
}
