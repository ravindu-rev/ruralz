// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { render, screen } from "@testing-library/react";
import { describe, expect, test } from "vitest";
import type { Source } from "../api/schema.gen";
import { digestOf, omit, sourceOf } from "../test/fleet";
import { factsOf, renderWith, textOf } from "../test/render";
import { Facts } from "../ui/Facts";
import { SourceName, sourceFacts, sourceText } from "./source";

const git = sourceOf();
const push: Source = {
  kind: "push",
  name: "ci",
  ref: digestOf("c"),
  time: "2026-12-22T13:00:00Z",
  authors: [{ user: "ci", verified: true }],
};
const crd: Source = {
  kind: "crd",
  name: "shop",
  ref: digestOf("d"),
  time: "2026-12-22T13:00:00Z",
  authors: [{ name: "kubectl" }, { name: "helm" }],
};

test.each<[string, Source, string]>([
  ["a commit", git, "Commit 0123456789ab Raise the timeout"],
  ["a commit without a title", omit(git, "subject"), "Commit 0123456789ab"],
  [
    "a title that hides something",
    sourceOf({ subject: "Fix \u202etuo" }),
    "Commit 0123456789ab Fix \\u202etuo",
  ],
  ["a push", push, "Push cccccccccccc by ci"],
  ["Kubernetes objects", crd, "Kubernetes objects dddddddddddd of namespace shop"],
  [
    "Kubernetes objects that define Environments and Clusters",
    { ...crd, name: "" },
    "Kubernetes objects dddddddddddd of the kinds Environment and Cluster",
  ],
])("%s has one line, as plain text too", (_, source, want) => {
  const { container } = render(<SourceName source={source} />);
  expect(textOf(container)).toBe(want);
  expect(container.firstElementChild?.getAttribute("title")).toBe(source.ref);
  expect(sourceText(source)).toBe(want);
});

describe("what there is to tell", () => {
  /** Returns the facts of a source by name. */
  function toldOf(source: Source): Record<string, string> {
    renderWith(<Facts facts={sourceFacts(source)} />);
    return factsOf();
  }

  test("of a commit is its repository, directory and authors", () => {
    expect(toldOf(git)).toEqual({
      Source: "Commit 0123456789ab Raise the timeout Copy",
      Repository: "https://git.shop.example/bundle.git",
      Directory: "prod",
      "Time of the change": "2026-12-22 13:00:00 1 h ago",
      Authors: "ana Verified",
    });
    screen.getByRole("button", { name: "Copy the commit ID" });
  });

  test("of Kubernetes objects are the field managers, which nobody verifies", () => {
    const facts = toldOf(crd);
    expect(facts["Authors"]).toBe(
      "field manager kubectl Not verifiedfield manager helm Not verified",
    );
    expect(Object.keys(facts)).toEqual(["Source", "Time of the change", "Authors"]);
    screen.getByRole("button", { name: "Copy the source's digest" });
  });

  test("of an author no user is tied to is what the source calls them", () => {
    const authors = [
      { name: "Bo", email: "bo@shop.example" },
      { email: "ed@shop.example" },
      { name: "Flo\u200b" },
      {},
    ];
    renderWith(<Facts facts={sourceFacts(sourceOf({ authors }))} />);
    expect(screen.getAllByRole("listitem").map(textOf)).toEqual([
      "Bo <bo@shop.example> Not verified",
      "<ed@shop.example> Not verified",
      "Flo\\u200b Not verified",
      "unknown Not verified",
    ]);
  });

  test("says when no author is named", () => {
    expect(toldOf(omit(git, "authors"))["Authors"]).toBe("None named");
  });
});
