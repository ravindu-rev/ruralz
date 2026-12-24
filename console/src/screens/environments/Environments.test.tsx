// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { act, screen, within } from "@testing-library/react";
import { describe, expect, test, vi } from "vitest";
import type { Grant, PromotionDetail } from "../../api/schema.gen";
import { liveEvery } from "../../app/resource";
import { inMinutes } from "../../test/browser";
import { global } from "../../test/data";
import {
  digestOf,
  environmentOf,
  fleetServer,
  inCluster,
  inEnvironment,
  omit,
  programmed,
  promotionOf,
  sourceOf,
} from "../../test/fleet";
import {
  dialogOf,
  factsOf,
  giveCode,
  openConsole,
  rowsOf,
  tableOf,
  textOf,
} from "../../test/render";
import { refuse } from "../../test/server";

const id = promotionOf().id;

describe("the promotion chain", () => {
  const dev = environmentOf("dev", { clusters: [] });
  const staging = environmentOf("staging", {
    spec: { promotion: { from: "dev" } },
    conditions: [
      ...programmed.slice(0, 2),
      { type: "Programmed", status: "False", reason: "RolloutPending" },
    ],
    promotions: [
      promotionOf({ id, state: "running", environment: "staging" }),
      promotionOf({ id: `${id}2`, state: "queued", environment: "staging" }),
    ],
  });
  const prod = environmentOf("prod", {
    spec: { promotion: { from: "staging", requireApproval: true } },
    clusters: [
      { name: "prod-eu", promoted: digestOf("a") },
      { name: "prod-us", promoted: digestOf("b") },
      { name: "prod-za" },
    ],
    mixed: true,
    promotions: [promotionOf({ state: "stopped" })],
  });

  test("has every Environment under the one it promotes from, with its Clusters and promotions", async () => {
    const server = fleetServer(global("viewer")).on("environments.list", ({ query }) =>
      // The chain needs every page.
      query?.cursor === undefined
        ? { environments: [omit(dev, "revision"), prod], next: "prod" }
        : { environments: [staging] },
    );
    openConsole("/environments", server);
    const table = await tableOf("Promotion chain");
    expect(rowsOf(table)).toEqual([
      ["dev", "Its source", "None yet", "It has no Cluster", "Programmed", "None open"],
      [
        "staging",
        "dev",
        "rev-aaaaaaaaaaaaCopy",
        "staging-eu rev-aaaaaaaaaaaaCopy",
        "Not programmed yet",
        "RunningQueued",
      ],
      [
        "prod",
        "staging, with an approval",
        "rev-aaaaaaaaaaaaCopy",
        "Mixedprod-eu rev-aaaaaaaaaaaaCopyprod-us rev-bbbbbbbbbbbbCopyprod-za nothing yet",
        "Programmed",
        "Stopped",
      ],
    ]);
    const depths = [...table.querySelectorAll("tbody th")].map(
      (cell) => cell.querySelectorAll(".depth").length,
    );
    expect(depths).toEqual([0, 1, 2]);
    expect(server.inputs("environments.list").map(({ query }) => query)).toEqual([
      { limit: "1000" },
      { limit: "1000", cursor: "prod" },
    ]);
    const stopped = within(table).getByRole("link", { name: "Stopped" });
    expect(stopped.getAttribute("href")).toBe(`/console/environments/promotions/${id}`);
  });

  test("is read again every ten seconds", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const server = fleetServer(global("viewer"));
    openConsole("/environments/chain", server);
    await tableOf("Promotion chain");
    server.on("environments.list", () => ({ environments: [prod] }));
    await act(() => vi.advanceTimersByTimeAsync(liveEvery));
    screen.getByText("Mixed");
  });

  test("says when there is nothing to see", async () => {
    // A role on a Cluster covers no Environment.
    const server = fleetServer(inCluster("viewer", "prod-eu")).on("environments.list", () => ({
      environments: [],
    }));
    openConsole("/environments", server);
    await screen.findByText("No Environment is defined, or your roles cover none.");
  });
});

