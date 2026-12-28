// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// The PDK on the engine: what a script sees of every Host Function, and what
// becomes of its results, exceptions, promises and memory.

import assert from "node:assert/strict";
import { test } from "node:test";

import {
  ABSENT,
  BUDGET,
  DENIED,
  Guest,
  INVALID,
  LIMIT,
  PHASE,
  UNAVAILABLE,
  abi,
  bundle,
  engine,
  headerList,
} from "./host.mjs";

const ERROR = 3;
/** The result that stands for none, which the host refuses. */
const NO_RESULT = 0x7fffffff;

/**
 * Runs `body` as onRequestHeaders with every name of the PDK in scope, and
 * returns the guest and what `out` collected, converted to text.
 */
async function run(body, functions, config) {
  const lines = [];
  const g = new Guest(
    await bundle(`
      import * as pdk from "@ruralz/pdk";
      const {
        Alg, ConsumerInfoField, Direction, Err, HostError, Key, Level, RequestInfoField,
      } = pdk;
      const show = (v) =>
        v instanceof Uint8Array ? "[" + v.join() + "]"
        : typeof v === "bigint" ? v + "n"
        : typeof v === "string" ? JSON.stringify(v)
        : Array.isArray(v) ? "(" + v.map(show).join(" ") + ")"
        : typeof v === "object" && v !== null
          ? "{" + Object.entries(v).map(([k, x]) => k + ":" + show(x)).join(" ") + "}"
        : String(v);
      const out = (...v) => pdk.log(Level.Debug, v.map(show).join(" "));
      let config;
      export function configure(c) { config = c; }
      export function onRequestHeaders() { ${body}; return pdk.CONTINUE; }
    `),
    {
      log: (level, b) => {
        const line = new TextDecoder().decode(b);
        if (level === 0) lines.push(line);
        else g.logs.push([level, line]);
        return 0;
      },
      ...functions,
    },
  );
  assert.equal(g.start(config), 0, "rz_configure");
  return { g, lines, result: () => g.exports.rz_on_request_headers() };
}

/** Runs `body` once and returns what it wrote with `out`. */
async function output(body, functions, config) {
  const r = await run(body, functions, config);
  const result = r.result();
  assert.deepEqual([result, r.g.logs], [0, []]);
  return r.lines;
}

test("the engine imports the Host Functions and exports the ABI", () => {
  const imports = WebAssembly.Module.imports(engine);
  assert.deepEqual(
    new Set(imports.map((i) => i.module + " " + i.kind)),
    new Set([abi + " function"]),
  );
  assert.equal(imports.length, 28);
  const exports = WebAssembly.Module.exports(engine).map((e) => e.name);
  for (const name of [
    "memory",
    "rz_script",
    "_initialize",
    "rz_abi_version",
    "rz_alloc",
    "rz_free",
    "rz_configure",
    "rz_on_request_headers",
    "rz_on_request_body",
    "rz_on_route",
    "rz_on_upstream_request",
    "rz_on_upstream_response_headers",
    "rz_on_upstream_response_body",
    "rz_on_response",
    "rz_on_log",
    "rz_on_chunk",
  ]) {
    assert.ok(exports.includes(name), name);
  }
  assert.ok(!exports.includes("_start"));
  assert.equal(new Guest().exports.rz_abi_version(), 1);
});

test("a bundle imports the Host Functions its script uses, and no other", async () => {
  const modules = (script) =>
    [...script.matchAll(/^import .* from "(ruralz:\w+)";$/gm)].map((m) => m[1]);
  assert.deepEqual(modules(await bundle("export const onLog = () => 0;")), []);
  assert.deepEqual(
    modules(
      await bundle(`
        import * as pdk from "@ruralz/pdk";
        import { Key, clockNow, log } from "@ruralz/pdk";
        const unused = () => clockNow();
        export function onLog() { log(1, "x"); return pdk.contextGet("k") === undefined ? pdk.CONTINUE : pdk.RESPOND; }`),
    ),
    ["ruralz:context_get", "ruralz:log"],
  );
});

