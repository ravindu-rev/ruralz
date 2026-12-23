// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { expect, test, vi } from "vitest";
import { save } from "./save";

test("content is saved under its name, and let go once the browser has it", async () => {
  vi.useFakeTimers();
  const held = new Map<string, Blob>();
  vi.stubGlobal(
    "URL",
    Object.assign(URL, {
      createObjectURL: (blob: Blob) => {
        held.set("blob:1", blob);
        return "blob:1";
      },
      revokeObjectURL: (url: string) => {
        held.delete(url);
      },
    }),
  );
  const clicked: [string, string][] = [];
  vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (
    this: HTMLAnchorElement,
  ) {
    clicked.push([this.href, this.download]);
  });
  save(new Blob(["backup"]), "ruralz-control-1.bak");
  expect(clicked).toEqual([["blob:1", "ruralz-control-1.bak"]]);
  await expect(held.get("blob:1")?.text()).resolves.toBe("backup");
  vi.advanceTimersByTime(60_000);
  expect(held.size).toBe(0);
});