describe("an Environment", () => {
  test("has its definition, its newest change and its Clusters", async () => {
    const server = fleetServer(global("viewer")).on("environments.get", () =>
      environmentOf("prod", {
        spec: {
          overlay: "live",
          promotion: { from: "staging" },
          variables: { region: "eu", LIMIT: "100" },
        },
        clusters: [{ name: "prod-eu", promoted: digestOf("b") }, { name: "prod-us" }],
        mixed: true,
        promotions: [promotionOf({ needs: 2 })],
      }),
    );
    const { user } = openConsole("/environments/chain/prod", server);
    await screen.findByRole("heading", { level: 1, name: "Environment prod" });
    await tableOf("Clusters of prod, in the order a promotion takes them");
    expect(document.title).toBe("Environment prod - Ruralz Console");
    expect(factsOf()).toMatchObject({
      "Takes changes from": "staging",
      Overlay: "overlays/live",
      Variables: "region=euLIMIT=100",
      "Defined by": "Commit 0123456789ab Raise the timeout",
      Revision: "rev-aaaaaaaaaaaaCopy",
      Authors: "ana Verified",
    });
    screen.getByText(/^Its Clusters completed different Revisions\./);
    expect(rowsOf(screen.getByRole("table", { name: /^Clusters of prod/ }))).toEqual([
      ["prod-eu", "rev-bbbbbbbbbbbbCopy"],
      ["prod-us", "Nothing yet"],
    ]);
    const [promotion] = rowsOf(screen.getByRole("table", { name: "Promotions, newest first" }));
    expect(promotion?.slice(0, 4)).toEqual([
      id,
      "rev-aaaaaaaaaaaaCopy",
      "Commit 0123456789ab Raise the timeout",
      "Awaits approval0 of 2 approvals.",
    ]);
    await user.click(screen.getByRole("link", { name: "All Environments" }));
    await tableOf("Promotion chain");
  });

  test("tells what is wrong with a change that did not build", async () => {
    const source = sourceOf({ subject: "Break it" });
    const levels = { "ruralz/v1alpha1": 2 };
    const failed = environmentOf("prod", {
      conditions: [
        { type: "Accepted", status: "False", reason: "InvalidSpec", message: "RZ-CFG-003" },
        { type: "ResolvedRefs", status: "Unknown", reason: "NotChecked" },
        { type: "Programmed", status: "False", reason: "RolloutPending" },
      ],
      builds: [
        {
          id: "b3",
          source,
          at: inMinutes(-1),
          schemaLevels: levels,
          code: "RZ-CFG-003",
          diagnostics: [
            { code: "RZ-CFG-003", severity: "error", file: "a.yaml", line: 2, message: "is wrong" },
          ],
        },
        {
          id: "b2",
          source,
          at: inMinutes(-2),
          schemaLevels: levels,
          code: "RZ-CP-011",
          retry: true,
        },
        { id: "b1", source, at: inMinutes(-3), schemaLevels: levels, digest: digestOf("a") },
      ],
    });
    openConsole(
      "/environments/chain/prod",
      fleetServer(global("viewer")).on("environments.get", () => failed),
    );
    const builds = rowsOf(await tableOf("Builds of prod, newest first"));
    expect(builds.map((row) => row.slice(1))).toEqual([
      ["Commit 0123456789ab Break it", "Failed RZ-CFG-003", "ruralz/v1alpha1 level 2"],
      ["Commit 0123456789ab Break it", "Failed RZ-CP-011, tried again", "ruralz/v1alpha1 level 2"],
      ["Commit 0123456789ab Break it", "rev-aaaaaaaaaaaaCopy", "ruralz/v1alpha1 level 2"],
    ]);
    expect(factsOf()).toMatchObject({ Revision: "None, as its build failed" });
    screen.getByText("Not accepted");
    screen.getByText("References not checked");
    screen.getByText("a.yaml:2");
  });

  test("may be new, with nothing built or bound yet", async () => {
    const fresh = omit(environmentOf("prod", { clusters: [], builds: [] }), "revision");
    openConsole(
      "/environments/chain/prod",
      fleetServer(global("viewer")).on("environments.get", () => fresh),
    );
    await screen.findByText("No change of its Bundle was built yet.");
    screen.getByText("No Cluster names this Environment, so nothing delivers its Revisions.");
    screen.getByText("None is open. Each new Revision starts one.");
    expect(factsOf()).toMatchObject({
      "Takes changes from": "Its source",
      Overlay: "overlays/prod, if the Bundle has it",
    });
  });

  test("that is not defined says so", async () => {
    const server = fleetServer(global("viewer")).on("environments.get", () =>
      refuse(404, "RZ-CP-008", "not found: Environment lost"),
    );
    openConsole("/environments/chain/lost", server);
    expect(textOf(await screen.findByRole("alert"))).toContain("Not found: Environment lost.");
  });
});

