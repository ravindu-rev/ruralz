// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { render, screen } from "@testing-library/react";
import { userEvent } from "@testing-library/user-event";
import { useState } from "react";
import { describe, expect, test, vi } from "vitest";
import { Confirm } from "./Confirm";
import { Dialog } from "./Dialog";

describe("a dialog", () => {
  function Example({ busy = false }: { busy?: boolean }) {
    const [open, setOpen] = useState(false);
    return (
      <>
        <button
          type="button"
          onClick={() => {
            setOpen(true);
          }}
        >
          Open
        </button>
        {open && (
          <Dialog
            title="Question"
            busy={busy}
            onClose={() => {
              setOpen(false);
            }}
          >
            <button type="button">Answer</button>
          </Dialog>
        )}
      </>
    );
  }

  test("is modal, holds the focus and gives it back on Escape", async () => {
    const user = userEvent.setup();
    const showModal = vi.spyOn(HTMLDialogElement.prototype, "showModal");
    render(<Example />);
    await user.click(screen.getByRole("button", { name: "Open" }));
    expect(showModal).toHaveBeenCalledTimes(1);
    screen.getByRole("dialog", { name: "Question" });
    expect(document.activeElement).toBe(screen.getByRole("button", { name: "Answer" }));
    await user.keyboard("{Escape}");
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(document.activeElement).toBe(screen.getByRole("button", { name: "Open" }));
  });

  test("closes when the browser closes it", async () => {
    const user = userEvent.setup();
    render(<Example />);
    await user.click(screen.getByRole("button", { name: "Open" }));
    screen.getByRole<HTMLDialogElement>("dialog").close();
    await vi.waitFor(() => {
      expect(screen.queryByRole("dialog")).toBeNull();
    });
  });

  test("stays while what it runs is not done", async () => {
    const user = userEvent.setup();
    render(<Example busy />);
    await user.click(screen.getByRole("button", { name: "Open" }));
    await user.keyboard("{Escape}");
    expect(screen.getByRole("dialog").getAttribute("closedby")).toBe("none");
  });
});

describe("a confirmation", () => {
  const props = { title: "Delete ann", action: "Delete", busy: false, error: undefined };

  test("runs at once without a phrase", async () => {
    const [onConfirm, onClose] = [vi.fn(), vi.fn()];
    render(
      <Confirm {...props} onConfirm={onConfirm} onClose={onClose}>
        <p>Ann goes.</p>
      </Confirm>,
    );
    screen.getByText("Ann goes.");
    await userEvent.click(screen.getByRole("button", { name: "Cancel" }));
    expect(onClose).toHaveBeenCalledTimes(1);
    expect(onConfirm).not.toHaveBeenCalled();
    await userEvent.click(screen.getByRole("button", { name: "Delete" }));
    expect(onConfirm).toHaveBeenCalledTimes(1);
  });

  test("with a phrase runs once it is typed", async () => {
    const user = userEvent.setup();
    const onConfirm = vi.fn();
    render(
      <Confirm {...props} phrase="ann" danger onConfirm={onConfirm} onClose={vi.fn()}>
        <p>Ann goes.</p>
      </Confirm>,
    );
    const phrase = screen.getByLabelText("Type ann to confirm");
    expect(document.activeElement).toBe(phrase);
    await user.type(phrase, "Ann{Enter}");
    screen.getByRole("textbox", { description: "Type ann exactly." });
    expect(onConfirm).not.toHaveBeenCalled();
    await user.clear(phrase);
    await user.type(phrase, " ann {Enter}");
    expect(onConfirm).toHaveBeenCalledTimes(1);
  });

  test("stays with why it failed", () => {
    render(
      <Confirm {...props} error={new Error("No leader.")} onConfirm={vi.fn()} onClose={vi.fn()}>
        <p>Ann goes.</p>
      </Confirm>,
    );
    expect(screen.getByRole("alert").textContent).toBe("No leader.");
  });
});
