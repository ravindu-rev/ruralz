// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { cleanup, configure } from "@testing-library/react";
import { afterEach, beforeEach, vi } from "vitest";
import { now, setWidth } from "./browser";
import "./overlay";

// How long a test waits for what never comes. What does come takes milliseconds, but a machine
// that is busy elsewhere may take a second over it, which must not fail a test.
configure({ asyncUtilTimeout: 10_000 });

// Every test starts at the Console's root in a wide window, with nothing kept from another test
// and at the same time.
beforeEach(() => {
  vi.useFakeTimers({ toFake: ["Date"], now });
  setWidth(100);
  window.localStorage.clear();
  window.history.replaceState(null, "", "/console/");
  document.title = "";
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
});