test("a Host Function takes its arguments and returns its result", async (t) => {
  const binary = new Uint8Array([0, 255, 0xc3, 0x28, 10]);
  /** Each case: the body, the Host Functions, and what the body showed. */
  const cases = {
    log: [
      `pdk.log(Level.Info, "caf\\u00e9 \\u{1f600}"); out("done")`,
      {},
      ['"done"'],
      [[1, "café 😀"]],
    ],
    clockNow: [
      `out(pdk.clockNow())`,
      { clock_now: () => 1_800_000_000_123_456_789n },
      ["1800000000123456789n"],
    ],
    randomBytes: [
      `out(pdk.randomBytes(3), pdk.randomBytes(0))`,
      { random_bytes: (n) => new Uint8Array(n).fill(7) },
      ["[7,7,7] []"],
    ],
    requestInfo: [
      `out(pdk.requestInfo(RequestInfoField.Path), pdk.requestInfo(RequestInfoField.Route))`,
      { request_info: (f) => ["", "", "", "/a b", "", "", "route"][f] },
      ['"/a b" "route"'],
    ],
    requestHeader: [
      `out(pdk.requestHeader("x-a"), pdk.requestHeader("x-none"), pdk.requestHeader("x-bin"),
        pdk.requestHeaderBytes("x-bin"), pdk.requestHeaderBytes("x-none"), pdk.requestHeader("x-empty"))`,
      {
        request_header_get: (n) => ({ "x-a": "é, b", "x-bin": binary, "x-empty": "" })[n] ?? ABSENT,
      },
      ['"é, b" undefined "\\u0000��(\\n" [0,255,195,40,10] undefined ""'],
    ],
    "requestHeader past the first buffer": [
      `out(pdk.requestHeader("x-long").length)`,
      { request_header_get: () => "v".repeat(5000) },
      ["5000"],
    ],
    requestHeaders: [
      `out(pdk.requestHeaders()); out(pdk.requestHeadersBytes())`,
      {
        request_headers_list: () =>
          headerList([
            ["accept", "*/*"],
            ["x-bin", binary],
            ["x-empty", ""],
          ]),
      },
      [
        '({name:"accept" value:"*/*"} {name:"x-bin" value:"\\u0000��(\\n"} {name:"x-empty" value:""})',
        '({name:"accept" value:[42,47,42]} {name:"x-bin" value:[0,255,195,40,10]} {name:"x-empty" value:[]})',
      ],
    ],
    consumerInfo: [
      `out(JSON.parse(pdk.consumerInfo(ConsumerInfoField.Tags)), pdk.consumerInfo(ConsumerInfoField.Tier))`,
      { consumer_info: (f) => (f === 2 ? '["a","b"]' : ABSENT) },
      ['("a" "b") undefined'],
    ],
    responseHeader: [
      `out(pdk.responseHeader("x-a"), pdk.responseHeaderBytes("x-a"), pdk.responseHeader("x-b"))`,
      { response_header_get: (n) => (n === "x-a" ? "ok" : ABSENT) },
      ['"ok" [111,107] undefined'],
    ],
    contextGet: [
      `out(pdk.contextGet("k"), pdk.contextGetBytes("k"), pdk.contextGet("none"))`,
      { context_get: (k) => (k === "k" ? "v" : ABSENT) },
      ['"v" [118] undefined'],
    ],
    stateGet: [
      `out(pdk.stateGet("k"), pdk.stateGet("none"))`,
      { state_get: (k) => (k === "k" ? "42" : ABSENT) },
      ['"42" undefined'],
    ],
    readChunk: [
      `const c = pdk.readChunk(); out(c, c.direction === Direction.UpstreamToClient)`,
      {
        chunk_read: ((left) => (n) => {
          const data = left.subarray(0, n);
          left = left.subarray(data.length);
          return { data, direction: 1 };
        })(new Uint8Array([1, 0, 2])),
      },
      ["{data:[1,0,2] direction:1} true"],
    ],
    digest: [
      `out(pdk.digest(Alg.Sha256, "abc"), pdk.digest(Alg.Sha512, new Uint8Array([9])))`,
      { crypto_digest: (a, b) => new Uint8Array([a, ...b]) },
      ["[1,97,98,99] [3,9]"],
    ],
    hmac: [
      `out(pdk.hmac(Alg.Sha384, "k", "in"))`,
      { crypto_hmac: (a, k, b) => new Uint8Array([a, ...k, 0, ...b]) },
      ["[2,107,0,105,110]"],
    ],
    Key: [
      `const k = new Key(5);
       out(k.sign("a"), k.hmac(new Uint8Array([1])), k.verify("a", "good"), k.verify("a", "bad"), k.handle)`,
      {
        crypto_key_sign: (k, b) => new Uint8Array([k, ...b]),
        crypto_key_hmac: (k, b) => new Uint8Array([k, k, ...b]),
        crypto_key_verify: (_, __, s) => (s.length === 4 ? 0 : INVALID),
      },
      ["[5,97] [5,5,1] true false 5"],
    ],
  };
  for (const [name, [body, functions, want, logs = []]] of Object.entries(cases)) {
    await t.test(name, async () => {
      const r = await run(body, functions);
      assert.equal(r.result(), 0, JSON.stringify(r.g.logs));
      assert.deepEqual([r.lines, r.g.logs], [want, logs]);
    });
  }
});

