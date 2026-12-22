// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { act, screen, within } from "@testing-library/react";
import { afterEach, describe, expect, test, vi } from "vitest";
import type { Answer, Input } from "../../api/client";
import type { CheckedChange, Diagnostic, EditedFile, Grant, WriteBack } from "../../api/schema.gen";
import type { Content } from "../../app/drafts";
import { inMinutes } from "../../test/browser";
import { global } from "../../test/data";
import { digestOf, diff, environmentOf, fleetServer, inEnvironment } from "../../test/fleet";
import { dialogOf, factsOf, openConsole, textOf, type Rendered } from "../../test/render";
import { refuse, type FakeServer } from "../../test/server";
import { checkAfter } from "./check";
import { maxEdit } from "./content";

/** Returns the ID of a commit from its first digit. */
const commit = (digit: string) => digit.repeat(40);
const text = (value: string): Content => ({ text: value });

const url = "https://git.example/config.git";
const editor = [inEnvironment("editor", "prod")];
const start: Files = {
  "ruralz.yaml": text("kind: Gateway\n"),
  "routes/orders.yaml": text("kind: Route\nname: orders\npath: /orders\n"),
  "plugins/geo.wasm": { base64: "AGFzbf8=" },
};

type Files = Readonly<Record<string, Content>>;

/** A tracked branch that Ruralz Control has fetched, whose newest commit comes last. */
class Branch {
  readonly #commits: [id: string, files: Files][] = [];
  /** What a check finds of an edit, beside where it was made. */
  check: (files: readonly EditedFile[], online: boolean) => Partial<CheckedChange> = () => ({});

  constructor(files: Files = start) {
    this.commit("a", files);
  }

  commit(digit: string, change: Files): void {
    this.#commits.push([commit(digit), { ...this.#commits.at(-1)?.[1], ...change }]);
  }

  /** Has a server answer for the branch. */
  serve(server: FakeServer): FakeServer {
    return server
      .on("changes.files", ({ query }) => {
        const found = this.#at(query);
        if (found instanceof Response) {
          return found;
        }
        return {
          ...found.at,
          files: Object.keys(found.files)
            .sort()
            .map((path) => ({ path, bytes: 10 })),
        };
      })
      .on("changes.file", ({ query }) => {
        const found = this.#at(query);
        if (found instanceof Response) {
          return found;
        }
        const path = query?.path ?? "";
        const content = found.files[path];
        return content === undefined
          ? refuse(404, "RZ-CP-025", `commit ${found.at.commit} holds no file ${path} in shop/`)
          : { commit: found.at.commit, path, ...content };
      })
      .on("changes.validate", ({ body: { base = "", files = [], online = false, ...query } }) => {
        const found = this.#at({ ...query, commit: base });
        if (found instanceof Response) {
          return found;
        }
        return {
          ...found.at,
          valid: true,
          digest: digestOf("a"),
          diagnostics: [],
          diff: { ...diff },
          ...this.check(files, online),
        };
      });
  }

  #at({
    environment = "",
    commit: wanted,
  }: Partial<NonNullable<Input<"changes.files">["query"]>> = {}) {
    const [tip] = this.#commits.at(-1) ?? [""];
    const [id, files] = this.#commits.find(([one]) => one === (wanted ?? tip)) ?? [];
    return id === undefined || files === undefined
      ? refuse(404, "RZ-CP-025", `commit ${String(wanted)} is not in the fetched history`)
      : { at: { environment, url, branch: "main", directory: "shop", tip, commit: id }, files };
  }
}

/** Returns the list of staging's files when the Bundle has more than it tells. */
function cutShort(path: string): Answer<"changes.files"> {
  return {
    environment: "staging",
    url,
    branch: "main",
    directory: "shop",
    tip: commit("a"),
    commit: commit("a"),
    files: [{ path, bytes: 10 }],
    truncated: true,
  };
}

/** Opens the editor for dan, by default as an editor of prod. */
function open(
  path = "/editor/prod",
  { branch = new Branch(), grants = editor }: { branch?: Branch; grants?: Grant[] } = {},
) {
  const server = branch.serve(fleetServer(...grants));
  server.on("environments.list", () => ({
    environments: [environmentOf("prod"), environmentOf("staging")],
  }));
  return { ...openConsole(path, server), branch };
}

/** Waits for the text field of a file. */
function fieldOf(path: string): Promise<HTMLTextAreaElement> {
  return screen.findByRole("textbox", { name: `Text of ${path}` });
}

/** Adds to the end of the file that is open. */
async function type({ user }: Rendered, path: string, more: string): Promise<void> {
  const field = await fieldOf(path);
  await user.type(field, more, { initialSelectionStart: field.value.length });
}

/** Lets the pause after which an edit is checked pass. */
async function pause(): Promise<void> {
  await act(() => vi.advanceTimersByTimeAsync(checkAfter));
}

/** Returns the files as the list shows them. */
function listed(): string[] {
  const files = within(screen.getByRole("region", { name: "Files" }));
  return files.queryAllByRole("listitem").map(textOf);
}

/** Returns the bodies that an edit was checked with. */
function checks(server: FakeServer) {
  return server.inputs("changes.validate").map(({ body }) => body);
}

afterEach(() => {
  vi.useRealTimers();
});

