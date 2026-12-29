// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { act, screen, within } from "@testing-library/react";
import { describe, expect, test, vi } from "vitest";
import type { RevisionDetail } from "../../api/schema.gen";
import { liveEvery } from "../../app/resource";
import { global } from "../../test/data";
import {
  diff,
  digestOf,
  environmentOf,
  fleetServer,
  omit,
  revisionOf,
  sourceOf,
} from "../../test/fleet";
import { factsOf, openConsole, rowsOf, tableOf, textOf } from "../../test/render";
import { refuse } from "../../test/server";

/** Returns the parameters of a link's address. */
const queryOf = (link: HTMLElement) =>
  Object.fromEntries(new URL(link.getAttribute("href") ?? "", "https://x").searchParams);

describe("the Revisions", () => {
  test("are listed with their source, impact and what lacks a signature", async () => {
    const server = fleetServer(global("viewer")).on("revisions.list", () => ({
      revisions: [
        revisionOf("a", { impacts: ["security", "traffic"], grantsCapability: true }),
        omit(
          revisionOf("b", {
            inUse: false,
            tombstoned: true,
            impacts: [],
            source: sourceOf({ kind: "push", name: "ci" }),
          }),
          "signingKeyId",
        ),
      ],
    }));
    openConsole("/revisions", server);
    const rows = rowsOf(await tableOf("Revisions, newest first"));
    expect(rows.map((row) => [...row.slice(0, 5), row[6]])).toEqual([
      [
        "rev-aaaaaaaaaaaaCopy In use",
        "prod",
        "Commit 0123456789ab Raise the timeout",
        "security grants a Capability traffic",
        "Programmed",
        "Compare",
      ],
      [
        "rev-bbbbbbbbbbbbCopy Tombstoned",
        "prod",
        "Push 0123456789ab by ciNot signed yet",
        "None",
        "Programmed",
        "Compare",
      ],
    ]);
    const compare = screen.getByRole("link", { name: "Compare rev-aaaaaaaaaaaa of prod" });
    expect(queryOf(compare)).toEqual({ to: digestOf("a"), environment: "prod" });
  });

  test("are found by Environment and by name, once that is whole", async () => {
    const server = fleetServer(global("viewer")).on("revisions.list", ({ query }) => ({
      revisions: query?.digestPrefix === undefined ? [revisionOf("a")] : [],
    }));
    const { user } = openConsole("/revisions", server);
    await tableOf("Revisions, newest first");
    await user.selectOptions(await screen.findByLabelText("Environment"), "prod");
    const field = screen.getByLabelText("Revision");
    await user.type(field, "rev-bbbbbbbbbbb");
    await tableOf("Revisions, newest first");
    await user.type(field, "b");
    await screen.findByText("No Environment that your roles cover holds rev-bbbbbbbbbbbb.");
    expect(server.inputs("revisions.list").map(({ query }) => query)).toEqual([
      {},
      { environment: "prod" },
      { environment: "prod", digestPrefix: "bbbbbbbbbbbb" },
    ]);
    expect(window.location.search).toBe("?environment=prod&name=rev-bbbbbbbbbbbb");
  });

  test("come page by page, and new ones by themselves", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const server = fleetServer(global("viewer")).on("revisions.list", ({ query }) =>
      query?.cursor === undefined
        ? { revisions: [revisionOf("b")], next: "x" }
        : { revisions: [revisionOf("c")] },
    );
    const { user } = openConsole("/revisions", server);
    await user.click(await screen.findByRole("button", { name: "Show more" }));
    await screen.findByRole("link", { name: "rev-cccccccccccc" });
    server.on("revisions.list", () => ({ revisions: [revisionOf("a"), revisionOf("b")] }));
    await act(() => vi.advanceTimersByTimeAsync(liveEvery));
    screen.getByRole("link", { name: "rev-aaaaaaaaaaaa" });
    expect(screen.queryByRole("link", { name: "rev-cccccccccccc" })).toBeNull();
  });

  test("say when there is none", async () => {
    const server = fleetServer(global("viewer")).on("revisions.list", () => ({ revisions: [] }));
    openConsole("/revisions", server);
    await screen.findByText("No Revision is recorded, or your roles cover none.");
  });
});

