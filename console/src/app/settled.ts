// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useEffect, useState } from "react";

/** Returns a value once it has stayed for some milliseconds, the first one at once. */
export function useSettled<T>(value: T, wait: number): T {
  const [settled, setSettled] = useState(value);
  useEffect(() => {
    const timer = setTimeout(() => {
      setSettled(value);
    }, wait);
    return () => {
      clearTimeout(timer);
    };
  }, [value, wait]);
  return settled;
}
