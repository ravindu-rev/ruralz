// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { beforeEach, describe, expect, test, vi } from "vitest";
import { Client } from "../api/client";
import { backupParts } from "../test/backup";
import { settled } from "../test/browser";
import { refuse } from "../test/server";
import { save } from "../ui/save";
import { Backup, silence, type BackupState } from "./backup";
import { Notices } from "./notices";

vi.mock("../ui/save", () => ({ save: vi.fn() }));

const file = new Blob(backupParts(3, 50));

/** An answer whose parts the test sends. */
function answering() {
  let body: ReadableStreamDefaultController<Uint8Array> | undefined;
  const stream = new ReadableStream<Uint8Array>({
    start(controller) {
      body = controller;
    },
  });
  const response = new Response(stream, {
    headers: { "Content-Disposition": 'attachment; filename="ruralz-control-1.bak"' },
  });
  const send = async (from: number, to: number) => {
    body?.enqueue(new Uint8Array(await file.slice(from, to).arrayBuffer()));
    await settled();
  };
  return {
    response,
    send,
    end: async () => {
      body?.close();
      await settled();
    },
    fail: async () => {
      body?.error(new TypeError("network error"));
      await settled();
    },
  };
}

/** Returns a backup whose request gets an answer, with the states a screen sees, if one shows it. */
function backup(response: Response, screen = true) {
  const fetch = vi.fn<typeof globalThis.fetch>(() => Promise.resolve(response));
  const notices = new Notices();
  const run = new Backup(new Client({ fetch, cookies: () => "" }), notices);
  const states: BackupState[] = [];
  if (screen) {
    run.subscribe(() => {
      states.push(run.getSnapshot());
    });
  }
  return { fetch, notices, run, states };
}

/** Reports whether the browser asks before it closes the page. */
function asks(): boolean {
  return !window.dispatchEvent(new Event("beforeunload", { cancelable: true }));
}

beforeEach(() => {
  vi.mocked(save).mockClear();
});

describe("a backup", () => {
  test("tells how much of it arrived, and is saved once it is whole", async () => {
    const answer = answering();
    const { run, states, notices } = backup(answer.response);
    const done = vi.fn();
    run.start(done);
    await answer.send(0, 100_000);
    await answer.send(100_000, file.size);
    expect(save).not.toHaveBeenCalled();
    expect(done).not.toHaveBeenCalled();
    await answer.end();
    await vi.waitFor(() => {
      expect(done).toHaveBeenCalledTimes(1);
    });
    expect(states).toEqual([
      { received: 0 },
      { received: 100_000 },
      { received: file.size },
      { saved: { name: "ruralz-control-1.bak", size: file.size } },
    ]);
    const [content, name] = vi.mocked(save).mock.calls[0] ?? [];
    expect(name).toBe("ruralz-control-1.bak");
    expect(content?.size).toBe(file.size);
    expect(notices.getSnapshot()).toBeUndefined();
  });

  test("runs once at a time", async () => {
    const answer = answering();
    const { run, fetch } = backup(answer.response);
    run.start(vi.fn());
    run.start(vi.fn());
    await answer.send(0, 10);
    run.start(vi.fn());
    expect(fetch).toHaveBeenCalledTimes(1);
    await answer.fail();
  });

  test("has the browser ask before it closes the page, until it ended", async () => {
    const answer = answering();
    const { run } = backup(answer.response);
    expect(asks()).toBe(false);
    run.start(vi.fn());
    expect(asks()).toBe(true);
    await answer.fail();
    await vi.waitFor(() => {
      expect(run.getSnapshot().error).toBeDefined();
    });
    expect(asks()).toBe(false);
  });

  test("tells its end by a notice when no screen shows it", async () => {
    const answer = answering();
    const { run, notices } = backup(answer.response, false);
    run.start(vi.fn());
    await answer.send(0, file.size);
    await answer.end();
    await vi.waitFor(() => {
      expect(notices.getSnapshot()).toEqual({
        text: "Backup ruralz-control-1.bak is saved.",
        tone: "ok",
      });
    });
  });

  test("may be silent for five minutes, and no longer", async () => {
    vi.useFakeTimers();
    const { response } = answering();
    const { run, fetch } = backup(response);
    fetch.mockImplementation(
      (_, init) =>
        new Promise((_resolve, reject) => {
          init?.signal?.addEventListener("abort", () => {
            reject(new DOMException("aborted", "AbortError"));
          });
        }),
    );
    run.start(vi.fn());
    await vi.advanceTimersByTimeAsync(silence - 1);
    expect(run.getSnapshot()).toEqual({ received: 0 });
    await vi.advanceTimersByTimeAsync(1);
    expect(run.getSnapshot().error?.message).toBe(
      "Ruralz Control did not answer within 300 s. There is no file.",
    );
  });
});

describe("a backup that fails", () => {
  test.each<[string, (answer: ReturnType<typeof answering>) => Promise<void>, string]>([
    [
      "because its answer breaks off",
      (answer) => answer.fail(),
      "The answer of Ruralz Control broke off. There is no file.",
    ],
    [
      "because the answer ends before its trailer",
      (answer) => answer.end(),
      "What arrived is no whole backup, so nothing was saved. Take another one.",
    ],
  ])("%s saves nothing, and tells why", async (_, end, message) => {
    for (const screen of [true, false]) {
      const answer = answering();
      const { run, notices } = backup(answer.response, screen);
      const done = vi.fn();
      run.start(done);
      await answer.send(0, file.size - 1);
      await end(answer);
      await vi.waitFor(() => {
        expect(run.getSnapshot().error?.message).toBe(message);
      });
      expect(save).not.toHaveBeenCalled();
      expect(done).not.toHaveBeenCalled();
      expect(notices.getSnapshot()).toEqual(
        screen ? undefined : { text: `The backup failed. ${message}`, tone: "bad" },
      );
    }
  });

  test("is forgotten with the next one", async () => {
    const { run, fetch } = backup(refuse(503, "RZ-CP-014", "no signing key"));
    run.start(vi.fn());
    await vi.waitFor(() => {
      expect(run.getSnapshot().error?.message).toBe("No signing key.");
    });
    const answer = answering();
    fetch.mockResolvedValue(answer.response);
    run.start(vi.fn());
    expect(run.getSnapshot()).toEqual({ received: 0 });
    await answer.fail();
  });
});
