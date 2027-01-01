// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, test, vi } from "vitest";
import { now } from "../test/browser";
import { answer, refuse } from "../test/server";
import { Client, callTimeout, csrfCookie, urlOf, type ClientOptions } from "./client";
import { ProblemError, UnreachableError } from "./errors";

/** Returns a client whose requests get one answer, with the requests it sent. */
function client(reply: () => Response | Promise<Response>, options: ClientOptions = {}) {
  const fetch = vi.fn<typeof globalThis.fetch>(async () => reply());
  const cookies = () => `other=1; ${csrfCookie}=c-1`;
  return { fetch, api: new Client({ fetch, cookies, ...options }) };
}

/** Returns a fetch that never answers but ends when it is cancelled, as the browser's does. */
function silent() {
  return vi.fn<typeof globalThis.fetch>(
    (_, init) =>
      new Promise((_resolve, reject) => {
        init?.signal?.addEventListener("abort", () => {
          reject(new DOMException("aborted", "AbortError"));
        });
      }),
  );
}

/** Returns what a call throws. */
async function failure(call: Promise<unknown>): Promise<unknown> {
  return call.then(
    () => undefined,
    (thrown: unknown) => thrown,
  );
}

describe("urlOf", () => {
  test("escapes path parameters", () => {
    expect(urlOf("access.users.delete", { path: { name: "a/b c" } })).toBe(
      "/api/v1/access/users/a%2Fb%20c",
    );
  });

  test("adds the query without its empty values", () => {
    const query = { action: "", actor: "ann & bo", limit: 50 };
    expect(urlOf("audit.list", { query })).toBe("/api/v1/audit?actor=ann+%26+bo&limit=50");
  });

  test("leaves the query out when there is none", () => {
    expect(urlOf("audit.list", { query: { actor: "" } })).toBe("/api/v1/audit");
  });
});

describe("a request", () => {
  test("of a read goes to the same origin with its cookies, past every cache", async () => {
    const { api, fetch } = client(() => answer(200, { replicas: [] }));
    await expect(api.call("replicas.list", {})).resolves.toEqual({ replicas: [] });
    const [url, init] = fetch.mock.calls[0] ?? [];
    expect(url).toBe("/api/v1/replicas");
    expect(init).toMatchObject({
      method: "GET",
      credentials: "same-origin",
      cache: "no-store",
      redirect: "error",
    });
    expect(Object.fromEntries(new Headers(init?.headers))).toEqual({ accept: "application/json" });
  });

  test("of a write echoes the CSRF cookie and carries its body as JSON", async () => {
    const { api, fetch } = client(() => answer(201, {}));
    await api.call("access.users.create", { body: { name: "ann" } }, { totp: "123456" });
    const [, init] = fetch.mock.calls[0] ?? [];
    expect(init?.body).toBe('{"name":"ann"}');
    expect(Object.fromEntries(new Headers(init?.headers))).toEqual({
      accept: "application/json",
      "content-type": "application/json",
      "x-ruralz-csrf": "c-1",
      "x-ruralz-totp": "123456",
    });
  });

  test("without a session echoes no cookie", async () => {
    const { api, fetch } = client(() => answer(200, { user: "ann", totpUri: "x" }));
    await api.call("access.enroll", { body: { token: "t", password: "p" } });
    expect(new Headers(fetch.mock.calls[0]?.[1]?.headers).has("X-Ruralz-CSRF")).toBe(false);
  });

  test("carries a file as it is", async () => {
    const { api, fetch } = client(() => answer(201, {}));
    const file = new Blob(["bytes"]);
    await api.call("access.users.create", { body: file as never });
    expect(fetch.mock.calls[0]?.[1]?.body).toBe(file);
  });
});

describe("an answer", () => {
  test("without content is undefined", async () => {
    const { api } = client(() => answer(204));
    await expect(api.call("session.delete", {})).resolves.toBeUndefined();
  });

  test("tells the server's time", async () => {
    const onTime = vi.fn();
    const { api } = client(() => answer(200, {}), { onTime });
    await api.call("replicas.list", {});
    expect(onTime).toHaveBeenCalledExactlyOnceWith(now);
  });

  test("without a date tells no time", async () => {
    const onTime = vi.fn();
    const { api } = client(() => new Response("{}"), { onTime });
    await api.call("replicas.list", {});
    expect(onTime).not.toHaveBeenCalled();
  });

  test("that refuses is a ProblemError", async () => {
    const { api } = client(() => refuse(409, "RZ-CP-019", "it leads"));
    const error = await failure(api.call("replicas.delete", { path: { serverId: "s" } }));
    expect(error).toBeInstanceOf(ProblemError);
    expect(error).toMatchObject({ status: 409, code: "RZ-CP-019", message: "It leads." });
  });

  test.each([
    ["seconds", "5", 5_000],
    ["a date", new Date(now + 90_000).toUTCString(), 90_000],
    ["a date in the past", new Date(now - 90_000).toUTCString(), 0],
    ["neither", "soon", undefined],
  ])("reads Retry-After in %s", async (_, header, want) => {
    const problem = { title: "Busy", status: 503, code: "RZ-CP-010", requestId: "r" };
    const { api } = client(() => answer(503, problem, { "Retry-After": header }));
    expect(await failure(api.call("replicas.list", {}))).toMatchObject({ retryAfter: want });
  });

  test.each([
    ["a proxy's page", () => new Response("<html>", { status: 502 }), 502],
    ["a proxy's page that looks like a success", () => new Response("<html>"), 200],
    ["a proxy's JSON", () => answer(429, { error: "slow down" }), 429],
    ["nothing", () => answer(500), 500],
  ])("that is %s is not taken for Ruralz Control's", async (_, reply, status) => {
    const { api } = client(reply);
    const error = await failure(api.call("replicas.list", {}));
    expect(error).toBeInstanceOf(UnreachableError);
    expect(error).toMatchObject({
      message: `The answer to replicas.list is HTTP ${status} and not one of Ruralz Control. A proxy in between may have sent it.`,
    });
  });
});