describe("a Revision", () => {
  const artifact = `ghcr.io/acme/geo-block@sha256:${"1".repeat(64)}`;
  const resource = (kind: string, name: string) => ({
    resource: { kind, metadata: { name }, spec: { a: 1 } },
    conditions: [],
  });

  function opened(change: Partial<RevisionDetail> = {}) {
    const server = fleetServer(global("viewer"))
      .on("revisions.get", () => revisionOf("a", change))
      .on("revisions.resources.list", ({ query }) => ({
        resources:
          query?.kind === undefined
            ? [resource("Route", "orders"), resource("Upstream", "orders")]
            : [],
      }));
    const digest = encodeURIComponent(digestOf("a"));
    return openConsole(`/revisions/${digest}?environment=prod`, server);
  }

  test("shows where it comes from and who signed it", async () => {
    const { server } = opened({
      environments: ["prod", "staging"],
      artifacts: [artifact],
      signatures: [{ artifact, signers: ["https://issuer.example ci@acme.example"] }],
    });
    await screen.findByRole("heading", { level: 1, name: "Revision rev-aaaaaaaaaaaa" });
    await tableOf("Resources by kind and name");
    expect(factsOf()).toMatchObject({
      Digest: `${digestOf("a")}Copy`,
      Use: "In use",
      Environment: "prod",
      "Recorded by others": "staging",
      Source: "Commit 0123456789ab Raise the timeout Copy",
      Repository: "https://git.shop.example/bundle.git",
      Authors: "ana Verified",
      "Signing key": "sha256:555555555555…Copy",
      "Needs of a Node": "ruralz/v1alpha1 level 2",
      Content: "20 KiB, download",
    });
    const content = screen.getByRole("link", { name: "download" });
    expect(content.getAttribute("download")).toBe("rev-aaaaaaaaaaaa.json");
    expect(content.getAttribute("href")).toBe(
      `/api/v1/revisions/${encodeURIComponent(digestOf("a"))}/content?environment=prod`,
    );
    expect(queryOf(screen.getByRole("link", { name: "staging" }))).toEqual({
      environment: "staging",
    });
    expect(rowsOf(screen.getByRole("table", { name: "Plugin and policy artifacts" }))).toEqual([
      [artifact, "Signed by https://issuer.example ci@acme.example"],
    ]);
    expect(server.inputs("revisions.get")).toMatchObject([{ query: { environment: "prod" } }]);
  });

  test("that no online key has signed yet says so", async () => {
    const server = fleetServer(global("viewer"))
      .on("revisions.get", () => omit(revisionOf("a"), "signingKeyId"))
      .on("revisions.resources.list", () => ({ resources: [] }));
    openConsole(`/revisions/${encodeURIComponent(digestOf("a"))}?environment=prod`, server);
    await screen.findByRole("heading", { level: 1, name: "Revision rev-aaaaaaaaaaaa" });
    expect(factsOf()).toMatchObject({ "Signing key": "Not signed yet" });
  });

  test("shows what it changed, and leads to a comparison with another", async () => {
    const { server } = opened();
    await screen.findByText("1 resource changed: 1 modified. 1 Route chain changed.");
    screen.getByText("spec.timeouts.request: 5s -> 10s");
    const compare = screen.getByRole("link", { name: "Compare with another" });
    expect(queryOf(compare)).toEqual({ to: digestOf("a"), environment: "prod" });
    expect(server.inputs("revisions.diff").map(({ query }) => query)).toEqual([
      { environment: "prod" },
    ]);
  });

  test("shows its resources, those of one kind too", async () => {
    const { user, server } = opened();
    const table = within(await tableOf("Resources by kind and name"));
    await user.click(table.getByRole("button", { name: "Details of Route orders" }));
    table.getByText(/"kind": "Route"/);
    await user.selectOptions(screen.getByLabelText("Kind"), "Plugin");
    await screen.findByText("It holds no Plugin.");
    expect(window.location.search).toBe("?environment=prod&kind=Plugin");
    expect(server.inputs("revisions.resources.list").map(({ query }) => query)).toEqual([
      { environment: "prod" },
      { environment: "prod", kind: "Plugin" },
    ]);
  });

  test("shows the content that its resources pin by digest", async () => {
    const image = `ghcr.io/acme/stock:2@${digestOf("c")}`;
    const { user } = opened({
      pinned: [
        {
          file: "pb/cart.pb",
          digest: digestOf("b"),
          bytes: 1536,
          resources: Array.from({ length: 11 }, (_, i) => ({
            kind: "Upstream",
            name: `cart-${i}`,
          })),
        },
        { image, digest: digestOf("c"), resources: [{ kind: "Route", name: "shop" }] },
      ],
    });
    const table = await tableOf("Content that the resources pin by digest");
    const [file, other] = rowsOf(table);
    expect(file?.slice(0, 3)).toEqual(["File pb/cart.pb", "sha256:bbbbbbbbbbbb…Copy", "1.5 KiB"]);
    expect(other).toEqual([
      `Image ${image}`,
      "sha256:cccccccccccc…Copy",
      "Not recorded",
      "Route shop",
    ]);
    expect(within(table).getAllByRole("listitem")).toHaveLength(11);
    await user.click(within(table).getByRole("button", { name: "Show more" }));
    within(table).getByText("Upstream cart-10");
  });

  test("that is tombstoned says that nothing returns to it", async () => {
    opened({ tombstoned: true, inUse: false });
    await screen.findByText("It holds the hash of a revoked API key, so no Cluster returns to it.");
    expect(factsOf()).toMatchObject({ Use: "Tombstoned" });
  });

  test("that nothing uses is told apart", async () => {
    opened({ inUse: false });
    await tableOf("Resources by kind and name");
    expect(factsOf()).not.toHaveProperty("Use");
    expect(factsOf()).not.toHaveProperty("Recorded by others");
    expect(screen.queryByRole("table", { name: "Plugin and policy artifacts" })).toBeNull();
    expect(screen.queryByRole("heading", { name: "Pinned content" })).toBeNull();
  });

  test("that is not recorded says so", async () => {
    const server = fleetServer(global("viewer")).on("revisions.get", () =>
      refuse(404, "RZ-CP-008", `not found: Revision ${digestOf("f")}`),
    );
    openConsole(`/revisions/${digestOf("f")}`, server);
    expect(textOf(await screen.findByRole("alert"))).toContain("Not found: Revision sha256:ffff");
  });
});

