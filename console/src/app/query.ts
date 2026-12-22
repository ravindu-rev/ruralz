// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useLocation, useServices } from "./context";
import { pathOf } from "./router";

/** What selects a list, as it stands in the address. */
export interface Query<K extends string> {
  /** The value of each name, empty for none. */
  readonly values: Readonly<Record<K, string>>;
  /** Changes some values, in the address too, which adds nothing to the browser's history. */
  readonly change: (values: Partial<Readonly<Record<K, string>>>) => void;
}

/** Reads what selects a list from the address, so that a link and a reload keep it. */
export function useQuery<K extends string>(names: readonly K[]): Query<K> {
  const { segments, search } = useLocation();
  const { router } = useServices();
  const params = new URLSearchParams(search);
  const values = Object.fromEntries(names.map((name) => [name, params.get(name) ?? ""])) as Record<
    K,
    string
  >;
  return {
    values,
    change: (changed) => {
      router.navigate(pathOf(segments, { ...values, ...changed }), { replace: true });
    },
  };
}

/** Returns a value as one of those it may be, or undefined for any other one. */
export function oneOf<T extends string>(value: string, all: readonly T[]): T | undefined {
  return all.find((one) => one === value);
}

/** Returns the values that are given, as an operation takes them. */
export function given<T extends Readonly<Record<string, string | undefined>>>(
  values: T,
): { readonly [K in keyof T]?: Exclude<T[K], undefined> } {
  return Object.fromEntries(
    Object.entries(values).filter(([, value]) => value !== undefined && value !== ""),
  ) as { [K in keyof T]?: Exclude<T[K], undefined> };
}