describe("the Bundle editor", () => {
  test("opens the Bundle of the Environment that is chosen", async () => {
    const { user } = open("/editor");
    await screen.findByRole("option", { name: "prod" });
    await user.selectOptions(screen.getByLabelText("Environment"), "prod");
    await screen.findByRole("region", { name: "Files" });
    expect(window.location.pathname).toBe("/console/editor/prod");
    expect(listed()).toEqual([
      "plugins/geo.wasm 10 bytes",
      "routes/orders.yaml 10 bytes",
      "ruralz.yaml 10 bytes",
    ]);
    screen.getByText("Choose a file, or add one.");
    expect(textOf(screen.getByText(/^Directory/))).toBe(
      `Directory shop/ of ${url}, branch main, commit aaaaaaaaaaaa Copy`,
    );
  });

  test("opens a file, which the address keeps, and finds one by its path", async () => {
    const { user } = open();
    await user.click(await screen.findByRole("link", { name: "routes/orders.yaml" }));
    expect((await fieldOf("routes/orders.yaml")).value).toBe(
      "kind: Route\nname: orders\npath: /orders\n",
    );
    expect(window.location.search).toBe("?file=routes%2Forders.yaml");
    await user.type(screen.getByLabelText("Filter the files by path"), "RURALZ");
    expect(listed()).toEqual(["ruralz.yaml 10 bytes"]);
    await user.type(screen.getByLabelText("Filter the files by path"), "x");
    screen.getByText("No file matches.");
  });

  test("of an empty Bundle says so, and takes the first file", async () => {
    const { user } = open("/editor/prod", { branch: new Branch({}) });
    await screen.findByText("The Bundle has no file.");
    await user.click(screen.getByRole("button", { name: "Add a file" }));
    const dialog = await dialogOf("Add a file");
    await user.type(dialog.getByLabelText("Path"), "ruralz.yaml");
    await user.click(dialog.getByRole("button", { name: "Add" }));
    await fieldOf("ruralz.yaml");
    expect(listed()).toEqual(["ruralz.yaml Added 0 bytes"]);
  });

  test("says why a file or a Bundle cannot be read", async () => {
    const { server, user } = open("/editor/prod?file=gone.yaml");
    await screen.findByText(/holds no file gone.yaml in shop/);
    server.on("changes.files", () =>
      refuse(400, "RZ-CP-025", "Environment staging is not built from a Git source"),
    );
    await user.selectOptions(screen.getByLabelText("Environment"), "staging");
    await screen.findByText(/^Reading the Bundle of staging failed/);
    screen.getByText(/Environment staging is not built from a Git source/);
  });

  test("says that no replica leads, which reads the branch and its files", async () => {
    const { server, user } = open();
    await screen.findByRole("region", { name: "Files" });
    const lost = () => refuse(503, "RZ-CP-004", "no leader");
    server.on("changes.file", lost).on("changes.files", lost);
    await user.click(screen.getByRole("link", { name: "routes/orders.yaml" }));
    await screen.findByText(/^No replica leads/);
    await user.selectOptions(screen.getByLabelText("Environment"), "staging");
    await screen.findByText(/^No replica leads/);
    expect(screen.queryByRole("region", { name: "Files" })).toBeNull();
  });

  test("opens a file by its path when the list is cut short", async () => {
    const { server, user } = open();
    await screen.findByRole("region", { name: "Files" });
    server.on("changes.files", () => cutShort("a.yaml"));
    await user.selectOptions(screen.getByLabelText("Environment"), "staging");
    const form = within(await screen.findByRole("form", { name: "Open a file by its path" }));
    form.getByText("The list ends after 1 file: the Bundle has more than 1.");
    await user.click(form.getByRole("button", { name: "Open" }));
    form.getByText("Enter a path, such as routes/orders.yaml.");
    await user.type(form.getByLabelText("Path of another file"), "ruralz.yaml");
    await user.click(form.getByRole("button", { name: "Open" }));
    expect((await fieldOf("ruralz.yaml")).value).toBe("kind: Gateway\n");
    // A file that is not listed may be there all the same, which only the API knows.
    await user.click(screen.getByRole("button", { name: "Add a file" }));
    const dialog = await dialogOf("Add a file");
    await user.type(dialog.getByLabelText("Path"), "ruralz.yaml");
    await user.click(dialog.getByRole("button", { name: "Add" }));
    await dialog.findByText("The Bundle has a file ruralz.yaml already.");
    await user.clear(dialog.getByLabelText("Path"));
    await user.type(dialog.getByLabelText("Path"), "new.yaml");
    await user.click(dialog.getByRole("button", { name: "Add" }));
    expect((await fieldOf("new.yaml")).value).toBe("");
  });
});

