// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { act, render, screen, within } from "@testing-library/react";
import { userEvent } from "@testing-library/user-event";
import { describe, expect, test, vi } from "vitest";
import { setWidth } from "../test/browser";
import { rowsOf } from "../test/render";
import { Dialog } from "./Dialog";
import { More, Table, rowsAtOnce, useMore } from "./Table";

interface Pet {
  readonly name: string;
  readonly age: number;
}

const pets: readonly Pet[] = [
  { name: "Ada", age: 3 },
  { name: "Bo", age: 12 },
];

const columns = [
  { name: "Name", names: true, cell: ({ name }: Pet) => name },
  { name: "Age", numeric: true, cell: ({ age }: Pet) => age },
];

const props = { caption: "Pets", columns, rowKey: ({ name }: Pet) => name, empty: "No pet." };

describe("a table", () => {
  test("has a caption, column headers and a header for each row", () => {
    render(<Table {...props} rows={pets} />);
    const table = screen.getByRole("table", { name: "Pets" });
    expect(
      within(table)
        .getAllByRole("columnheader")
        .map((one) => one.textContent),
    ).toEqual(["Name", "Age"]);
    expect(
      within(table)
        .getAllByRole("rowheader")
        .map((one) => one.textContent),
    ).toEqual(["Ada", "Bo"]);
    expect(rowsOf(table)).toEqual([
      ["Ada", "3"],
      ["Bo", "12"],
    ]);
  });

  test("without rows says so instead", () => {
    render(<Table {...props} rows={[]} />);
    expect(screen.queryByRole("table")).toBeNull();
    screen.getByText("No pet.");
  });

  test("shows and hides the details of a row under it", async () => {
    const user = userEvent.setup();
    render(
      <Table
        {...props}
        rows={pets}
        rowName={({ name }) => `pet ${name}`}
        details={({ name }) => `${name} sleeps.`}
      />,
    );
    const button = screen.getByRole("button", { name: "Details of pet Bo" });
    expect(button.getAttribute("aria-expanded")).toBe("false");
    await user.click(button);
    expect(button.getAttribute("aria-expanded")).toBe("true");
    const details = screen.getByText("Bo sleeps.").closest("tr");
    expect(details?.id).toBe(button.getAttribute("aria-controls"));
    expect(details?.previousElementSibling).toBe(button.closest("tr"));
    expect(screen.queryByText("Ada sleeps.")).toBeNull();
    await user.click(button);
    expect(screen.queryByText("Bo sleeps.")).toBeNull();
  });

  test("has a cell for the actions on a row", async () => {
    const feed = vi.fn();
    render(
      <Table
        {...props}
        rows={pets}
        actions={(pet) => (
          <button
            type="button"
            onClick={() => {
              feed(pet);
            }}
          >
            Feed {pet.name}
          </button>
        )}
      />,
    );
    await userEvent.click(screen.getByRole("button", { name: "Feed Ada" }));
    expect(feed).toHaveBeenCalledExactlyOnceWith(pets[0]);
  });

  test("names each value where the window is too narrow for the columns, still as a table", () => {
    render(<Table {...props} rows={pets} room={60} />);
    const table = screen.getByRole("table", { name: "Pets" });
    expect(table.className).toBe("table");
    act(() => {
      setWidth(59.9);
    });
    expect(table.className).toBe("table stacked");
    expect(within(table).getByRole("cell", { name: "12" }).dataset["name"]).toBe("Age");
    expect(within(table).getAllByRole("row")).toHaveLength(3);
    act(() => {
      setWidth(60);
    });
    expect(table.className).toBe("table");
  });

  test.each([
    ["a dialog", false, 44],
    ["a wide dialog", true, 58],
  ])("names each value in %s too narrow for the columns, in any window", (_, wide, room) => {
    setWidth(200);
    render(
      <Dialog title="Choose a pet" wide={wide} onClose={vi.fn()}>
        <Table {...props} rows={pets} caption="Too wide" room={room} />
        <Table {...props} rows={pets} caption="Fits" room={room - 1} />
      </Dialog>,
    );
    expect(screen.getByRole("table", { name: "Too wide" }).className).toBe("table stacked");
    expect(screen.getByRole("table", { name: "Fits" }).className).toBe("table");
  });
});

test("a long list shows its first rows, and more on each request", async () => {
  const many = Array.from({ length: 2 * rowsAtOnce + 50 }, (_, age) => ({ name: `p${age}`, age }));
  function List() {
    const { shown, more } = useMore(many);
    return (
      <>
        <Table {...props} rows={shown} />
        {more}
      </>
    );
  }
  render(<List />);
  const count = () => screen.getAllByRole("rowheader").length;
  expect(count()).toBe(100);
  screen.getByText(/^Showing 100 of 250\./);
  await userEvent.click(screen.getByRole("button", { name: "Show more" }));
  expect(count()).toBe(200);
  await userEvent.click(screen.getByRole("button", { name: "Show more" }));
  expect(count()).toBe(250);
  expect(screen.queryByRole("button", { name: "Show more" })).toBeNull();
});

test("the button for more rows does nothing while they are read", async () => {
  const onMore = vi.fn();
  render(<More text="There are older entries." busy onMore={onMore} />);
  await userEvent.click(screen.getByRole("button", { name: "Show more" }));
  expect(onMore).not.toHaveBeenCalled();
});
