// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { render, screen } from "@testing-library/react";
import { userEvent } from "@testing-library/user-event";
import { expect, test, vi } from "vitest";
import { Button } from "./Button";
import { CopyButton } from "./Copy";

test("a button does its action", async () => {
  const onClick = vi.fn();
  render(
    <Button label="Delete ann" onClick={onClick}>
      Delete
    </Button>,
  );
  await userEvent.click(screen.getByRole("button", { name: "Delete ann" }));
  expect(onClick).toHaveBeenCalledTimes(1);
});

test("a refused button says why, stays in the tab order and does nothing", async () => {
  const user = userEvent.setup();
  const [onClick, onSubmit] = [vi.fn(), vi.fn()];
  render(
    <form onSubmit={onSubmit}>
      <Button type="submit" refusal="Needs the admin role." onClick={onClick}>
        Create
      </Button>
    </form>,
  );
  const why = { name: "Create", description: "Needs the admin role." };
  const button = screen.getByRole("button", why);
  await user.tab();
  expect(document.activeElement).toBe(button);
  expect(button.getAttribute("aria-disabled")).toBe("true");
  await user.click(button);
  await user.keyboard("{Enter}");
  expect(onClick).not.toHaveBeenCalled();
  expect(onSubmit).not.toHaveBeenCalled();
});

test("Escape puts the reason away until the button is reached again", async () => {
  const user = userEvent.setup();
  const outside = vi.fn();
  window.addEventListener("keydown", outside);
  render(<Button refusal="Needs the admin role.">Create</Button>);
  const place = screen.getByRole("button").parentElement;
  await user.tab();
  expect(place?.dataset["dismissed"]).toBeUndefined();
  outside.mockClear();
  await user.keyboard("{Escape}");
  expect(place?.dataset["dismissed"]).toBe("true");
  expect(outside).not.toHaveBeenCalled();
  await user.tab();
  await user.tab({ shift: true });
  expect(place?.dataset["dismissed"]).toBeUndefined();
  window.removeEventListener("keydown", outside);
});

test("a busy button does nothing", async () => {
  const onClick = vi.fn();
  render(
    <Button busy onClick={onClick}>
      Save
    </Button>,
  );
  const button = screen.getByRole("button", { name: "Save" });
  await userEvent.click(button);
  expect(button.getAttribute("aria-busy")).toBe("true");
  expect(onClick).not.toHaveBeenCalled();
});

test("a copy button puts the text on the clipboard and says so", async () => {
  const user = userEvent.setup();
  render(<CopyButton text="sha256:1" what="the digest" />);
  await user.click(screen.getByRole("button", { name: "Copy the digest" }));
  await screen.findByText("Copied", { selector: "[role=status]" });
  await expect(navigator.clipboard.readText()).resolves.toBe("sha256:1");
});

test("a copy button that the browser refuses says what to do", async () => {
  const user = userEvent.setup();
  vi.spyOn(navigator.clipboard, "writeText").mockRejectedValue(new Error("denied"));
  render(<CopyButton text="sha256:1" what="the digest" />);
  await user.click(screen.getByRole("button", { name: "Copy the digest" }));
  await screen.findByText("Not copied: select the text instead", { selector: "[role=status]" });
});