test("a write passes what the script gave, a string as UTF-8", async (t) => {
  const seen = [];
  const record =
    (name) =>
    (...args) => {
      seen.push([name, ...args.map((a) => (a instanceof Uint8Array ? [...a] : a))]);
      return 0;
    };
  const cases = {
    setRequestHeader: [
      `pdk.setRequestHeader("x-a", "é"); pdk.setRequestHeader("x-b", new Uint8Array([0, 255]))`,
      ["request_header_set", "x-a", [195, 169]],
      ["request_header_set", "x-b", [0, 255]],
    ],
    removeRequestHeader: [`pdk.removeRequestHeader("x-a")`, ["request_header_remove", "x-a"]],
    replaceRequestBody: [
      `pdk.replaceRequestBody("a\\ud800b\\0"); pdk.replaceRequestBody(new Uint8Array())`,
      ["request_body_replace", [97, 239, 191, 189, 98, 0]],
      ["request_body_replace", []],
    ],
    "replaceRequestBody with a part of a buffer": [
      `pdk.replaceRequestBody(new Uint8Array([1, 2, 3, 4]).subarray(1, 3))`,
      ["request_body_replace", [2, 3]],
    ],
    setResponseHeader: [`pdk.setResponseHeader("x-a", "1")`, ["response_header_set", "x-a", [49]]],
    replaceResponseBody: [`pdk.replaceResponseBody("ok")`, ["response_body_replace", [111, 107]]],
    sendResponse: [
      `pdk.sendResponse(451, "no"); pdk.sendResponse(204)`,
      ["response_send", 451, [110, 111]],
      ["response_send", 204, []],
    ],
    "sendResponse with a status that is no u16": [
      `pdk.sendResponse(70000); pdk.sendResponse(200.5); pdk.sendResponse(-1)`,
      ["response_send", 0, []],
      ["response_send", 0, []],
      ["response_send", 0, []],
    ],
    replaceChunk: [`pdk.replaceChunk("c")`, ["chunk_replace", [99]]],
    contextSet: [`pdk.contextSet("k\\u{1f511}", "v")`, ["context_set", "k🔑", [118]]],
    metricAdd: [
      `pdk.metricAdd("hits", 2); pdk.metricAdd("hits", -(2n ** 63n))`,
      ["metric_add", "hits", 2n],
      ["metric_add", "hits", -(2n ** 63n)],
    ],
  };
  const functions = Object.fromEntries(
    [...new Set(Object.values(cases).flatMap(([, ...calls]) => calls.map(([n]) => n)))].map((n) => [
      n,
      record(n),
    ]),
  );
  for (const [name, [body, ...want]] of Object.entries(cases)) {
    await t.test(name, async () => {
      seen.length = 0;
      await output(body, functions);
      assert.deepEqual(seen, want);
    });
  }
});

