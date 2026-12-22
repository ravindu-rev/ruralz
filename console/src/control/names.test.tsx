// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { cleanup, screen } from "@testing-library/react";
import { expect, test } from "vitest";
import type { Grant } from "../api/schema.gen";
import { global } from "../test/data";
import { digestOf, inCluster, inEnvironment } from "../test/fleet";
import { renderWith } from "../test/render";
import { FakeServer } from "../test/server";
import {
  ClusterName,
  EnvironmentName,
  NodeName,
  PromotionName,
  RevisionName,
  RolloutName,
} from "./names";
import { toComparison, toEditor, toPromotions, toRevisions, toRollouts } from "./places";

const id = "01J9ZK3M7Q8R2T4V6X8Y0A1B2C";

/** Returns where the names of prod's things lead for a user with a grant, by their texts. */
function linksFor(grant: Grant): Record<string, string | null> {
  renderWith(
    <ul>
      <li>
        <EnvironmentName name="prod" />
      </li>
      <li>
        <ClusterName name="prod-eu" environment="prod" />
      </li>
      <li>
        <RolloutName id={`${id}-r`} environment="prod" cluster="prod-eu" />
      </li>
      <li>
        <NodeName id={`${id}-n`} environment="prod" cluster="prod-eu" />
      </li>
      <li>
        <PromotionName id={`${id}-p`} environment="prod" />
      </li>
      <li>
        <PromotionName id={`${id}-d`} />
      </li>
      <li>
        <RevisionName digest={digestOf("a")} environment="prod" />
      </li>
      <li>
        <RevisionName digest={digestOf("b")} />
      </li>
    </ul>,
    new FakeServer().signIn("ann", [grant]),
  );
  const links = Object.fromEntries(
    screen.queryAllByRole("link").map((link) => [link.textContent, link.getAttribute("href")]),
  );
  // Each name is there, whether it leads anywhere or not.
  const ids = ["r", "n", "p", "d"].map((kind) => `${id}-${kind}`);
  for (const text of ["prod", "prod-eu", ...ids, "rev-aaaaaaaaaaaa"]) {
    screen.getByText(text);
  }
  cleanup();
  return links;
}

test("names lead to their screens for a user who may read them", () => {
  expect(linksFor(global("viewer"))).toEqual({
    prod: "/console/environments/chain/prod",
    "prod-eu": "/console/clusters/prod-eu",
    [`${id}-r`]: `/console/rollouts/${id}-r`,
    [`${id}-n`]: `/console/nodes/${id}-n`,
    [`${id}-p`]: `/console/environments/promotions/${id}-p`,
    [`${id}-d`]: `/console/environments/promotions/${id}-d`,
    "rev-aaaaaaaaaaaa": `/console/revisions/${encodeURIComponent(digestOf("a"))}?environment=prod`,
  });
});

test("names are only texts where the roles of the user end", () => {
  // A role on the Cluster does not reach the Environment around it, nor its Revisions.
  expect(Object.keys(linksFor(inCluster("viewer", "prod-eu"))).sort()).toEqual([
    `${id}-d`,
    `${id}-n`,
    `${id}-r`,
    "prod-eu",
  ]);
  expect(Object.keys(linksFor(inEnvironment("viewer", "staging")))).toEqual([`${id}-d`]);
  expect(linksFor(global("admin"))).toMatchObject({ prod: "/console/environments/chain/prod" });
  expect(linksFor(global("auditor"))).toEqual({});
});

test("a short name stays on one line, and a long one may break", () => {
  const long = "edge-of-the-shop-in-eu-west-1";
  renderWith(
    <>
      <ClusterName name="prod-eu" environment="prod" />
      <EnvironmentName name="prod" />
      <ClusterName name={long} environment="prod" />
    </>,
    new FakeServer().signIn("ann", [global("viewer")]),
  );
  expect(screen.getByText("prod-eu").className).toBe("whole");
  expect(screen.getByText("prod").className).toBe("whole");
  expect(screen.getByText(long)).toBe(screen.getByRole("link", { name: long }));
});

test("a Revision's full digest is there to copy", async () => {
  const { user } = renderWith(<RevisionName digest={digestOf("a")} />);
  await user.click(screen.getByRole("button", { name: "Copy the digest of rev-aaaaaaaaaaaa" }));
  expect(await navigator.clipboard.readText()).toBe(digestOf("a"));
});

test("addresses keep what selects a list", () => {
  expect(toRollouts({ cluster: "prod-eu", state: "" })).toBe("/rollouts?cluster=prod-eu");
  expect(toPromotions({ state: "queued" })).toBe("/environments/promotions?state=queued");
  expect(toRevisions("prod")).toBe("/revisions?environment=prod");
  expect(toEditor("prod")).toBe("/editor/prod");
  expect(toEditor("prod", "routes/a b.yaml")).toBe("/editor/prod?file=routes%2Fa+b.yaml");
  expect(
    toComparison({
      from: "sha256:1",
      fromEnvironment: "staging",
      to: "sha256:2",
      environment: "prod",
    }),
  ).toBe(
    "/revisions/compare?from=sha256%3A1&fromEnvironment=staging&to=sha256%3A2&environment=prod",
  );
});