describe("the promotions", () => {
  test("are filtered by Environment and state, which the address keeps", async () => {
    const server = fleetServer(global("viewer")).on("promotions.list", ({ query }) => ({
      promotions: query?.state === "queued" ? [] : [promotionOf()],
    }));
    const { user } = openConsole("/environments/promotions?state=lost", server);
    const [first] = rowsOf(await tableOf("Promotions, newest first"));
    expect(first?.slice(0, 3)).toEqual([id, "rev-aaaaaaaaaaaaCopy", "prod"]);
    await screen.findByRole("option", { name: "prod" });
    await user.selectOptions(screen.getByLabelText("Environment"), "prod");
    await user.selectOptions(screen.getByLabelText("State"), "Queued");
    await screen.findByText("No promotion matches.");
    expect(window.location.search).toBe("?environment=prod&state=queued");
    // A state that does not exist selects nothing, so it is not asked for.
    expect(server.inputs("promotions.list").map(({ query }) => query)).toEqual([
      {},
      { environment: "prod" },
      { environment: "prod", state: "queued" },
    ]);
  });

  test("come page by page", async () => {
    const server = fleetServer(global("viewer")).on("promotions.list", ({ query }) =>
      query?.cursor === undefined
        ? { promotions: [promotionOf()], next: id }
        : { promotions: [promotionOf({ id: `${id}0` })] },
    );
    const { user } = openConsole("/environments/promotions", server);
    await screen.findByText(/^There are older promotions\./);
    await user.click(screen.getByRole("button", { name: "Show more" }));
    await screen.findByRole("link", { name: `${id}0` });
    expect(screen.queryByRole("button", { name: "Show more" })).toBeNull();
  });

  test("of definitions name what they define", async () => {
    const definitions = promotionOf({
      kind: "definitions",
      changes: [
        { kind: "Environment", name: "prod", environment: {}, relaxes: ["requireApproval"] },
        { kind: "Cluster", name: "old", deleted: true, relaxes: [] },
      ],
    });
    openConsole(
      "/environments/promotions",
      fleetServer(global("viewer")).on("promotions.list", () => ({
        promotions: [omit(definitions, "environment", "digest")],
      })),
    );
    const [row] = rowsOf(await tableOf("Promotions, newest first"));
    expect(row?.slice(1, 3)).toEqual(["Defines Environment prodDeletes Cluster old", ""]);
  });
});

/** Opens a promotion for dan with some grants. */
function promotion(change: Partial<PromotionDetail>, ...grants: Grant[]) {
  const server = fleetServer(...grants);
  let shown = promotionOf(change);
  server.on("promotions.get", () => shown);
  const page = openConsole(`/environments/promotions/${id}`, server);
  return {
    ...page,
    /** Changes what the server answers from now on. */
    become: (next: Partial<PromotionDetail>) => {
      shown = promotionOf({ ...change, ...next });
      return shown;
    },
  };
}