describe("comparing two Revisions", () => {
  const compared = (query: Record<string, string>) =>
    `/revisions/compare?${new URLSearchParams(query).toString()}`;
  const side = (name: string) => within(screen.getByRole("group", { name }));

  test("starts with the choice of one, which the Revision before it is compared with", async () => {
    const { user, server } = openConsole("/revisions", fleetServer(global("viewer")));
    await user.click(await screen.findByRole("link", { name: "Compare two" }));
    screen.getByText("Choose the Revision whose changes you want to see.");
    screen.getByRole("button", { name: "Swap", description: "Choose both Revisions first." });
    expect(side("To").getAllByRole("option").map(textOf)).toContain("Choose a Revision");
    await side("To").findByRole("option", { name: "prod" });
    await user.selectOptions(side("To").getByLabelText("Environment"), "prod");
    await side("To").findByRole("option", {
      name: "rev-aaaaaaaaaaaa, Commit 0123456789ab Raise the timeout",
    });
    await user.selectOptions(side("To").getByLabelText("Revision"), digestOf("a"));
    await screen.findByRole("heading", {
      name: "Changes from the Revision before it to rev-aaaaaaaaaaaa",
    });
    await screen.findByText("spec.timeouts.request: 5s -> 10s");
    expect(server.inputs("revisions.diff")).toMatchObject([
      { path: { digest: digestOf("a") }, query: { environment: "prod" } },
    ]);
  });

  test("takes each from its own Environment, and swaps them", async () => {
    const query = {
      from: digestOf("b"),
      fromEnvironment: "staging",
      to: digestOf("a"),
      environment: "prod",
    };
    const server = fleetServer(global("viewer")).on("environments.list", () => ({
      environments: [environmentOf("prod"), environmentOf("staging")],
    }));
    const { user } = openConsole(compared(query), server);
    await screen.findByRole("heading", {
      name: "Changes from rev-bbbbbbbbbbbb to rev-aaaaaaaaaaaa",
    });
    await screen.findByText("spec.timeouts.request: 5s -> 10s");
    await user.click(screen.getByRole("button", { name: "Swap" }));
    await screen.findByRole("heading", {
      name: "Changes from rev-aaaaaaaaaaaa to rev-bbbbbbbbbbbb",
    });
    expect(server.inputs("revisions.diff").map((input) => [input.path, input.query])).toEqual([
      [{ digest: digestOf("a") }, omit(query, "to")],
      [
        { digest: digestOf("b") },
        { environment: "staging", from: digestOf("a"), fromEnvironment: "prod" },
      ],
    ]);
  });

  test("takes the older one from where the user chooses it", async () => {
    const server = fleetServer(global("viewer")).on("environments.list", () => ({
      environments: [environmentOf("prod"), environmentOf("staging")],
    }));
    const { user } = openConsole(compared({ to: digestOf("a"), environment: "prod" }), server);
    await screen.findByText("spec.timeouts.request: 5s -> 10s");
    await side("From").findByRole("option", { name: "staging" });
    await user.selectOptions(side("From").getByLabelText("Environment"), "staging");
    await side("From").findByRole("option", {
      name: "rev-bbbbbbbbbbbb, Commit 0123456789ab Raise the timeout",
    });
    await user.selectOptions(side("From").getByLabelText("Revision"), digestOf("b"));
    await screen.findByRole("heading", {
      name: "Changes from rev-bbbbbbbbbbbb to rev-aaaaaaaaaaaa",
    });
    await vi.waitFor(() => {
      expect(server.inputs("revisions.diff").at(-1)).toMatchObject({
        path: { digest: digestOf("a") },
        query: { environment: "prod", from: digestOf("b"), fromEnvironment: "staging" },
      });
    });
  });

  test("asks for the Revision again once the Environment changes", async () => {
    const query = { from: digestOf("b"), to: digestOf("a"), environment: "prod" };
    const server = fleetServer(global("viewer")).on("environments.list", () => ({
      environments: [environmentOf("prod"), environmentOf("staging")],
    }));
    const { user } = openConsole(compared(query), server);
    await screen.findByText("spec.timeouts.request: 5s -> 10s");
    // Without an Environment of its own, the first one is of the second one's.
    expect(side("From").getByLabelText<HTMLSelectElement>("Environment").value).toBe("prod");
    await side("To").findByRole("option", { name: "staging" });
    await user.selectOptions(side("To").getByLabelText("Environment"), "staging");
    screen.getByText("Choose the Revision whose changes you want to see.");
    expect(new URLSearchParams(window.location.search).get("to")).toBeNull();
  });

  test("shows one that is gone from the list, and what Ruralz Control says of it", async () => {
    const server = fleetServer(global("viewer")).on("revisions.diff", () =>
      refuse(404, "RZ-CP-008", "not found"),
    );
    openConsole(compared({ to: digestOf("f"), environment: "prod" }), server);
    await screen.findByRole("alert");
    expect(side("To").getByLabelText<HTMLSelectElement>("Revision").value).toBe(digestOf("f"));
    side("To").getByRole("option", { name: "rev-ffffffffffff" });
  });

  test("of a format that this release does not know says so", async () => {
    const server = fleetServer(global("viewer")).on("revisions.diff", () => ({
      ...diff,
      format: "ruralz.diff.v2",
    }));
    openConsole(compared({ to: digestOf("a"), environment: "prod" }), server);
    await screen.findByText(/^This diff is in a format of another release/);
  });

  test("is read once, as it never changes", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const server = fleetServer(global("viewer"));
    openConsole(compared({ to: digestOf("a"), environment: "prod" }), server);
    await screen.findByText("spec.timeouts.request: 5s -> 10s");
    await act(() => vi.advanceTimersByTimeAsync(3 * liveEvery));
    expect(server.inputs("revisions.diff")).toHaveLength(1);
  });
});
