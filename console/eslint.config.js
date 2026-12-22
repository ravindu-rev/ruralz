// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { defineConfig } from "eslint/config";
import reactHooks from "eslint-plugin-react-hooks";
import tseslint from "typescript-eslint";

// The linter of Ruralz Console: typescript-eslint's strictest type-aware
// rules over every TypeScript file, React's rules of hooks, and the core
// rules below, which neither covers.
export default defineConfig({
  files: ["**/*.ts", "**/*.tsx"],
  extends: [
    tseslint.configs.strictTypeChecked,
    tseslint.configs.stylisticTypeChecked,
    reactHooks.configs.flat["recommended-latest"],
  ],
  languageOptions: {
    parserOptions: { projectService: true, tsconfigRootDir: import.meta.dirname },
  },
  linterOptions: { reportUnusedDisableDirectives: "error" },
  rules: {
    curly: "error",
    eqeqeq: "error",
    "no-alert": "error",
    "no-console": "error",
    "no-implicit-coercion": "error",
    "no-restricted-globals": [
      "error",
      { name: "fetch", message: "Call the REST API through src/api/client.ts." },
    ],
    // The Content-Security-Policy refuses inline script and style, and
    // markup built from a string is how an answer would inject either.
    "no-restricted-syntax": [
      "error",
      {
        selector: "JSXAttribute[name.name='dangerouslySetInnerHTML']",
        message: "Render elements, never markup from a string.",
      },
      {
        selector: "MemberExpression[property.name=/^(innerHTML|outerHTML|insertAdjacentHTML)$/]",
        message: "Render elements, never markup from a string.",
      },
      {
        selector: "JSXAttribute[name.name='style']",
        message: "Use a class of src/styles.",
      },
    ],
    "@typescript-eslint/restrict-template-expressions": ["error", { allowNumber: true }],
    "@typescript-eslint/switch-exhaustiveness-check": "error",
  },
});
