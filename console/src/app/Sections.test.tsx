// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { screen, within } from "@testing-library/react";
import { expect, test } from "vitest";
import { global } from "../test/data";
import { openConsole } from "../test/render";
import { FakeServer } from "../test/server";
import type { Screen } from "./screen";
import { Sections } from "./Sections";

const parts: readonly Screen[] = [
  { path: "secret", title: "Secret", reads: ["backup.list"], Component: () => "the secret part" },
  { path: "open", title: "Open", reads: ["replicas.health"], Component: () => "the open part" },
  {
    path: "plain",
    title: "Plain",
    reads: ["trust.get"],
    Component: ({ rest }) => `plain ${rest.join(",")}`,
  },
];

const shown: readonly Screen[] = [
  {
    path: "many",
    title: "Many",
    reads: [],
    Component: ({ rest }) => <Sections title="Many" path="many" sections={parts} rest={rest} />,
  },
];

function open(path: string) {
  return openConsole(path, new FakeServer().signIn("vic", [global("viewer")]), shown);
}

test("shows the first part that the user may see, and leaves the refused ones out", async () => {
  open("/many");
  await screen.findByText("the open part");
  expect(
    screen.getAllByRole("link", { name: /Open|Plain|Secret/ }).map((link) => link.textContent),
  ).toEqual(["Open", "Plain"]);
});

test("gives a part the rest of the address", async () => {
  open("/many/plain/a/b");
  await screen.findByText("plain a,b");
});

test("says which role a part needs that the user may not see", async () => {
  open("/many/secret");
  await screen.findByText(
    "Needs the admin role, bound globally. An admin binds roles under Access.",
  );
  expect(screen.queryByText("the secret part")).toBeNull();
});

test("leads back from a part that does not exist", async () => {
  const { user } = open("/many/none");
  await screen.findByText(/^Many has no such part\./);
  await user.click(within(screen.getByRole("main")).getByRole("link", { name: "Many" }));
  await screen.findByText("the open part");
});