test("a body is read whole or in parts", async () => {
  const body = Uint8Array.from({ length: 10_000 }, (_, i) => i);
  const read = (offset) => body.subarray(Number(offset));
  const source = (all, part) => `
    const whole = pdk.${all}();
    let sum = 0;
    for (const b of whole) sum += b;
    out(whole.length, sum, pdk.${part}(4, 3), pdk.${part}(9999n, 10), pdk.${part}(10000, 10), pdk.${part}(0, 0))`;
  const want = [`10000 ${body.reduce((a, b) => a + b, 0)} [4,5,6] [15] [] []`];
  assert.deepEqual(
    await output(source("requestBody", "readRequestBody"), { request_body_read: read }),
    want,
  );
  assert.deepEqual(
    await output(source("responseBody", "readResponseBody"), { response_body_read: read }),
    want,
  );
});

test("a State Store increment takes and returns 64-bit integers", async () => {
  const seen = [];
  const lines = await output(
    `out(pdk.stateIncr("k", 2, 60000), pdk.stateIncr("k", 2n ** 63n - 1n, 1n))`,
    {
      state_incr: (k, delta, ttl) => {
        seen.push([k, delta, ttl]);
        return 2n ** 62n + 1n;
      },
    },
  );
  assert.deepEqual(lines, ["4611686018427387905n 4611686018427387905n"]);
  assert.deepEqual(seen, [
    ["k", 2n, 60000n],
    ["k", 2n ** 63n - 1n, 1n],
  ]);
});

test("text converts to UTF-8 and back", async () => {
  assert.deepEqual(
    await output(`
      out(pdk.encodeText("a\\u0000é\\u{1f600}"), pdk.encodeText("\\ud800x\\udc00"), pdk.encodeText(""));
      out(pdk.decodeText(new Uint8Array([97, 0, 195, 169])), pdk.decodeText(new Uint8Array([237, 160, 128, 255])),
        pdk.decodeText(new Uint8Array([240, 159, 152, 120])), pdk.decodeText(new Uint8Array()));
      const all = Uint8Array.from({ length: 256 }, (_, i) => i);
      out(pdk.decodeText(all).length, pdk.decodeText(pdk.encodeText("日本語")) === "日本語")`),
    [
      "[97,0,195,169,240,159,152,128] [239,191,189,120,239,191,189] []",
      '"a\\u0000é" "����" "�x" ""',
      "256 true",
    ],
  );
});

test("an error of the host throws a HostError with the ABI's constant", async () => {
  const codes = { ABSENT, PHASE, BUDGET, LIMIT, UNAVAILABLE, INVALID, DENIED, UNKNOWN: -99 };
  const { g, lines, result } = await run(
    `for (const code of [${Object.values(codes).join()}]) {
       try { pdk.setRequestHeader(String(code), "v"); out("none"); } catch (e) {
         out(e instanceof HostError, e instanceof Error, e.name, e.code, e.hostFunction, e.message, pdk.sticky(e));
       }
     }
     out(Err.Absent, Err.Denied, pdk.sticky(new Error("x")), pdk.sticky(undefined))`,
    { request_header_set: (name) => Number(name) },
  );
  result();
  const line = (code, message, sticky) =>
    `true true "HostError" ${code} "request_header_set" "request_header_set: ${message}" ${sticky}`;
  assert.deepEqual(lines, [
    line(-1, "absent", false),
    line(-2, "not valid in this Phase", true),
    line(-3, "budget exhausted", true),
    line(-4, "limit reached", false),
    line(-5, "unavailable", false),
    line(-6, "invalid argument", false),
    line(-7, "Capability not granted", true),
    line(0, "unknown error", false),
    "-1 -7 false false",
  ]);
  assert.deepEqual(g.logs, [
    [ERROR, "onRequestHeaders: request_header_set: not valid in this Phase"],
  ]);
});