describe("an edit", () => {
  test("changes files as the user types and shows the lines that differ", async () => {
    const shown = open("/editor/prod?file=routes/orders.yaml");
    await type(shown, "routes/orders.yaml", "# more");
    expect(listed()[1]).toBe("routes/orders.yaml Edited 45 bytes");
    const edited = within(await screen.findByRole("region", { name: "routes/orders.yaml" }));
    const rows = await edited.findAllByRole("row");
    expect(rows.map(textOf)).toContain("4+ Added # more");
    // The text as it was again is no edit.
    await shown.user.type(await fieldOf("routes/orders.yaml"), "{Backspace}".repeat(6), {
      initialSelectionStart: 99,
    });
    await screen.findByText("No file is edited.");
    expect(listed()[1]).toBe("routes/orders.yaml 10 bytes");
  });

  test("keeps the line ends of a file, or says what it does to mixed ones", async () => {
    const branch = new Branch({
      "dos.yaml": text("a: 1\r\nb: 2\r\n"),
      "mixed.yaml": text("a: 1\r\nb: 2\n"),
    });
    const shown = open("/editor/prod?file=dos.yaml", { branch });
    await type(shown, "dos.yaml", "c{Enter}");
    expect(
      shown.services.drafts.getSnapshot().drafts.get("prod")?.edits.get("dos.yaml")?.is,
    ).toEqual(text("a: 1\r\nb: 2\r\nc\r\n"));
    await shown.user.click(screen.getByRole("link", { name: "mixed.yaml" }));
    await screen.findByText(/^Some of its lines end as on Windows/);
    await type(shown, "mixed.yaml", "c");
    expect(
      shown.services.drafts.getSnapshot().drafts.get("prod")?.edits.get("mixed.yaml")?.is,
    ).toEqual(text("a: 1\nb: 2\nc"));
    expect(screen.queryByText(/^Some of its lines end as on Windows/)).toBeNull();
  });

  test("names a character that the field does not show", async () => {
    const branch = new Branch({ "a.yaml": text("a: 1\nb: x\u202ey\n") });
    open("/editor/prod?file=a.yaml", { branch });
    await fieldOf("a.yaml");
    screen.getByText(
      (_, element) =>
        element?.tagName === "SPAN" &&
        textOf(element) ===
          "Line 2 holds \\u202e, a character that the field does not show or shows as a space.",
    );
  });

  test("adds an empty file or one of the user's device, where none is", async () => {
    const { user } = open();
    await user.click(await screen.findByRole("button", { name: "Add a file" }));
    let dialog = await dialogOf("Add a file");
    await user.click(dialog.getByRole("button", { name: "Add" }));
    dialog.getByText("Enter a path, such as routes/orders.yaml.");
    await user.type(dialog.getByLabelText("Path"), "ruralz.yaml");
    dialog.getByText("The Bundle has a file there already.");
    await user.clear(dialog.getByLabelText("Path"));
    await user.type(dialog.getByLabelText("Path"), "routes/new.yaml");
    await user.click(dialog.getByRole("button", { name: "Add" }));
    expect((await fieldOf("routes/new.yaml")).value).toBe("");
    expect(listed()).toContain("routes/new.yaml Added 0 bytes");
    const added = within(await screen.findByRole("region", { name: "routes/new.yaml" }));
    await added.findByText("An empty file.");

    // The path of a chosen file is its name unless there is one.
    await user.click(screen.getByRole("button", { name: "Add a file" }));
    dialog = await dialogOf("Add a file");
    const file = new File([Uint8Array.from([0xff, 0])], "tax.wasm");
    await user.upload(dialog.getByLabelText("Content"), file);
    expect(dialog.getByLabelText<HTMLInputElement>("Path").value).toBe("tax.wasm");
    await user.click(dialog.getByRole("button", { name: "Add" }));
    await screen.findByText("This file holds 2 bytes that are no text, so replace it as a whole.");
    const edited = await screen.findByRole("region", { name: "tax.wasm" });
    await within(edited).findByText("No text to compare: no file before, 2 bytes after.");
  });

  test("of a file that is larger than an edit offers it whole", async () => {
    const branch = new Branch({ "large.yaml": text("a".repeat(maxEdit + 1)) });
    open("/editor/prod?file=large.yaml", { branch });
    await screen.findByText("An edit holds at most 8.0 MiB, and this file slightly more.");
    screen.getByRole("button", { name: "Download" });
    expect(screen.queryByRole("textbox", { name: "Text of large.yaml" })).toBeNull();
  });

  test("takes no file that is larger than an edit", async () => {
    const { user } = open();
    await user.click(await screen.findByRole("button", { name: "Add a file" }));
    const dialog = await dialogOf("Add a file");
    const file = new File(["a"], "large.yaml");
    Object.defineProperty(file, "size", { value: maxEdit + 1 });
    await user.upload(dialog.getByLabelText("Content"), file);
    await user.click(dialog.getByRole("button", { name: "Add" }));
    dialog.getByText("An edit holds at most 8.0 MiB, and this file slightly more.");
  });

  test("deletes a file and restores it", async () => {
    const { user } = open("/editor/prod?file=ruralz.yaml");
    await user.click(await screen.findByRole("button", { name: "Delete" }));
    screen.getByText("This edit deletes the file.");
    expect(listed()[2]).toBe("ruralz.yaml Deleted 10 bytes");
    const edited = await screen.findByRole("region", { name: "ruralz.yaml" });
    expect((await within(edited).findAllByRole("row")).map(textOf)).toContain(
      "1- Removed kind: Gateway",
    );
    await user.click(screen.getByRole("button", { name: "Restore" }));
    expect((await fieldOf("ruralz.yaml")).value).toBe("kind: Gateway\n");
    await screen.findByText("No file is edited.");
  });

  test("that added a file is gone once it is deleted", async () => {
    const { user } = open();
    await user.click(await screen.findByRole("button", { name: "Add a file" }));
    const dialog = await dialogOf("Add a file");
    await user.type(dialog.getByLabelText("Path"), "new.yaml{Enter}");
    await fieldOf("new.yaml");
    await user.click(screen.getByRole("button", { name: "Delete" }));
    screen.getByText("The Bundle has no such file.");
    expect(screen.queryByRole("button", { name: "Rename" })).toBeNull();
    expect(listed()).not.toContain("new.yaml");
    await screen.findByText("No file is edited.");
  });

  test("puts no file at a path that Ruralz Control cannot read", async () => {
    const { server, user } = open();
    await screen.findByRole("region", { name: "Files" });
    server.on("changes.files", () => cutShort("ruralz.yaml"));
    await user.selectOptions(screen.getByLabelText("Environment"), "staging");
    await screen.findByRole("form", { name: "Open a file by its path" });
    await user.click(screen.getByRole("link", { name: "ruralz.yaml" }));
    await fieldOf("ruralz.yaml");
    // Only Ruralz Control knows whether a file that is not listed is there.
    server.on("changes.file", () => refuse(503, "RZ-CP-004", "no leader"));
    await user.click(screen.getByRole("button", { name: "Rename" }));
    const dialog = await dialogOf("Rename ruralz.yaml");
    await user.clear(dialog.getByLabelText("New path"));
    await user.type(dialog.getByLabelText("New path"), "gateway.yaml");
    await user.click(dialog.getByRole("button", { name: "Rename" }));
    expect(textOf(await dialog.findByRole("alert"))).toContain("No leader.");
    expect(listed()).toEqual(["ruralz.yaml 10 bytes"]);
  });

  test("takes no file that the browser cannot read, and says so", async () => {
    const { user } = open("/editor/prod?file=ruralz.yaml");
    await user.click(await screen.findByRole("button", { name: "Replace" }));
    const dialog = await dialogOf("Replace ruralz.yaml");
    const file = new File(["a"], "moved.yaml");
    Object.defineProperty(file, "arrayBuffer", {
      value: () => Promise.reject(new DOMException("The file is gone.", "NotFoundError")),
    });
    await user.upload(dialog.getByLabelText("A file of your device"), file);
    await user.click(dialog.getByRole("button", { name: "Replace" }));
    expect(textOf(await dialog.findByRole("alert"))).toContain("The file is gone.");
    expect(listed()[2]).toBe("ruralz.yaml 10 bytes");
  });

  test("renames a file, which deletes it at its old path and adds it at the new one", async () => {
    const { user } = open("/editor/prod?file=ruralz.yaml");
    await user.click(await screen.findByRole("button", { name: "Rename" }));
    const dialog = await dialogOf("Rename ruralz.yaml");
    const path = dialog.getByLabelText<HTMLInputElement>("New path");
    expect(path.value).toBe("ruralz.yaml");
    await user.click(dialog.getByRole("button", { name: "Rename" }));
    dialog.getByText("Enter another path.");
    await user.clear(path);
    await user.type(path, "gateway.yaml");
    await user.click(dialog.getByRole("button", { name: "Rename" }));
    expect((await fieldOf("gateway.yaml")).value).toBe("kind: Gateway\n");
    expect(window.location.search).toBe("?file=gateway.yaml");
    expect(listed()).toEqual([
      "gateway.yaml Added 14 bytes",
      "plugins/geo.wasm 10 bytes",
      "routes/orders.yaml 10 bytes",
      "ruralz.yaml Deleted 10 bytes",
    ]);
    // Back at the old path it is no edit at all.
    await user.click(screen.getByRole("button", { name: "Rename" }));
    const back = await dialogOf("Rename gateway.yaml");
    await user.clear(back.getByLabelText("New path"));
    await user.type(back.getByLabelText("New path"), "ruralz.yaml");
    await user.click(back.getByRole("button", { name: "Rename" }));
    await fieldOf("ruralz.yaml");
    await screen.findByText("No file is edited.");
  });

  test("replaces a file that is no text, which can be downloaded", async () => {
    const saved: string[] = [];
    vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (
      this: HTMLAnchorElement,
    ) {
      saved.push(this.download);
    });
    vi.stubGlobal(
      "URL",
      Object.assign(URL, { createObjectURL: () => "blob:1", revokeObjectURL: () => undefined }),
    );
    const { user } = open("/editor/prod?file=plugins/geo.wasm");
    await screen.findByText("This file holds 5 bytes that are no text, so replace it as a whole.");
    await user.click(screen.getByRole("button", { name: "Download" }));
    expect(saved).toEqual(["geo.wasm"]);
    await user.click(screen.getByRole("button", { name: "Replace" }));
    const dialog = await dialogOf("Replace plugins/geo.wasm");
    await user.click(dialog.getByRole("button", { name: "Replace" }));
    dialog.getByText("Choose a file.");
    await user.upload(
      dialog.getByLabelText("A file of your device"),
      new File([Uint8Array.from([0xff, 1, 2])], "geo-2.wasm"),
    );
    await user.click(dialog.getByRole("button", { name: "Replace" }));
    await screen.findByText("This file holds 3 bytes that are no text, so replace it as a whole.");
    await user.click(screen.getByRole("button", { name: "Undo the edit" }));
    await screen.findByText("This file holds 5 bytes that are no text, so replace it as a whole.");
  });

  test("is undone file by file, or whole once that is confirmed", async () => {
    const shown = open("/editor/prod?file=ruralz.yaml");
    const { user } = shown;
    await type(shown, "ruralz.yaml", "x");
    await user.click(screen.getByRole("link", { name: "routes/orders.yaml" }));
    await type(shown, "routes/orders.yaml", "x");
    await user.click(await screen.findByRole("button", { name: "Undo every edit" }));
    let dialog = await dialogOf("Undo every edit");
    dialog.getByText("2 files of the Bundle of prod go back to what commit aaaaaaaaaaaa has.");
    await user.click(dialog.getByRole("button", { name: "Cancel" }));
    await user.click(screen.getByRole("button", { name: "Undo the edit of ruralz.yaml" }));
    expect(listed()[2]).toBe("ruralz.yaml 10 bytes");
    await user.click(screen.getByRole("button", { name: "Undo every edit" }));
    dialog = await dialogOf("Undo every edit");
    dialog.getByText("1 file of the Bundle of prod goes back to what commit aaaaaaaaaaaa has.");
    await user.click(dialog.getByRole("button", { name: "Cancel" }));
    await user.click(screen.getByRole("button", { name: "Undo every edit" }));
    dialog = await dialogOf("Undo every edit");
    await user.click(dialog.getByRole("button", { name: "Undo" }));
    await screen.findByText("No file is edited.");
    expect((await fieldOf("routes/orders.yaml")).value).toContain("path: /orders\n");
  });

  test("outlasts a look at another screen and is told where a Bundle is chosen", async () => {
    const shown = open("/editor/prod?file=ruralz.yaml");
    const { user } = shown;
    shown.server.on("rollouts.list", () => ({ rollouts: [] }));
    await type(shown, "ruralz.yaml", "x");
    await user.click(screen.getByRole("link", { name: "Rollouts" }));
    await screen.findByRole("heading", { level: 1, name: "Rollouts" });
    await user.click(screen.getByRole("link", { name: "Bundle editor" }));
    const unsubmitted = await screen.findByText("You have not submitted your edits of:");
    expect(textOf(unsubmitted.nextElementSibling)).toBe("prod, 1 file");
    await user.click(screen.getByRole("link", { name: "prod" }));
    const files = within(await screen.findByRole("region", { name: "Files" }));
    await user.click(files.getByRole("link", { name: "ruralz.yaml" }));
    // The edit holds the file, so nobody reads it again.
    expect((await fieldOf("ruralz.yaml")).value).toBe("kind: Gateway\nx");
    expect(shown.server.inputs("changes.file")).toHaveLength(1);
    expect(shown.server.inputs("changes.files").at(-1)?.query["commit"]).toBe(commit("a"));
  });

  test("is dropped by signing out, which asks first", async () => {
    const shown = open("/editor/prod?file=ruralz.yaml");
    const { user, services } = shown;
    await type(shown, "ruralz.yaml", "x");
    await user.click(screen.getByRole("button", { name: "dan" }));
    await user.click(screen.getByRole("button", { name: "Sign out" }));
    let dialog = await dialogOf("Sign out");
    dialog.getByText(
      "You have not submitted your edit of the Bundle of prod. Signing out drops it.",
    );
    await user.click(dialog.getByRole("button", { name: "Cancel" }));
    expect(services.drafts.getSnapshot().drafts.size).toBe(1);
    await user.click(screen.getByRole("button", { name: "Sign out" }));
    dialog = await dialogOf("Sign out");
    await user.click(dialog.getByRole("button", { name: "Sign out" }));
    await screen.findByRole("heading", { name: "Sign in" });
    expect(services.drafts.getSnapshot().drafts.size).toBe(0);
  });

  test("outlasts the end of the session for its user, and no other one sees it", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const shown = open("/editor/prod?file=ruralz.yaml");
    const { server, services } = shown;
    await type(shown, "ruralz.yaml", "x");
    server.principal = undefined;
    act(services.session.refresh);
    await screen.findByRole("heading", { name: "Sign in" });
    expect(services.drafts.getSnapshot().drafts.size).toBe(1);
    server.signIn("dan", editor);
    await act(() => services.session.signIn({ user: "dan", password: "p", totp: "1" }));
    expect((await fieldOf("ruralz.yaml")).value).toBe("kind: Gateway\nx");
    server.principal = undefined;
    act(services.session.refresh);
    await screen.findByRole("heading", { name: "Sign in" });
    server.signIn("eve", editor);
    await act(() => services.session.signIn({ user: "eve", password: "p", totp: "1" }));
    expect((await fieldOf("ruralz.yaml")).value).toBe("kind: Gateway\n");
    expect(services.drafts.getSnapshot().drafts.size).toBe(0);
  });
});

