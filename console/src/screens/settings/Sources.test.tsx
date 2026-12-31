// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { screen, within } from "@testing-library/react";
import { describe, expect, test } from "vitest";
import type { Sources } from "../../api/schema.gen";
import { inMinutes } from "../../test/browser";
import { global } from "../../test/data";
import { factsOf, openConsole, rowsOf, tableOf, textOf } from "../../test/render";
import { FakeServer, refuse } from "../../test/server";
import { sourceOf } from "../../test/fleet";
import { localText } from "../../ui/timeText";

type Branch = Sources["git"][number];
type Definitions = Sources["definitions"][number];
type CustomResource = NonNullable<Sources["customResourceDefinitions"]>[number];

const url = "https://git.shop.example/bundle.git";
const commit = "0123456789abcdef0123456789abcdef01234567";

function branchOf(change: Partial<Branch> = {}): Branch {
  return {
    url,
    branch: "main",
    control: true,
    bundles: [{ directory: "bundle", environments: ["dev", "prod"] }],
    commit,
    at: inMinutes(-3),
    ...change,
  };
}

function definitionsOf(change: Partial<Definitions> = {}): Definitions {
  return {
    kind: "git",
    source: sourceOf({ ref: commit, path: "control" }),
    at: inMinutes(-2),
    inForce: commit,
    ...change,
  };
}

/** One that names the webhook of this deployment. */
const routes: CustomResource = {
  name: "routes.ruralz.io",
  versions: ["v1alpha1", "v1beta1"],
  storage: "v1alpha1",
  webhook: "gateways/ruralz-control-webhook",
  status: "named",
};

/** The notices of the page, each with what it means and what it says. */
function notices(): string[] {
  return [...document.querySelectorAll(".notice")].map(
    (notice) => `${notice.className.replace("notice ", "")}: ${textOf(notice)}`,
  );
}

function sources(answer: Partial<Sources>) {
  const server = new FakeServer()
    .signIn("vic", [global("viewer")])
    .on("sources.list", () => ({ git: [branchOf()], definitions: [definitionsOf()], ...answer }));
  return openConsole("/settings/sources", server);
}

describe("a tracked branch", () => {
  test("shows its newest commit and what Environments build from it", async () => {
    sources({
      git: [
        branchOf(),
        branchOf({
          url: "ssh://git@git.pay.example/pay.git",
          branch: "release",
          control: false,
          bundles: [{ directory: ".", environments: ["pay"] }],
        }),
      ],
    });
    expect(rowsOf(await tableOf("Tracked branches"))).toEqual([
      [
        "main",
        url,
        "0123456789abCopy",
        expect.stringMatching(/ 3 min ago$/),
        "The Environments and Clusters in control/The Bundle in bundle for dev, prod",
        "Working",
      ],
      [
        "release",
        "ssh://git@git.pay.example/pay.git",
        "0123456789abCopy",
        expect.stringMatching(/ 3 min ago$/),
        "The Bundle in the root for pay",
        "Working",
      ],
    ]);
    expect(screen.getByRole("link", { name: "prod" }).getAttribute("href")).toBe(
      "/console/environments/chain/prod",
    );
  });

  test("that was never fetched says so", async () => {
    sources({ git: [{ url, branch: "main", control: true, bundles: [] }], definitions: [] });
    const [row] = rowsOf(await tableOf("Tracked branches"));
    expect(row?.slice(2, 4)).toEqual(["Not fetched yet", ""]);
    screen.getByText("No Environment and no Cluster is defined yet.");
  });

  test("that cannot be fetched says since when and why, and what stays", async () => {
    sources({
      git: [
        branchOf({
          code: "RZ-CP-011",
          error: "RZ-CP-011: authentication required",
          since: inMinutes(-20),
        }),
      ],
    });
    const [row] = rowsOf(await tableOf("Tracked branches"));
    expect(row?.at(-1)).toBe("Failing");
    const failure = screen.getByText(/^Fetching main of/).closest(".notice");
    expect(textOf(failure)).toMatch(
      /^Fetching main of https:\/\/git\.shop\.example\/bundle\.git fails since .* 20 min ago\. Authentication required\. RZ-CP-011It is tried again at least every 5 minutes\. Until it works, the newest commit stays the one below\.$/,
    );
  });

  test("that never could be fetched has no commit that stays", async () => {
    sources({
      git: [
        { url, branch: "main", control: true, bundles: [], code: "RZ-CP-011", error: "no route" },
      ],
    });
    await tableOf("Tracked branches");
    expect(textOf(screen.getByText(/^Fetching main of/).closest(".notice"))).toMatch(
      /fails\. No route\. RZ-CP-011It is tried again at least every 5 minutes\.$/,
    );
  });

  test("is missing where the process configuration names none", async () => {
    sources({ git: [], definitions: [] });
    await screen.findByText("The process configuration names no Git repository.");
    expect(screen.queryByText(/looks for new commits/)).toBeNull();
  });
});

