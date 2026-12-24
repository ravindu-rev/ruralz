// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { screen } from "@testing-library/react";
import { expect, test } from "vitest";
import { renderWith } from "../test/render";
import { given, oneOf, useQuery } from "./query";

test("what selects a list is in the address and stays there", async () => {
  function Example() {
    const { values, change } = useQuery(["environment", "state"]);
    return (
      <button
        type="button"
        onClick={() => {
          change({ state: values.state === "" ? "queued" : "" });
        }}
      >
        {JSON.stringify(values)}
      </button>
    );
  }
  window.history.replaceState(null, "", "/console/environments/promotions?environment=prod&x=1");
  const before = window.history.length;
  const { user } = renderWith(<Example />);
  await user.click(screen.getByRole("button", { name: '{"environment":"prod","state":""}' }));
  await user.click(
    await screen.findByRole("button", { name: '{"environment":"prod","state":"queued"}' }),
  );
  await screen.findByRole("button", { name: '{"environment":"prod","state":""}' });
  expect(window.location.href).toMatch(/\/console\/environments\/promotions\?environment=prod$/);
  expect(window.history.length).toBe(before);
});

test("an operation gets only the values that are given and known", () => {
  expect(given({ environment: "", state: undefined, cluster: "eu" })).toEqual({ cluster: "eu" });
  expect(oneOf("queued", ["queued", "running"])).toBe("queued");
  expect(oneOf("lost", ["queued", "running"])).toBeUndefined();
});
