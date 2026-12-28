// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// A stand-in for the host of the Plugin ABI, which runs a guest of the PDK on
// the engine: the ABI suite (test/conformance/plugin) runs guests on the host
// itself.

import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";

import { build } from "esbuild";

const root = fileURLToPath(new URL("..", import.meta.url));

/** The engine, as the package ships it. */
export const engine = new WebAssembly.Module(readFileSync(root + "dist/engine.wasm"));

/** The ABI's import module. */
export const abi = "ruralz.plugin.v1";

/** The errors of the ABI. */
export const [ABSENT, PHASE, BUDGET, LIMIT, UNAVAILABLE, INVALID, DENIED] = [
  -1, -2, -3, -4, -5, -6, -7,
];

const encoder = new TextEncoder();
const decoder = new TextDecoder();

/** The engine's modules, which have no side effects: a bundle drops the unused. */
const engineModules = {
  name: "engine",
  setup(build) {
    build.onResolve({ filter: /^ruralz:/ }, ({ path }) => ({
      path,
      external: true,
      sideEffects: false,
    }));
  },
};

/** Bundles TypeScript that imports the PDK as `ruralz plugin build` does. */
export async function bundle(source) {
  const out = await build({
    stdin: { contents: source, resolveDir: root, sourcefile: "src/plugin.ts", loader: "ts" },
    bundle: true,
    format: "esm",
    platform: "neutral",
    mainFields: ["module", "main"],
    target: "es2024",
    charset: "utf8",
    plugins: [engineModules],
    write: false,
    logLevel: "silent",
  });
  return out.outputFiles[0].text;
}

/**
 * One instance of the engine with a script. `functions` holds the Host
 * Functions the test defines, each called with its arguments read from memory:
 * a number is the function's result, and a string or bytes its output. A
 * function that is not defined is one the Plugin declares no Capability for.
 */
export class Guest {
  /** What the guest logged, each line as [level, text]. */
  logs = [];

  constructor(script, functions = {}) {
    const all = {
      log: (level, text) => {
        this.logs.push([level, decoder.decode(text)]);
        return 0;
      },
      ...functions,
    };
    const imports = {};
    for (const { name } of WebAssembly.Module.imports(engine)) {
      const f = all[name];
      imports[name] = f ? (...args) => signatures[name].call(this, f, args) : () => DENIED;
    }
    this.exports = new WebAssembly.Instance(engine, { [abi]: imports }).exports;
    if (script !== undefined) {
      this.#place(encoder.encode(script));
    }
  }

  /** Writes the script where the engine looks for it. */
  #place(script) {
    const { memory, rz_script: place } = this.exports;
    const at = memory.grow(Math.ceil((script.length + 1) / 65536)) * 65536;
    this.write(at, script);
    new DataView(memory.buffer).setUint32(place.value, at, true);
    new DataView(memory.buffer).setUint32(place.value + 4, script.length, true);
  }

  /** Evaluates the script and passes it a config; returns what the guest did. */
  start(config = "{}") {
    this.exports._initialize();
    return this.configure(config);
  }

  /** Passes the guest a config, JSON text. */
  configure(config) {
    const b = encoder.encode(config);
    const p = this.exports.rz_alloc(b.length);
    this.write(p, b);
    const r = this.exports.rz_configure(p, b.length);
    this.exports.rz_free(p);
    return r;
  }

  read(p, n) {
    return new Uint8Array(this.exports.memory.buffer, p >>> 0, n).slice();
  }

  write(p, b) {
    new Uint8Array(this.exports.memory.buffer).set(b, p >>> 0);
  }

  /** Follows the ABI's output protocol: nothing is written past `n` bytes. */
  output(v, o, n) {
    if (typeof v === "number") return v;
    const b = typeof v === "string" ? encoder.encode(v) : v;
    if (b.length <= n) this.write(o, b);
    return b.length;
  }

  /** Writes as many bytes as fit, for the functions that read a part. */
  part(v, o, n) {
    if (typeof v === "number") return v;
    const b = (typeof v === "string" ? encoder.encode(v) : v).subarray(0, n);
    this.write(o, b);
    return b.length;
  }

  /** Writes a 64-bit result. */
  int64(v, out) {
    if (typeof v === "number") return v;
    new DataView(this.exports.memory.buffer).setBigInt64(out, v, true);
    return 0;
  }

  /** Reports whether memory holds the bytes, or the text in either width. */
  holds(secret) {
    const memory = Buffer.from(this.exports.memory.buffer);
    if (typeof secret !== "string") return memory.includes(secret);
    return ["utf8", "latin1", "utf16le"].some((e) => memory.includes(Buffer.from(secret, e)));
  }
}