describe("the definitions", () => {
  test("in force whole say so once", async () => {
    sources({});
    const section = (await screen.findByRole("heading", { name: "Definitions from Git" })).closest(
      "section",
    );
    const facts = factsOf(section ?? undefined);
    expect(facts).toMatchObject({
      "Newest change": "In force",
      Source: "Commit 0123456789ab Raise the timeout Copy",
      Directory: "control",
      Authors: "ana Verified",
    });
    expect(facts).not.toHaveProperty("Newest one in force whole");
    expect(facts).not.toHaveProperty("Held back");
  });

  test("that relax a gate name the promotion that holds it and what is in force", async () => {
    sources({
      definitions: [
        definitionsOf({ inForce: "f".repeat(40), promotion: "01J9ZK3M7Q8R2T4V6X8Y0A1B1P" }),
      ],
    });
    await screen.findByText("Partly in force");
    expect(factsOf()).toMatchObject({
      "Held back": "What relaxes a gate, in promotion 01J9ZK3M7Q8R2T4V6X8Y0A1B1P",
      "Newest one in force whole": "ffffffffffff",
    });
    expect(
      screen.getByRole("link", { name: "01J9ZK3M7Q8R2T4V6X8Y0A1B1P" }).getAttribute("href"),
    ).toBe("/console/environments/promotions/01J9ZK3M7Q8R2T4V6X8Y0A1B1P");
  });

  test("with an error apply nothing, and show what is wrong", async () => {
    const definitions = definitionsOf({
      code: "RZ-CFG-009",
      diagnostics: [
        {
          code: "RZ-CFG-009",
          severity: "error",
          file: "control/environments.yaml",
          line: 12,
          message: "promotion.from names no Environment",
        },
      ],
    });
    sources({
      definitions: [{ ...definitions, inForce: "e".repeat(40) }],
    });
    await screen.findByText("Refused");
    screen.getByText(
      "The newest change has an error, so none of it applies. The definitions before it stay in force.",
    );
    screen.getByText("control/environments.yaml:12");
    screen.getByText("promotion.from names no Environment");
    expect(factsOf()).toMatchObject({ "Newest one in force whole": "eeeeeeeeeeee" });
  });

  test("of Kubernetes objects name their namespace and unverified field managers", async () => {
    const ref = `sha256:${"c".repeat(64)}`;
    sources({
      git: [],
      definitions: [
        {
          kind: "crd",
          source: sourceOf({
            kind: "crd",
            name: "ruralz-control",
            ref,
            authors: [{ name: "kubectl" }],
          }),
          at: inMinutes(-2),
          code: "RZ-CFG-006",
        },
      ],
    });
    await screen.findByRole("heading", { name: "Definitions from Kubernetes" });
    expect(factsOf()).toMatchObject({
      Source: "Kubernetes objects cccccccccccc of namespace ruralz-control Copy",
      Authors: "field manager kubectl Not verified",
      "Newest one in force whole": "None yet",
    });
  });
});