describe("the check of an edit", () => {
  const finding: Diagnostic = {
    code: "RZ-CFG-012",
    severity: "error",
    file: "routes/orders.yaml",
    line: 3,
    column: 7,
    resource: { kind: "Route", name: "orders" },
    message: "no Upstream orders",
  };

  test("says of a Bundle that is opened what it renders and how it differs", async () => {
    const { server } = open();
    await screen.findByText("Valid");
    expect(factsOf()).toEqual({
      Renders: "rev-aaaaaaaaaaaaCopy",
      "Plugins and policies": "Not fetched",
    });
    screen.getByRole("heading", { name: "From the newest Revision of prod" });
    screen.getByText(/resource/);
    expect(checks(server)).toEqual([{ environment: "prod", base: commit("a") }]);
  });

  test("runs once typing pauses, with the whole edit", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const shown = open("/editor/prod?file=ruralz.yaml");
    await screen.findByText("Valid");
    await type(shown, "ruralz.yaml", "x");
    screen.getByText("Checking");
    screen.getByText("What follows is from the last check.");
    await act(() => vi.advanceTimersByTimeAsync(checkAfter / 2));
    await type(shown, "ruralz.yaml", "y");
    await act(() => vi.advanceTimersByTimeAsync(checkAfter / 2));
    expect(checks(shown.server)).toHaveLength(1);
    await pause();
    await screen.findByText("Valid");
    expect(checks(shown.server)).toHaveLength(2);
    expect(checks(shown.server)[1]).toEqual({
      environment: "prod",
      base: commit("a"),
      files: [{ path: "ruralz.yaml", text: "kind: Gateway\nxy" }],
    });
  });

  test("lists what is wrong, and each place leads to its line", async () => {
    const branch = new Branch();
    branch.check = () => ({
      valid: false,
      code: finding.code,
      diagnostics: [finding, { ...finding, severity: "warning", line: 1, column: 1 }],
    });
    const { user } = open("/editor/prod", { branch });
    await screen.findByText("Not valid");
    screen.getByText(/1 error, 1 warning/);
    await user.click(screen.getByRole("button", { name: "Go to routes/orders.yaml:3:7" }));
    const field = await fieldOf("routes/orders.yaml");
    expect(document.activeElement).toBe(field);
    screen.getByText("Line 3 of 4, column 7");
    await user.click(screen.getByRole("button", { name: "Go to routes/orders.yaml:1:1" }));
    expect(document.activeElement).toBe(field);
    screen.getByText("Line 1 of 4, column 1");
    // A file that is opened again later does not take the focus.
    await user.click(screen.getByRole("link", { name: "ruralz.yaml" }));
    await fieldOf("ruralz.yaml");
    await user.click(screen.getByRole("link", { name: "routes/orders.yaml" }));
    expect(document.activeElement).not.toBe(await fieldOf("routes/orders.yaml"));
  });

  test("leads to no file that the Bundle does not hold", async () => {
    const branch = new Branch();
    branch.check = () => ({
      valid: false,
      code: "RZ-CFG-009",
      diagnostics: [
        { ...finding, code: "RZ-CFG-009", file: "control/environments.yaml", line: 7, column: 14 },
      ],
    });
    open("/editor/prod", { branch });
    await screen.findByText("control/environments.yaml:7:14");
    expect(screen.queryByRole("button", { name: /^Go to/ })).toBeNull();
  });

  test("has nothing to compare while the Bundle does not render", async () => {
    const branch = new Branch();
    branch.check = () => ({
      valid: false,
      diagnostics: [finding],
      digest: undefined as never,
      diff: undefined as never,
    });
    open("/editor/prod", { branch });
    await screen.findByText("Nothing to compare until the errors are gone.");
    expect(factsOf()).toEqual({ "Plugins and policies": "Not fetched" });
  });

  test("fetches the artifacts for an editor who asks, for the edit as it is", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const shown = open("/editor/prod?file=ruralz.yaml");
    await screen.findByText("Valid");
    await shown.user.click(screen.getByRole("button", { name: "Check the artifacts too" }));
    await screen.findByText("Fetched and checked");
    expect(checks(shown.server).at(-1)).toEqual({
      environment: "prod",
      base: commit("a"),
      online: true,
    });
    await type(shown, "ruralz.yaml", "x");
    await pause();
    await screen.findByText("Not fetched");
    expect(checks(shown.server).at(-1)).not.toHaveProperty("online");
  });

  test("fetches no artifacts for a viewer, who may edit and submits nothing", async () => {
    const shown = open("/editor/prod?file=ruralz.yaml", {
      grants: [inEnvironment("viewer", "prod")],
    });
    await type(shown, "ruralz.yaml", "x");
    const description = "Needs the editor role for Environment prod.";
    screen.getByRole("button", { name: "Check the artifacts too", description });
    screen.getByRole("button", { name: "Submit", description });
  });

  test("that fails says why and is tried again", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { server, branch } = open();
    server.on("changes.validate", () => refuse(503, "RZ-CP-010", "too many renders wait"));
    await screen.findByText("The check failed.");
    screen.getByText("Not checked");
    branch.serve(server);
    await act(() => vi.advanceTimersByTimeAsync(2_000));
    await screen.findByText("Valid");
    expect(screen.queryByText("The check failed.")).toBeNull();
  });

  test("is not sent for more than Ruralz Control takes", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const shown = open("/editor/prod?file=ruralz.yaml");
    await screen.findByText("Valid");
    act(() => {
      shown.services.drafts.keep("prod", {
        base: commit("a"),
        edits: new Map(
          ["a", "b"].map((path) => [path, { was: undefined, is: text("x".repeat(maxEdit / 2)) }]),
        ),
      });
    });
    await pause();
    const why = "The edit holds more than the 8.0 MiB that Ruralz Control takes.";
    await screen.findByText("Not checked");
    screen.getByRole("button", { name: "Submit", description: why });
    expect(checks(shown.server)).toHaveLength(1);
  });
});

