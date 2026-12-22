// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

/** How long the browser has to begin saving, in milliseconds, before the content is let go. */
const held = 60_000;

/** Saves content as a file of the user's device, where the browser puts downloads. */
export function save(content: Blob, name: string): void {
  const url = URL.createObjectURL(content);
  const link = document.createElement("a");
  link.href = url;
  link.download = name;
  link.click();
  setTimeout(() => {
    URL.revokeObjectURL(url);
  }, held);
}
