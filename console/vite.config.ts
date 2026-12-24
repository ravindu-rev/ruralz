// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { defineConfig } from "vitest/config";

// The production build writes the files internal/console embeds, over the
// committed placeholder page
// (docs/engineering/02-repository-layout-and-conventions.md, "Ruralz
// Console assets"). Its handler serves them under a Content-Security-Policy
// without inline script or style, so nothing is inlined.
export default defineConfig({
  base: "/console/",
  build: {
    outDir: "../internal/console/dist",
    emptyOutDir: true,
    assetsInlineLimit: 0,
    modulePreload: { polyfill: false },
    reportCompressedSize: false,
  },
  test: {
    environment: "jsdom",
    environmentOptions: { jsdom: { url: "https://control.example:8090/console/" } },
    include: ["src/**/*.test.{ts,tsx}"],
    setupFiles: ["src/test/setup.ts"],
    css: true,
    // A limit for a test that hangs, far above what any takes on a busy machine.
    testTimeout: 60_000,
    sequence: { shuffle: true },
    restoreMocks: true,
    unstubGlobals: true,
  },
});
