// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { expect, test, vi } from "vitest";
import { Router, hrefOf, pathOf } from "./router";

test.each([
  ["/console/", "", [], ""],
  ["/console", "", [], ""],
  ["/console/access/users", "?q=a", ["access", "users"], "?q=a"],
  ["/console/clusters/a%2Fb", "", ["clusters", "a/b"], ""],
  ["/console/clusters/%E0%A4%A", "", ["clusters", "%E0%A4%A"], ""],
  ["/console//audit/", "", ["audit"], ""],
  ["/other/audit", "", [], ""],
])("%s%s is %j", (path, search, segments, query) => {
  window.history.replaceState(null, "", path + search);
  expect(new Router().getSnapshot()).toEqual({ segments, search: query });
});

test("navigate adds an entry to the history", () => {
  // Without entries ahead, which a test that went back leaves and a new one drops.
  window.history.pushState(null, "", "/console/");
  const router = new Router();
  const listener = vi.fn();
  router.subscribe(listener);
  const { length } = window.history;
  router.navigate("/audit?action=user.changed");
  expect(window.location.pathname).toBe("/console/audit");
  expect(router.getSnapshot()).toEqual({ segments: ["audit"], search: "?action=user.changed" });
  expect(window.history).toHaveLength(length + 1);
  expect(listener).toHaveBeenCalledTimes(1);
});

test("navigate can replace the entry", () => {
  const router = new Router();
  const { length } = window.history;
  router.navigate("/audit", { replace: true });
  expect(window.history).toHaveLength(length);
  expect(router.getSnapshot().segments).toEqual(["audit"]);
});

test("the browser's Back button moves the Console while it listens", async () => {
  const router = new Router();
  const leave = router.subscribe(vi.fn());
  router.navigate("/access");
  router.navigate("/audit");
  window.history.back();
  await vi.waitFor(() => {
    expect(router.getSnapshot().segments).toEqual(["access"]);
  });
  leave();
  window.history.replaceState(null, "", "/console/settings");
  window.dispatchEvent(new PopStateEvent("popstate"));
  expect(router.getSnapshot().segments).toEqual(["access"]);
});

test("pathOf escapes its segments and leaves empty values out", () => {
  expect(pathOf([])).toBe("/");
  expect(pathOf(["clusters", "a/b"])).toBe("/clusters/a%2Fb");
  expect(pathOf(["audit"], { action: "", actor: "ann & bo" })).toBe("/audit?actor=ann+%26+bo");
  expect(hrefOf("/audit")).toBe("/console/audit");
});