describe("the CustomResourceDefinitions", () => {
  test("show their versions, the stored one, the webhook and whether it converts", async () => {
    sources({
      customResourceDefinitions: [
        routes,
        {
          ...routes,
          name: "policies.ruralz.io",
          storage: "v1beta1",
          webhook: "edge/edge-control-webhook",
          status: "other",
        },
        {
          name: "plugins.ruralz.io",
          versions: ["v1alpha1"],
          storage: "v1alpha1",
          status: "single",
        },
      ],
    });
    expect(rowsOf(await tableOf("CustomResourceDefinitions"))).toEqual([
      [
        "routes.ruralz.io",
        "v1alpha1, v1beta1",
        "v1alpha1",
        "gateways/ruralz-control-webhook",
        "Working",
      ],
      [
        "policies.ruralz.io",
        "v1alpha1, v1beta1",
        "v1beta1",
        "edge/edge-control-webhook",
        "By another deployment",
      ],
      ["plugins.ruralz.io", "v1alpha1", "v1alpha1", "None", "Not needed"],
    ]);
    expect(notices()).toEqual([]);
    screen.getByRole("link", { name: "Sources", current: "page" });
  });

  test("whose webhook fails say why once, with the time on the browser's clock", async () => {
    const failing: CustomResource = {
      ...routes,
      status: "failing",
      message: `the API server does not read objects through the webhook of this deployment, which is named again after ${inMinutes(40)}`,
    };
    sources({ customResourceDefinitions: [failing, { ...failing, name: "policies.ruralz.io" }] });
    expect(rowsOf(await tableOf("CustomResourceDefinitions")).map((row) => row.at(-1))).toEqual([
      "Failing",
      "Failing",
    ]);
    expect(notices()).toEqual([
      `bad: Each definition: The API server does not read objects through the webhook of this deployment, which is named again after ${localText(Date.parse(inMinutes(40)))}.`,
    ]);
  });

  test("tell what there is to know or to do of those that it is about", async () => {
    const early: CustomResource = {
      name: "routes.ruralz.io",
      versions: ["v1alpha1", "v1beta1"],
      storage: "v1alpha1",
      status: "early",
      message: "it has the version v1beta1, which Ruralz Control serves after a finalize",
    };
    sources({
      customResourceDefinitions: [
        early,
        { ...early, status: "unnamed", name: "policies.ruralz.io", message: "no replica answers" },
        { ...early, name: "plugins.ruralz.io" },
        {
          ...routes,
          name: "upstreams.ruralz.io",
          webhook: "https://convert.shop.example",
          status: "foreign",
          message: "it names a webhook that is not of Ruralz Control",
        },
        {
          name: "consumers.ruralz.io",
          versions: [],
          status: "missing",
          message: "it is not installed",
        },
        {
          name: "clusters.ruralz.io",
          versions: [],
          status: "unread",
          message: "the API server answered 500 Internal Server Error",
        },
      ],
    });
    const rows = rowsOf(await tableOf("CustomResourceDefinitions"));
    expect(rows.map((row) => row.slice(-2))).toEqual([
      ["None", "Not served yet"],
      ["None", "No webhook"],
      ["None", "Not served yet"],
      ["https://convert.shop.example", "Not of Ruralz"],
      ["", "Not installed"],
      ["", "Not read"],
    ]);
    expect(notices()).toEqual([
      "warn: routes.ruralz.io, plugins.ruralz.io: It has the version v1beta1, which Ruralz Control serves after a finalize.",
      "warn: policies.ruralz.io: No replica answers.",
      "info: upstreams.ruralz.io: It names a webhook that is not of Ruralz Control.",
      "bad: consumers.ruralz.io: It is not installed.",
      "warn: clusters.ruralz.io: The API server answered 500 Internal Server Error.",
    ]);
  });

  test("are left out where Ruralz Control looks at none", async () => {
    sources({});
    await tableOf("Tracked branches");
    expect(screen.queryByRole("heading", { name: "CustomResourceDefinitions" })).toBeNull();
  });
});

test("without a leader there is nothing to read them from", async () => {
  const { server } = sources({});
  server.on("sources.list", () => refuse(503, "RZ-CP-004", "no leader"));
  await screen.findByText(/^No replica leads/);
  expect(within(screen.getByRole("main")).queryByRole("table")).toBeNull();
});