test("an argument of the wrong type or range throws before any call", async (t) => {
  const never = () => assert.fail("the host was called");
  const functions = Object.fromEntries(
    [
      "request_info",
      "request_header_get",
      "request_header_set",
      "request_body_read",
      "random_bytes",
      "state_incr",
      "metric_add",
      "crypto_digest",
      "crypto_key_sign",
    ].map((n) => [n, never]),
  );
  // The engine seeds itself at the start.
  functions.random_bytes = (n) => (n === 8 || n > 16 || n === 0 ? new Uint8Array(n) : never());
  const cases = {
    "pdk.requestHeader(5)": "TypeError: a name, key or message is a string",
    "pdk.requestHeader()": "TypeError: a name, key or message is a string",
    'pdk.setRequestHeader("a", 5)': "TypeError: data is a string or a Uint8Array",
    'pdk.setRequestHeader("a", null)': "TypeError: data is a string or a Uint8Array",
    'pdk.setRequestHeader("a", new Uint16Array(1))': "TypeError: data is a string or a Uint8Array",
    "pdk.log(9, 'x')": "TypeError: a level, field or algorithm is a constant of the PDK",
    "pdk.requestInfo('path')": "TypeError: a level, field or algorithm is a constant of the PDK",
    "pdk.digest(1.5, 'x')": "TypeError: a level, field or algorithm is a constant of the PDK",
    "new Key('k').sign('x')": "TypeError: a key is a handle the config holds",
    "new Key(2 ** 40).sign('x')": "TypeError: a key is a handle the config holds",
    "pdk.randomBytes(-1)": "RangeError: a length is an integer from 0 to 2^31-1",
    "pdk.randomBytes(1.5)": "RangeError: a length is an integer from 0 to 2^31-1",
    "pdk.readRequestBody(0, 2 ** 31)": "RangeError: a length is an integer from 0 to 2^31-1",
    "pdk.readRequestBody('0', 1)": "TypeError: an amount is a number or a bigint",
    "pdk.metricAdd('m', 1.5)": "RangeError: an amount is an integer from -2^63 to 2^63-1",
    "pdk.metricAdd('m', NaN)": "RangeError: an amount is an integer from -2^63 to 2^63-1",
    "pdk.metricAdd('m', 2 ** 63)": "RangeError: an amount is an integer from -2^63 to 2^63-1",
    "pdk.stateIncr('k', 2n ** 63n, 1)": "RangeError: an amount is an integer from -2^63 to 2^63-1",
    "pdk.stateIncr('k', 1, -(2n ** 63n) - 1n)":
      "RangeError: an amount is an integer from -2^63 to 2^63-1",
  };
  for (const [call, want] of Object.entries(cases)) {
    await t.test(call, async () => {
      assert.deepEqual(await output(`try { ${call}; } catch (e) { out(String(e)); }`, functions), [
        JSON.stringify(want),
      ]);
    });
  }
});

/** Runs an onRequestHeaders of its own, not wrapped as `run` does. */
async function phase(source, functions) {
  const g = new Guest(await bundle(`import * as pdk from "@ruralz/pdk"; ${source}`), functions);
  assert.equal(g.start(), 0, "rz_configure");
  return g;
}

const handler = (body, async = "") => `export ${async} function onRequestHeaders() { ${body} }`;

test("the result of a Phase is the number its function returns", async () => {
  for (const n of ["CONTINUE", "RESPOND", "END_STREAM", "CANNOT_DECIDE"]) {
    const g = await phase(handler(`return pdk.${n};`));
    assert.equal(
      g.exports.rz_on_request_headers(),
      { CONTINUE: 0, RESPOND: 1, END_STREAM: 2, CANNOT_DECIDE: -1 }[n],
    );
    assert.deepEqual(g.logs, []);
  }
  assert.equal((await phase(handler("return 7;"))).exports.rz_on_request_headers(), 7);
});

test("a function that returns no result fails the call", async (t) => {
  for (const [body, what] of [
    ["", "no Phase result, such as CONTINUE"],
    ['return "0";', "no Phase result, such as CONTINUE"],
    ["return 0.5;", "no Phase result, such as CONTINUE"],
    ["return 2 ** 31;", "no Phase result, such as CONTINUE"],
    ["return new Promise(() => {});", "a promise that nothing settles"],
  ]) {
    await t.test(body || "nothing", async () => {
      const g = await phase(handler(body));
      assert.equal(g.exports.rz_on_request_headers(), NO_RESULT);
      assert.deepEqual(g.logs, [[ERROR, "onRequestHeaders: the handler returned " + what]]);
    });
  }
});

test("a function may be async, and its promises settle within the call", async () => {
  const g = await phase(
    handler(
      `const v = await Promise.all([1, Promise.resolve(2)]);
       await new Promise((done) => queueMicrotask(done));
       return v[1] - 1;`,
      "async",
    ),
  );
  assert.equal(g.exports.rz_on_request_headers(), 1);
  assert.deepEqual(g.logs, []);
});

