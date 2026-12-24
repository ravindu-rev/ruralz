// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useNow } from "../app/context";
import { localText, relativeText, utcText } from "./timeText";

/** A time in the browser's time zone and how long ago or how far away it is. */
export function Time({ value }: { value: string }) {
  const at = Date.parse(value);
  return (
    <time dateTime={value} title={utcText(at)}>
      <span>{localText(at)}</span> <span className="relative">{relativeText(at, useNow())}</span>
    </time>
  );
}

/** A time in the browser's time zone alone, for a list in which many follow each other. */
export function ExactTime({ value }: { value: string }) {
  const at = Date.parse(value);
  return (
    <time dateTime={value} title={utcText(at)}>
      <span>{localText(at)}</span>
    </time>
  );
}

/** How long ago or how far away a time is, where the exact time matters less. */
export function RelativeTime({ value }: { value: string }) {
  const at = Date.parse(value);
  return (
    <time dateTime={value} title={`${localText(at)}, ${utcText(at)}`}>
      {relativeText(at, useNow())}
    </time>
  );
}