describe("a promotion", () => {
  test("shows what its Revision changes in each Cluster", async () => {
    promotion(
      {
        needs: 2,
        approvals: [{ user: "bo", at: inMinutes(-5) }],
        requestedBy: "cy",
        startedAt: inMinutes(-1),
        impact: [
          {
            cluster: "prod-eu",
            from: digestOf("b"),
            impacts: ["security"],
            grantsCapability: false,
            unknown: false,
          },
          { cluster: "prod-us", impacts: [], grantsCapability: false, unknown: true },
          {
            cluster: "prod-za",
            from: digestOf("a"),
            impacts: [],
            grantsCapability: false,
            unknown: false,
          },
        ],
      },
      global("viewer"),
    );
    const table = await tableOf("What the Revision changes in each Cluster");
    expect(rowsOf(table)).toEqual([
      ["prod-eu", "rev-bbbbbbbbbbbbCopy", "security", "Compare"],
      [
        "prod-us",
        "Nothing, it is the first",
        "Unknown as one of the two Revisions fails the checks of this release",
        "",
      ],
      ["prod-za", "rev-aaaaaaaaaaaaCopy", "None", ""],
    ]);
    const compare = screen.getByRole("link", { name: "Compare for prod-eu" });
    expect(new URL(compare.getAttribute("href") ?? "", "https://x").searchParams.toString()).toBe(
      new URLSearchParams({
        from: digestOf("b"),
        fromEnvironment: "prod",
        to: digestOf("a"),
        environment: "prod",
      }).toString(),
    );
    const facts = factsOf();
    expect(facts).toMatchObject({
      State: "Awaits approval1 of 2 approvals, by bo.",
      Brings: "rev-aaaaaaaaaaaaCopy to Environment prod",
      "Retried by": "cy",
    });
    expect(facts["Approvals"]).toMatch(/^1 of 2 approvalsbo, 2026-12-22 .* 5 min ago$/);
    // A viewer sees which decisions there are, and which role they take.
    screen.getByRole("button", {
      name: "Approve",
      description: "Needs the approver role for Environment prod.",
    });
  });

  test("is approved for the Revision that is shown, with a code", async () => {
    const page = promotion({ needs: 2 }, inEnvironment("approver", "prod"), global("viewer"));
    const { user, server, become } = page;
    server.on("promotions.approve", () =>
      become({ approvals: [{ user: "dan", at: inMinutes(0) }] }),
    );
    await user.click(await screen.findByRole("button", { name: "Approve" }));
    const dialog = await dialogOf("Approve rev-aaaaaaaaaaaa to Environment prod");
    dialog.getByText(digestOf("a"));
    dialog.getByText(
      "The Revision rolls out to every Cluster of Environment prod, one after another, once 1 more approver approved it.",
    );
    await user.click(dialog.getByRole("button", { name: "Approve" }));
    await giveCode(page);
    await screen.findByText(
      "Approved rev-aaaaaaaaaaaa to Environment prod: 1 of 2 approvals, by dan.",
    );
    expect(server.inputs("promotions.approve")).toMatchObject([
      { path: { id }, body: { digest: digestOf("a") } },
    ]);
    // Read again, it shows that dan has done their part.
    await screen.findByRole("button", {
      name: "Approve",
      description: "You approved it already: it waits for someone else.",
    });
  });

  test("starts with its last approval", async () => {
    const page = promotion({}, global("approver"), global("viewer"));
    const { user, server, become } = page;
    server.on("promotions.approve", () => become({ state: "queued" }));
    await user.click(await screen.findByRole("button", { name: "Approve" }));
    const dialog = await dialogOf("Approve rev-aaaaaaaaaaaa to Environment prod");
    dialog.getByText(
      "The Revision rolls out to every Cluster of Environment prod, one after another.",
    );
    await user.click(dialog.getByRole("button", { name: "Approve" }));
    await giveCode(page);
    await screen.findByText("Approved rev-aaaaaaaaaaaa to Environment prod.");
    await screen.findByText("Queued");
    expect(screen.queryByRole("button", { name: "Approve" })).toBeNull();
    screen.getByRole("button", { name: "Reject" });
  });

  test("stays as it is when Ruralz Control refuses the approval, which says why", async () => {
    const page = promotion({}, global("approver"), global("viewer"));
    page.server.on("promotions.approve", () =>
      refuse(409, "RZ-CP-008", "promotion is replaced, not awaiting-approval"),
    );
    await page.user.click(await screen.findByRole("button", { name: "Approve" }));
    const dialog = await dialogOf("Approve rev-aaaaaaaaaaaa to Environment prod");
    await page.user.click(dialog.getByRole("button", { name: "Approve" }));
    await giveCode(page);
    expect(textOf(await dialog.findByRole("alert"))).toContain(
      "Promotion is replaced, not awaiting-approval.",
    );
  });

  test("is rejected with a reason, or without one", async () => {
    const { user, server, become } = promotion(
      { state: "queued", needs: 0 },
      global("approver"),
      global("viewer"),
    );
    server.on("promotions.reject", () => become({ state: "rejected", reason: "rejected by dan" }));
    await user.click(await screen.findByRole("button", { name: "Reject" }));
    const dialog = await dialogOf("Reject rev-aaaaaaaaaaaa to Environment prod");
    await user.type(dialog.getByLabelText("Reason, optional"), " Not today {Enter}");
    await user.click(dialog.getByRole("button", { name: "Reject" }));
    await screen.findByText("Rejected rev-aaaaaaaaaaaa to Environment prod.");
    expect(server.inputs("promotions.reject")).toMatchObject([
      { body: { digest: digestOf("a"), reason: "Not today" } },
    ]);
    await screen.findByText("Rejected by dan.");
    expect(screen.queryByRole("button", { name: "Reject" })).toBeNull();
    expect(factsOf()).toMatchObject({ Approvals: "None needed" });
  });

  test("that stopped is retried while no newer change followed", async () => {
    const stopped = { state: "stopped", reason: "Rollout failed" } as const;
    const { user, server, become } = promotion(stopped, global("operator"));
    server
      .on("environments.get", () => environmentOf("prod", { promotions: [promotionOf(stopped)] }))
      .on("promotions.retry", () => become({ state: "queued" }));
    await user.click(await screen.findByRole("button", { name: "Retry" }));
    const dialog = await dialogOf("Retry rev-aaaaaaaaaaaa to Environment prod");
    await user.click(dialog.getByRole("button", { name: "Retry" }));
    await screen.findByText("Retrying rev-aaaaaaaaaaaa to Environment prod.");
    expect(server.inputs("promotions.retry")).toMatchObject([{ path: { id } }]);
    await screen.findByText("Queued");
  });

  test("that stopped is not retried once a newer change followed", async () => {
    promotion({ state: "stopped" }, global("operator"));
    await screen.findByRole("button", {
      name: "Retry",
      description: "A newer change followed it.",
    });
  });

  test("that stopped is not retried without its Environment", async () => {
    const { server } = promotion({ state: "stopped" }, global("operator"));
    server.on("environments.get", () => refuse(404, "RZ-CP-008", "not found"));
    await screen.findByRole("button", {
      name: "Retry",
      description: "Environment prod is not defined anymore.",
    });
  });

  test("that stopped cannot be judged while its Environment cannot be read", async () => {
    const { server } = promotion({ state: "stopped" }, global("operator"));
    server.on("environments.get", () => refuse(503, "RZ-CP-004", "no leader"));
    await screen.findByText(/^No replica leads/);
    expect(screen.queryByRole("button", { name: "Retry" })).toBeNull();
  });

  test("of definitions shows what each change relaxes, and is approved without a digest", async () => {
    const definitions: PromotionDetail = {
      ...omit(promotionOf(), "environment", "digest"),
      kind: "definitions",
      changes: [
        {
          kind: "Environment",
          name: "prod",
          environment: { promotion: { from: "staging" } },
          relaxes: ["requireApproval", "from"],
        },
        { kind: "Cluster", name: "old", deleted: true, relaxes: [] },
      ],
    };
    const server = fleetServer(global("approver"), global("viewer"))
      .on("promotions.get", () => definitions)
      .on("promotions.approve", () => ({ ...definitions, state: "complete" as const }));
    const page = openConsole(`/environments/promotions/${id}`, server);
    expect(rowsOf(await tableOf("Changed definitions"))).toEqual([
      ["Environment prod", "requireApprovalfrom", '{ "promotion": { "from": "staging" } }'],
      ["Cluster old", "Nothing", "Deleted"],
    ]);
    expect(factsOf()).toMatchObject({ Brings: "2 changed definitions" });
    await page.user.click(screen.getByRole("button", { name: "Approve" }));
    const dialog = await dialogOf("Approve 2 changed definitions");
    dialog.getByText("The changed definitions take effect together.");
    await page.user.click(dialog.getByRole("button", { name: "Approve" }));
    await giveCode(page);
    await screen.findByText("Approved 2 changed definitions.");
    expect(server.inputs("promotions.approve")).toMatchObject([{ body: {} }]);
  });

  test("of definitions is rejected without a digest", async () => {
    const definitions: PromotionDetail = {
      ...omit(promotionOf(), "environment", "digest"),
      kind: "definitions",
      changes: [{ kind: "Cluster", name: "old", deleted: true, relaxes: ["canary"] }],
    };
    const server = fleetServer(global("approver"), global("viewer"))
      .on("promotions.get", () => definitions)
      .on("promotions.reject", () => ({ ...definitions, state: "rejected" as const }));
    const { user } = openConsole(`/environments/promotions/${id}`, server);
    await user.click(await screen.findByRole("button", { name: "Reject" }));
    const dialog = await dialogOf("Reject 1 changed definition");
    dialog.getByText("The definitions stay as they are until their source changes again.");
    await user.click(dialog.getByRole("button", { name: "Reject" }));
    await screen.findByText("Rejected 1 changed definition.");
    expect(server.inputs("promotions.reject").map(({ body }) => body)).toEqual([{}]);
  });

  test("is not read while no replica leads", async () => {
    const server = fleetServer(global("viewer")).on("promotions.get", () =>
      refuse(503, "RZ-CP-004", "no leader"),
    );
    openConsole(`/environments/promotions/${id}`, server);
    await screen.findByText(/^No replica leads/);
    expect(screen.getAllByRole("alert")).toHaveLength(1);
  });
});