test("an uncaught error of the host cannot decide and keeps the instance", async () => {
  let left = 1;
  const g = await phase(
    `let calls = 0; ${handler('calls++; pdk.stateGet("k"); return calls === 2 ? 0 : 7;')}`,
    {
      state_get: () => (left-- > 0 ? UNAVAILABLE : "1"),
    },
  );
  assert.equal(g.exports.rz_on_request_headers(), -1);
  assert.equal(g.logs.length, 1);
  assert.match(
    g.logs[0][1],
    /^onRequestHeaders: HostError: state_get: unavailable\n    at state_get \(native\)\n/,
  );
  assert.match(g.logs[0][1], /\n    at onRequestHeaders \(plugin\.js:\d+:\d+\)$/);
  assert.equal(g.exports.rz_on_request_headers(), 0);
});

test("a sticky error ends the call although the script goes on", async (t) => {
  for (const [code, text] of [
    [PHASE, "not valid in this Phase"],
    [BUDGET, "budget exhausted"],
    [DENIED, "Capability not granted"],
  ]) {
    await t.test(text, async () => {
      let left = 1;
      const g = await phase(
        handler('try { pdk.replaceRequestBody("x"); } catch {} return pdk.CONTINUE;'),
        {
          request_body_replace: () => (left-- > 0 ? code : 0),
        },
      );
      assert.equal(g.exports.rz_on_request_headers(), -1);
      assert.deepEqual(g.logs, [[ERROR, "onRequestHeaders: request_body_replace: " + text]]);
      assert.equal(g.exports.rz_on_request_headers(), 0, "the next call");
    });
  }
  await t.test("an advisory one does not", async () => {
    const g = await phase(
      handler('try { pdk.replaceRequestBody("x"); } catch {} return pdk.CONTINUE;'),
      {
        request_body_replace: () => LIMIT,
      },
    );
    assert.equal(g.exports.rz_on_request_headers(), 0);
    assert.deepEqual(g.logs, []);
  });
});