describe("a branch that moves", () => {
  test("is told by the next check, and its newest commit is taken in on request", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const shown = open("/editor/prod?file=ruralz.yaml");
    const { user, branch, server, services } = shown;
    await screen.findByText("Valid");
    await user.click(screen.getByRole("button", { name: "Take in the newest commit" }));
    await screen.findByText("The branch has no newer commit.");
    await type(shown, "ruralz.yaml", "mine: 1\n");
    branch.commit("b", { "routes/orders.yaml": text("kind: Route\n") });
    await pause();
    const told = await screen.findByText(/^Branch main has moved to commit/);
    expect(textOf(told)).toContain("commit bbbbbbbbbbbb.");
    expect((await fieldOf("ruralz.yaml")).value).toBe("kind: Gateway\nmine: 1\n");
    await user.click(screen.getByRole("button", { name: "Take in the newest commit" }));
    await screen.findByText("Took in commit bbbbbbbbbbbb.");
    // The branch left the edited file alone, so the edit goes on as it was.
    expect((await fieldOf("ruralz.yaml")).value).toBe("kind: Gateway\nmine: 1\n");
    expect(screen.queryByText(/^Branch main has moved to commit/)).toBeNull();
    expect(services.drafts.getSnapshot().drafts.get("prod")?.base).toBe(commit("b"));
    await user.click(screen.getByRole("link", { name: "routes/orders.yaml" }));
    expect((await fieldOf("routes/orders.yaml")).value).toBe("kind: Route\n");
    expect(checks(server).at(-1)).toMatchObject({ base: commit("b") });
  });

  test("and changed an edited file leaves the choice to the user", async () => {
    const shown = open("/editor/prod?file=ruralz.yaml");
    const { user, branch, server } = shown;
    await type(shown, "ruralz.yaml", "mine: 1\n");
    await user.click(screen.getByRole("link", { name: "routes/orders.yaml" }));
    await type(shown, "routes/orders.yaml", "mine: 1\n");
    await user.click(screen.getByRole("link", { name: "plugins/geo.wasm" }));
    await user.click(await screen.findByRole("button", { name: "Delete" }));
    branch.commit("b", {
      "ruralz.yaml": text("kind: Gateway\ntheirs: 1\n"),
      "routes/orders.yaml": text("kind: Route\n"),
    });
    await user.click(screen.getByRole("button", { name: "Take in the newest commit" }));
    await screen.findByText("Took in commit bbbbbbbbbbbb.");
    expect(listed()).toEqual([
      "plugins/geo.wasm Deleted 10 bytes",
      "routes/orders.yaml Changed on the branch too 47 bytes",
      "ruralz.yaml Changed on the branch too 22 bytes",
    ]);
    screen.getByRole("button", {
      name: "Submit",
      description: "Choose your version of routes/orders.yaml or the branch's first.",
    });
    const orders = within(screen.getByRole("region", { name: "routes/orders.yaml" }));
    orders.getByText(/^The branch changed this file after your edit began./);
    await user.click(
      orders.getByRole("button", { name: "Take the branch's version of routes/orders.yaml" }),
    );
    const gateway = within(screen.getByRole("region", { name: "ruralz.yaml" }));
    // Your version is shown as a change of the branch's.
    expect(gateway.getAllByRole("row").map(textOf)).toEqual(
      expect.arrayContaining(["2- Removed theirs: 1", "2+ Added mine: 1"]),
    );
    await user.click(gateway.getByRole("button", { name: "Keep your version of ruralz.yaml" }));
    expect(listed()).toEqual([
      "plugins/geo.wasm Deleted 10 bytes",
      "routes/orders.yaml 10 bytes",
      "ruralz.yaml Edited 22 bytes",
    ]);
    server.on("changes.create", () => written);
    await user.click(screen.getByRole("button", { name: "Submit", description: "" }));
    await dialogOf("Submit the edit");
  });

  test("and made the same change ends the edit of that file", async () => {
    const shown = open("/editor/prod?file=ruralz.yaml");
    await type(shown, "ruralz.yaml", "same: 1\n");
    shown.branch.commit("b", { "ruralz.yaml": text("kind: Gateway\nsame: 1\n") });
    await shown.user.click(screen.getByRole("button", { name: "Take in the newest commit" }));
    await screen.findByText("Took in commit bbbbbbbbbbbb.");
    await screen.findByText("No file is edited.");
  });

  test("past the commit of an edit that cannot be read anymore still takes it in", async () => {
    const shown = open("/editor/prod");
    await screen.findByRole("region", { name: "Files" });
    act(() => {
      shown.services.drafts.keep("staging", {
        base: commit("0"),
        edits: new Map([["new.yaml", { was: undefined, is: text("a: 1\n") }]]),
      });
    });
    await shown.user.selectOptions(screen.getByLabelText("Environment"), "staging");
    await screen.findByText(/is not in the fetched history/);
    await shown.user.click(screen.getByRole("button", { name: "Take in the newest commit" }));
    await screen.findByRole("region", { name: "Files" });
    expect(listed()).toContain("new.yaml Added 5 bytes");
  });

  test("says why its newest commit cannot be taken in", async () => {
    const { user, server } = open();
    await screen.findByRole("region", { name: "Files" });
    server.on("changes.files", () => refuse(502, "RZ-CP-011", "branch main cannot be fetched"));
    await user.click(screen.getByRole("button", { name: "Take in the newest commit" }));
    await screen.findByText("Taking in the newest commit failed.");
  });
});