describe("a download", () => {
  const file = (disposition?: string) =>
    new Response("bytes", {
      status: 200,
      headers: disposition === undefined ? {} : { "Content-Disposition": disposition },
    });

  test("of a write answers the file with its name", async () => {
    const { api, fetch } = client(() => file('attachment; filename="ruralz-control-1.bak"'));
    const { content, name } = await api.download("backup.create", {});
    expect(await content.text()).toBe("bytes");
    expect(name).toBe("ruralz-control-1.bak");
    const [url, init] = fetch.mock.calls[0] ?? [];
    expect(url).toBe("/api/v1/backup");
    expect(init?.method).toBe("POST");
    expect(Object.fromEntries(new Headers(init?.headers))).toEqual({
      accept: "*/*",
      "x-ruralz-csrf": "c-1",
    });
  });

  test.each([
    ["without a name", undefined, ""],
    ["with a name of no quotes", "attachment; filename=a.bak", "a.bak"],
    ["with another parameter", 'attachment; size=5; filename="a.bak"', "a.bak"],
    ["shown in place", "inline", ""],
  ])("%s", async (_, disposition, want) => {
    const { api } = client(() => file(disposition));
    expect((await api.download("backup.create", {})).name).toBe(want);
  });

  test("that is refused is a ProblemError", async () => {
    const { api } = client(() => refuse(503, "RZ-CP-014", "no signing key"));
    const error = await failure(api.download("backup.create", {}));
    expect(error).toMatchObject({ code: "RZ-CP-014", message: "No signing key." });
  });

  test("that breaks off is no file", async () => {
    const { response, body } = streamed();
    const { api } = client(() => response);
    const error = failure(api.download("backup.create", {}));
    body.enqueue(new Uint8Array(3));
    body.error(new TypeError("network error"));
    expect(await error).toBeInstanceOf(UnreachableError);
    expect(await error).toMatchObject({
      message: "The answer of Ruralz Control broke off. There is no file.",
    });
  });

  test("tells how much of it arrived, and keeps its parts in order", async () => {
    const { response, body } = streamed();
    const { api } = client(() => response);
    const received: number[] = [];
    const download = api.download("backup.create", {}, { onProgress: (n) => received.push(n) });
    const large = new Uint8Array(5 << 20).fill(1);
    for (const part of [new Uint8Array([7]), large, new Uint8Array([8, 9])]) {
      body.enqueue(part);
    }
    body.close();
    const content = new Uint8Array(await (await download).content.arrayBuffer());
    expect(received).toEqual([1, large.length + 1, large.length + 3]);
    expect(content).toHaveLength(large.length + 3);
    expect([content[0], content[1], content.at(-3), content.at(-2), content.at(-1)]).toEqual([
      7, 1, 1, 8, 9,
    ]);
  });

  test("may take longer than its timeout as long as parts of it arrive", async () => {
    vi.useFakeTimers();
    const { response, body } = streamed();
    const { api } = client(() => response);
    const download = api.download("backup.create", {}, { timeout: 60_000 });
    for (const part of [1, 2, 3]) {
      await vi.advanceTimersByTimeAsync(50_000);
      body.enqueue(new Uint8Array([part]));
    }
    await vi.advanceTimersByTimeAsync(0);
    body.close();
    expect((await download).content.size).toBe(3);
  });

  test("whose parts stop arriving fails after its timeout", async () => {
    vi.useFakeTimers();
    const { response, body } = streamed();
    const fetch = vi.fn<typeof globalThis.fetch>((_, init) => {
      init?.signal?.addEventListener("abort", () => {
        body.error(new DOMException("aborted", "AbortError"));
      });
      return Promise.resolve(response);
    });
    const { api } = client(() => response, { fetch });
    const download = failure(api.download("backup.create", {}, { timeout: 60_000 }));
    await vi.advanceTimersByTimeAsync(50_000);
    body.enqueue(new Uint8Array(1));
    await vi.advanceTimersByTimeAsync(59_000);
    await vi.advanceTimersByTimeAsync(1_000);
    expect(await download).toMatchObject({
      message: "Ruralz Control did not answer within 60 s. There is no file.",
    });
  });
});

