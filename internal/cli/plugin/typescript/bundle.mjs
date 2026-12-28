// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// What typescript.go runs on the author's Node.js, from standard input and in
// the directory of a TypeScript Plugin project. It checks the project's types
// with the project's own TypeScript, bundles src/plugin.ts with the project's
// own esbuild and answers with one JSON object on standard output: the packages
// the build misses, or the bundle. What the tools print goes to standard error,
// and a project that does not build exits 1.

import { spawnSync } from "node:child_process";
import { createRequire } from "node:module";
import { dirname, join } from "node:path";

const project = process.cwd();
const require = createRequire(join(project, "package.json"));

/** Each package the build uses, with the module it needs of it. */
const needs = {
  "@ruralz/pdk": "@ruralz/pdk/engine.wasm",
  esbuild: "esbuild",
  typescript: "typescript/package.json",
};

/**
 * The modules of the engine: the Host Functions, each a module of its own, and
 * ruralz:engine. Importing one does nothing by itself, so esbuild drops every
 * module that the script does not call into.
 */
const engineModules = {
  name: "ruralz",
  setup(build) {
    build.onResolve({ filter: /^ruralz:/ }, ({ path }) => ({
      path,
      external: true,
      sideEffects: false,
    }));
  },
};

/** Resolves the packages; those the project does not have come back as missing. */
function resolve() {
  const paths = {};
  const missing = [];
  for (const [name, module] of Object.entries(needs)) {
    try {
      paths[name] = require.resolve(module);
    } catch (error) {
      if (error.code !== "MODULE_NOT_FOUND") throw error;
      missing.push(name);
    }
  }
  return { paths, missing };
}

/** Checks the project's types, which esbuild only removes. */
function checked(typescript) {
  const tsc = join(dirname(typescript), require(typescript).bin.tsc);
  const { status, error } = spawnSync(process.execPath, [tsc, "--noEmit", "--project", project], {
    stdio: ["ignore", process.stderr.fd, process.stderr.fd],
  });
  if (error) throw error;
  return status === 0;
}

/** Bundles the script for the engine, which runs ECMAScript 2024. */
async function bundle(esbuild) {
  const { build, transform } = require(esbuild);
  const language = { format: "esm", target: "es2024", charset: "utf8", logLevel: "warning" };
  const { outputFiles, metafile } = await build({
    ...language,
    absWorkingDir: project,
    entryPoints: ["src/plugin.ts"],
    outfile: "plugin.js",
    bundle: true,
    write: false,
    metafile: true,
    platform: "neutral",
    mainFields: ["module", "main"],
    plugins: [engineModules],
  });
  // A bundle names the path of each module it holds in a comment. Printing it
  // once more drops them, so the script does not depend on where the project
  // and its packages are.
  const { code } = await transform(outputFiles[0].text, language);
  const { exports, imports } = metafile.outputs["plugin.js"];
  return { script: code, exports, imports: imports.map(({ path }) => path) };
}

try {
  const { paths, missing } = resolve();
  if (missing.length > 0) {
    process.stdout.write(JSON.stringify({ missing }));
  } else if (checked(paths.typescript)) {
    const script = await bundle(paths.esbuild);
    process.stdout.write(JSON.stringify({ ...script, engine: paths["@ruralz/pdk"] }));
  } else {
    process.exitCode = 1;
  }
} catch (error) {
  // esbuild has printed the errors it found in the project.
  if (error.errors === undefined) console.error(error.message);
  process.exitCode = 1;
}