const written: WriteBack = {
  commit: commit("c"),
  base: commit("a"),
  url,
  branch: "ruralz/prod/01j9zk3m7q8r2t4v6x8y0a1b2c",
  environment: "prod",
  user: "dan",
  at: inMinutes(0),
};

describe("submitting an edit", () => {
  /** Opens the dialog that submits an edit of the root file. */
  async function submit(branch = new Branch()) {
    const shown = open("/editor/prod?file=ruralz.yaml", { branch });
    await type(shown, "ruralz.yaml", "x");
    await shown.user.click(screen.getByRole("button", { name: "Submit" }));
    return { ...shown, dialog: await dialogOf("Submit the edit") };
  }

  test("pushes it with a message to a branch of its own, and says where it is", async () => {
    const { user, server, services, dialog } = await submit();
    server.on("changes.create", () => written);
    dialog.getByText("The edit as it is now is not checked yet.");
    expect(dialog.getAllByRole("listitem").map(textOf)).toEqual(["Edited ruralz.yaml"]);
    await user.click(dialog.getByRole("button", { name: "Submit" }));
    dialog.getByText("Say what the edit does.");
    await user.type(dialog.getByLabelText("Commit message"), "Name the gateway");
    await user.click(dialog.getByRole("button", { name: "Submit" }));
    const told = await screen.findByText(/^Pushed commit/);
    expect(textOf(told)).toBe(
      `Pushed commit cccccccccccc to branch ${written.branch} of ${url} Copy`,
    );
    screen.getByText("Open a pull request from it. The Nodes get the change after its merge.");
    await user.click(screen.getByRole("button", { name: "Copy the branch" }));
    expect(await navigator.clipboard.readText()).toBe(written.branch);
    expect(server.inputs("changes.create").map(({ body }) => body)).toEqual([
      {
        environment: "prod",
        base: commit("a"),
        files: [{ path: "ruralz.yaml", text: "kind: Gateway\nx" }],
        message: "Name the gateway",
      },
    ]);
    expect(screen.queryByRole("dialog")).toBeNull();
    // The edit is on its branch now, and the editor shows the tracked one again.
    expect(services.drafts.getSnapshot().drafts.size).toBe(0);
    expect((await fieldOf("ruralz.yaml")).value).toBe("kind: Gateway\n");
    screen.getByRole("button", { name: "Submit", description: "Nothing is edited." });
    await user.click(screen.getByRole("button", { name: "Dismiss" }));
    expect(screen.queryByText(/^Pushed commit/)).toBeNull();
  });

  test("is allowed with errors, which it names", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const branch = new Branch();
    branch.check = () => ({
      valid: false,
      diagnostics: [{ code: "RZ-CFG-012", severity: "error", message: "no Upstream orders" }],
    });
    const { user, server, dialog } = await submit(branch);
    server.on("changes.create", () => written);
    await pause();
    await dialog.findByText(/^The check found 1 error. You can submit it all the same/);
    await user.type(dialog.getByLabelText("Commit message"), "Try");
    await user.click(dialog.getByRole("button", { name: "Submit" }));
    await screen.findByText(/^Pushed commit/);
  });

  test("says nothing of a check that found the edit valid", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { dialog } = await submit();
    dialog.getByText("The edit as it is now is not checked yet.");
    await pause();
    await vi.waitFor(() => {
      expect(dialog.queryByText("The edit as it is now is not checked yet.")).toBeNull();
    });
    expect(dialog.queryByText(/^The check found/)).toBeNull();
  });

  test("keeps the edit when the branch changed the same file", async () => {
    const { user, server, services, dialog } = await submit();
    server.on("changes.create", () =>
      refuse(
        409,
        "RZ-CP-012",
        `ruralz.yaml changed on branch main after commit ${commit("a")}, which the edit was made on`,
      ),
    );
    await user.type(dialog.getByLabelText("Commit message"), "Try");
    await user.click(dialog.getByRole("button", { name: "Submit" }));
    const alert = textOf(await dialog.findByRole("alert"));
    expect(alert).toContain("ruralz.yaml changed on branch main after commit");
    expect(alert).toContain("take in the newest commit");
    await user.click(dialog.getByRole("button", { name: "Cancel" }));
    expect(services.drafts.getSnapshot().drafts.size).toBe(1);
  });

  test("without an answer says where to look for what became of it", async () => {
    const { user, server, dialog } = await submit();
    server.on("changes.create", () => {
      throw new TypeError("connection lost");
    });
    await user.type(dialog.getByLabelText("Commit message"), "Try");
    await user.click(dialog.getByRole("button", { name: "Submit" }));
    await dialog.findByText("It may be pushed all the same: the audit log tells.");
  });

  test.each([
    ["a message that is too long", "x".repeat((16 << 10) + 1), "At most 16 KiB."],
    ["a control character", "a\u0007b", "It holds a control character."],
  ])("refuses %s", async (_, message, want) => {
    const { user, dialog } = await submit();
    const field = dialog.getByLabelText("Commit message");
    await user.click(field);
    await user.paste(message);
    await user.click(dialog.getByRole("button", { name: "Submit" }));
    dialog.getByText(want);
  });
});

test("the editor needs a role before it reads anything", async () => {
  open("/editor", { grants: [global("auditor")] });
  await screen.findByText(/^Needs the viewer role/);
});