/** Returns an answer whose body the test writes. */
function streamed() {
  let body: ReadableStreamDefaultController<Uint8Array> | undefined;
  const stream = new ReadableStream<Uint8Array>({
    start(controller) {
      body = controller;
    },
  });
  if (body === undefined) {
    throw new Error("the stream did not start");
  }
  return { response: new Response(stream, { status: 200 }), body };
}

describe("a refused session", () => {
  const refused = () => refuse(401, "RZ-CP-026", "no session");

  test("is told until the listener leaves", async () => {
    const listener = vi.fn();
    const { api } = client(refused);
    const leave = api.onUnauthorized(listener);
    await failure(api.call("replicas.list", {}));
    leave();
    await failure(api.call("replicas.list", {}));
    expect(listener).toHaveBeenCalledExactlyOnceWith("replicas.list");
  });

  test("is not what a failed sign-in is", async () => {
    const listener = vi.fn();
    const { api } = client(refused);
    api.onUnauthorized(listener);
    const body = { user: "ann", password: "p", totp: "123456" };
    expect(await failure(api.call("session.create", { body }))).toBeInstanceOf(ProblemError);
    expect(listener).not.toHaveBeenCalled();
  });
});

describe("no answer", () => {
  test("because nothing listens is an UnreachableError with its cause", async () => {
    const cause = new TypeError("failed to fetch");
    const { api } = client(() => Promise.reject(cause));
    const error = await failure(api.call("replicas.list", {}));
    expect(error).toBeInstanceOf(UnreachableError);
    expect(error).toMatchObject({ message: "Ruralz Control cannot be reached.", cause });
  });

  test("in time fails a read", async () => {
    vi.useFakeTimers();
    const { api } = client(() => answer(200), { fetch: silent() });
    const read = failure(api.call("replicas.list", {}));
    await vi.advanceTimersByTimeAsync(callTimeout);
    expect(await read).toMatchObject({ message: "Ruralz Control did not answer within 30 s." });
  });

  test("in a time of the call's own fails a write, which may have happened", async () => {
    vi.useFakeTimers();
    const { api } = client(() => answer(200), { fetch: silent() });
    const write = failure(api.call("replicas.create", { body: {} }, { timeout: 5_000 }));
    await vi.advanceTimersByTimeAsync(5_000);
    expect(await write).toMatchObject({
      message:
        "Ruralz Control did not answer within 5 s. The change may have been made: look before you repeat it.",
    });
  });
});

describe("an answer that breaks off", () => {
  const broken = () => {
    const { response, body } = streamed();
    body.enqueue(new TextEncoder().encode('{"replicas":'));
    body.error(new TypeError("network error"));
    return response;
  };

  test("fails a read", async () => {
    const { api } = client(broken);
    expect(await failure(api.call("replicas.list", {}))).toMatchObject({
      message: "The answer of Ruralz Control broke off.",
    });
  });

  test("fails a write, which may have happened", async () => {
    const { api } = client(broken);
    const error = await failure(api.call("replicas.create", { body: {} }));
    expect(error).toBeInstanceOf(UnreachableError);
    expect(error).toMatchObject({
      message:
        "The answer of Ruralz Control broke off. The change may have been made: look before you repeat it.",
    });
  });
});

describe("a cancelled call", () => {
  test("ends its request and rejects with the reason", async () => {
    const fetch = silent();
    const { api } = client(() => answer(200), { fetch });
    const abort = new AbortController();
    const call = failure(api.call("replicas.list", {}, { signal: abort.signal }));
    const reason = new Error("moved on");
    abort.abort(reason);
    expect(await call).toBe(reason);
    expect(fetch.mock.calls[0]?.[1]?.signal?.aborted).toBe(true);
  });

  test("sends nothing when it was cancelled before", async () => {
    const { api, fetch } = client(() => answer(200));
    const reason = new Error("moved on");
    const signal = AbortSignal.abort(reason);
    expect(await failure(api.call("replicas.list", {}, { signal }))).toBe(reason);
    expect(fetch).not.toHaveBeenCalled();
  });
});

test.each([
  ["the CSRF cookie", `${csrfCookie}=c-1`, true],
  ["another cookie", "theme=dark", false],
  ["an empty one", `${csrfCookie}=`, false],
  ["none", "", false],
])("hasSession with %s", (_, cookies, want) => {
  expect(new Client({ fetch: silent(), cookies: () => cookies }).hasSession()).toBe(want);
});