/** How each Host Function reads its arguments and returns its result. */
const signatures = {
  log(f, [level, p, l]) {
    return f(level, this.read(p, l));
  },
  clock_now(f, [out]) {
    return this.int64(f(), out);
  },
  random_bytes(f, [o, n]) {
    const v = f(n);
    if (typeof v === "number") return v;
    this.write(o, v);
    return 0;
  },
  request_info(f, [field, o, n]) {
    return this.output(f(field), o, n);
  },
  request_header_get(f, [p, l, o, n]) {
    return this.output(f(text(this, p, l)), o, n);
  },
  request_headers_list(f, [o, n]) {
    return this.output(f(), o, n);
  },
  request_header_set(f, [p, l, vp, vl]) {
    return f(text(this, p, l), this.read(vp, vl));
  },
  request_header_remove(f, [p, l]) {
    return f(text(this, p, l));
  },
  request_body_read(f, [offset, o, n]) {
    return this.part(f(offset), o, n);
  },
  request_body_replace(f, [p, l]) {
    return f(this.read(p, l));
  },
  consumer_info(f, [field, o, n]) {
    return this.output(f(field), o, n);
  },
  response_header_get(f, [p, l, o, n]) {
    return this.output(f(text(this, p, l)), o, n);
  },
  response_header_set(f, [p, l, vp, vl]) {
    return f(text(this, p, l), this.read(vp, vl));
  },
  response_body_read(f, [offset, o, n]) {
    return this.part(f(offset), o, n);
  },
  response_body_replace(f, [p, l]) {
    return f(this.read(p, l));
  },
  response_send(f, [status, p, l]) {
    return f(status, this.read(p, l));
  },
  chunk_read(f, [o, n, out]) {
    const { data, direction } = f(n);
    new DataView(this.exports.memory.buffer).setInt32(out, direction, true);
    return this.part(data, o, n);
  },
  chunk_replace(f, [p, l]) {
    return f(this.read(p, l));
  },
  context_get(f, [p, l, o, n]) {
    return this.output(f(text(this, p, l)), o, n);
  },
  context_set(f, [p, l, vp, vl]) {
    return f(text(this, p, l), this.read(vp, vl));
  },
  state_get(f, [p, l, o, n]) {
    return this.output(f(text(this, p, l)), o, n);
  },
  state_incr(f, [p, l, delta, ttl, out]) {
    return this.int64(f(text(this, p, l), delta, ttl), out);
  },
  metric_add(f, [p, l, value]) {
    return f(text(this, p, l), value);
  },
  crypto_digest(f, [alg, p, l, o, n]) {
    return this.output(f(alg, this.read(p, l)), o, n);
  },
  crypto_hmac(f, [alg, kp, kl, p, l, o, n]) {
    return this.output(f(alg, this.read(kp, kl), this.read(p, l)), o, n);
  },
  crypto_key_sign(f, [key, p, l, o, n]) {
    return this.output(f(key, this.read(p, l)), o, n);
  },
  crypto_key_verify(f, [key, p, l, sp, sl]) {
    return f(key, this.read(p, l), this.read(sp, sl));
  },
  crypto_key_hmac(f, [key, p, l, o, n]) {
    return this.output(f(key, this.read(p, l)), o, n);
  },
};

function text(guest, p, l) {
  return decoder.decode(guest.read(p, l));
}

/** Encodes a header list as the ABI does. */
export function headerList(fields) {
  const parts = fields.flat().map((v) => (typeof v === "string" ? encoder.encode(v) : v));
  const out = new Uint8Array(parts.reduce((n, p) => n + 4 + p.length, 0));
  let at = 0;
  for (const p of parts) {
    new DataView(out.buffer).setUint32(at, p.length, true);
    out.set(p, at + 4);
    at += 4 + p.length;
  }
  return out;
}