test("any other uncaught exception traps after a line that tells it", async (t) => {
  for (const [name, body, want, async = ""] of [
    [
      "an Error",
      `throw new TypeError("boom");`,
      /^onRequestHeaders: TypeError: boom\n    at onRequestHeaders \(plugin\.js:\d+:\d+\)$/,
    ],
    [
      "an undefined name",
      `return missing;`,
      /^onRequestHeaders: ReferenceError: missing is not defined\n/,
    ],
    ["a string", `throw "text \\ud800";`, /^onRequestHeaders: text \ufffd$/],
    ["null", `throw null;`, /^onRequestHeaders: null$/],
    [
      "an object without text",
      `throw { toString() { throw 1; } };`,
      /^onRequestHeaders: an exception without a text$/,
    ],
    [
      "a rejection",
      `await null; throw new Error("late");`,
      /^onRequestHeaders: Error: late\n/,
      "async",
    ],
    [
      "a rejection nothing handles",
      `Promise.reject(new Error("lost")); return 0;`,
      /^onRequestHeaders: Error: lost\n/,
    ],
    [
      "endless recursion",
      `const f = (n) => f(n + 1) + 1; return f(0);`,
      /^onRequestHeaders: RangeError: Maximum call stack size exceeded\n    at f \(plugin\.js:/,
    ],
  ]) {
    await t.test(name, async () => {
      const g = await phase(handler(body, async));
      assert.throws(() => g.exports.rz_on_request_headers(), WebAssembly.RuntimeError);
      assert.equal(g.logs.length, 1);
      assert.equal(g.logs[0][0], ERROR);
      assert.match(g.logs[0][1], want);
    });
  }
  await t.test("a handled rejection does not", async () => {
    const g = await phase(
      handler(`const p = Promise.reject(new Error("kept")); p.catch(() => {}); return 0;`),
    );
    assert.equal(g.exports.rz_on_request_headers(), 0);
    assert.deepEqual(g.logs, []);
  });
});

test("configure accepts or refuses the config", async (t) => {
  const config = '{"list":[1,2.5,"é"],"nested":{"n":null}}';
  for (const [name, source, want, logs] of [
    ["no configure", handler("return 0;"), 0, []],
    [
      "nothing returned",
      `export function configure(c) { pdk.log(1, JSON.stringify(c)); }`,
      0,
      [[1, config]],
    ],
    ["true", `export function configure() { return true; }`, 0, []],
    ["false", `export const configure = () => false;`, 1, []],
    ["async", `export async function configure() { await null; return false; }`, 1, []],
    [
      "an exception",
      `export function configure(c) { return c.none.x; }`,
      1,
      /^configure: TypeError: /,
    ],
    [
      "a denied Host Function",
      `export function configure() { try { pdk.digest(1, ""); } catch {} }`,
      1,
      /^configure: crypto_digest: Capability not granted$/,
    ],
  ]) {
    await t.test(name, async () => {
      const g = new Guest(await bundle(`import * as pdk from "@ruralz/pdk"; ${source}`));
      assert.equal(g.start(config), want);
      if (Array.isArray(logs)) assert.deepEqual(g.logs, logs);
      else assert.match(g.logs[0][1], logs);
    });
  }
});

test("a script that does not load traps after a line that tells why", async (t) => {
  for (const [name, script, want] of [
    ["no script", undefined, /^plugin\.js: the module holds no script$/],
    ["a syntax error", "export function (", /^plugin\.js: SyntaxError: /],
    ["an exception", 'throw new Error("top");', /^plugin\.js: Error: top\n/],
    ["a rejection", 'await null; throw new Error("top");', /^plugin\.js: Error: top\n/],
    [
      "a promise nothing settles",
      "await new Promise(() => {});",
      /^plugin\.js: TypeError: the script awaits a promise that nothing settles/,
    ],
    [
      "a module it does not hold",
      'import "node:fs";',
      /^plugin\.js: ReferenceError: there is no module 'node:fs'$/,
    ],
    [
      "a Host Function it does not hold",
      'import "ruralz:socket_open";',
      /^plugin\.js: ReferenceError: there is no module 'ruralz:socket_open'$/,
    ],
    [
      "a name a module does not export",
      'import { state_incr } from "ruralz:state_get";',
      /^plugin\.js: SyntaxError: /,
    ],
    [
      "a Phase that is no function",
      "export const onLog = 0;",
      /^plugin\.js: TypeError: an export named as a Phase, or configure, is a function/,
    ],
    [
      "a denied Host Function",
      'import { state_get } from "ruralz:state_get"; try { state_get("k"); } catch {}',
      /^plugin\.js: state_get: Capability not granted$/,
    ],
  ]) {
    await t.test(name, () => {
      const g = new Guest(script);
      assert.throws(() => g.exports._initialize(), WebAssembly.RuntimeError);
      assert.equal(g.logs.length, 1);
      assert.match(g.logs[0][1], want);
    });
  }
  await t.test("top-level await settles", () => {
    const g = new Guest("const v = await Promise.resolve(1); export const onLog = () => v;");
    assert.equal(g.start(), 0);
    assert.equal(g.exports.rz_on_log(), 1);
  });
});

test("the clock and the random source of the language need their Capability", async (t) => {
  const uses = {
    "Date.now()": "clock_now",
    "new Date()": "clock_now",
    "Date()": "clock_now",
    "new (class extends Date {})()": "clock_now",
    "Math.random()": "random_bytes",
  };
  for (const [use, f] of Object.entries(uses)) {
    await t.test(use + " without it", async () => {
      const g = await phase(handler(`${use}; return 0;`));
      assert.equal(g.exports.rz_on_request_headers(), -1);
      assert.match(
        g.logs[0][1],
        new RegExp(`^onRequestHeaders: HostError: ${f}: Capability not granted\n`),
      );
    });
  }
  await t.test("dates of a given time need none", async () => {
    assert.deepEqual(
      await output(`
        class D extends Date {}
        const d = new Date("2026-02-03T04:05:06Z");
        out(d.toISOString(), d.getTimezoneOffset(), d.constructor === Date, d instanceof Date, new D(5).getTime(),
          new D(5) instanceof D, Date.UTC(2026, 0), new Date(2026, 0).getTime(), typeof Date.parse("2026-01-01"))`),
      ['"2026-02-03T04:05:06.000Z" 0 true true 5 true 1767225600000 1767225600000 "number"'],
    );
  });
  await t.test("with it", async () => {
    let seed = 1;
    const functions = {
      clock_now: () => 1_800_000_000_123_456_789n,
      random_bytes: (n) => Uint8Array.from({ length: n }, () => (seed = (seed * 31 + 7) & 255)),
    };
    const lines = await output(
      `out(Date.now(), new Date().toISOString(), Date());
       const r = Math.random(); out(r >= 0 && r < 1, r !== Math.random())`,
      functions,
    );
    assert.deepEqual(lines, [
      '1800000000123 "2027-01-15T08:00:00.123Z" "Fri Jan 15 2027 08:00:00 GMT+0000"',
      "true true",
    ]);
  });
});

test("the script has the language and nothing of a browser or of Node.js", async () => {
  assert.deepEqual(
    await output(`
      out(["console", "process", "require", "Buffer", "setTimeout", "setInterval", "fetch", "performance", "atob",
        "DOMException", "TextEncoder", "URL", "crypto", "WebAssembly", "std", "os"].filter((n) => n in globalThis));
      out(Object.groupBy([1, 2, 3], (n) => (n % 2 ? "odd" : "even")), [3, 1, 2].toSorted(),
        /(?<y>\\d{4})/v.exec("in 2026").groups.y, "x".isWellFormed(), typeof Promise.withResolvers().resolve,
        structuredCloneless())
      function structuredCloneless() { return typeof structuredClone; }`),
    ["()", '{odd:(1 3) even:(2)} (1 2 3) "2026" true "function" "undefined"'],
  );
});

test("module variables last between calls", async () => {
  const g = await phase(`let n = 0; ${handler("return n++;")}`);
  assert.deepEqual(
    [1, 2, 3].map(() => g.exports.rz_on_request_headers()),
    [0, 1, 2],
  );
});

test("nothing the host gave stays in memory once the script lets go of it", async (t) => {
  // Short enough for the smallest blocks of the engine, and past them.
  const secrets = [
    "s3cret-0123456789abcdef",
    "s3cret-" + "0123456789abcdef".repeat(64),
    "s3crét-ключ-0123456789",
  ];
  for (const secret of secrets) {
    await t.test(`${secret.length} characters`, async () => {
      const g = new Guest(
        await bundle(`
          import * as pdk from "@ruralz/pdk";
          export function configure(c) { if (c.token.length === 0) return false; }
          export function onRequestHeaders() {
            const text = pdk.requestHeader("authorization");
            const bytes = pdk.requestHeaderBytes("authorization");
            const list = pdk.requestHeaders().map((h) => h.value);
            const upper = (text + bytes.length + list.join()).toUpperCase();
            const parsed = JSON.parse(JSON.stringify({ a: [pdk.decodeText(pdk.requestBody())] }));
            pdk.setRequestHeader("x-token", "Bearer " + text + parsed.a[0]);
            return upper.length > 0 ? 0 : 1;
          }`),
        {
          request_header_get: () => secret,
          request_headers_list: () => headerList([["authorization", secret]]),
          request_header_set: () => 0,
          request_body_read: (o) => new TextEncoder().encode(secret).subarray(Number(o)),
        },
      );
      g.exports._initialize();
      assert.equal(g.holds(secret), false, "before");
      assert.equal(g.configure(JSON.stringify({ token: secret })), 0);
      assert.equal(g.holds(secret), false, "after rz_configure");
      assert.equal(g.exports.rz_on_request_headers(), 0, JSON.stringify(g.logs));
      assert.equal(g.holds(secret), false, "after the Phase");
      assert.equal(g.holds(secret.toUpperCase()), false, "derived text");
    });
  }
  await t.test("what the script keeps does", () => {
    const g = new Guest(
      "let kept; export function configure(c) { kept = c; } export const onLog = () => kept.token.length;",
    );
    g.start(JSON.stringify({ token: secrets[0] }));
    assert.equal(g.holds(secrets[0]), true);
  });
});
