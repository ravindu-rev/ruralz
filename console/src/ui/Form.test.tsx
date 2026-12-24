// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { render, screen } from "@testing-library/react";
import { userEvent } from "@testing-library/user-event";
import { useState } from "react";
import { describe, expect, test, vi } from "vitest";
import {
  CheckField,
  Choices,
  FileField,
  Form,
  SelectField,
  TextAreaField,
  TextField,
} from "./Form";

/** A form of a name and a color, both required. */
function Example({ onSubmit }: { onSubmit: (values: string[]) => void }) {
  const [name, setName] = useState("");
  const [colors, setColors] = useState<ReadonlySet<string>>(new Set());
  return (
    <Form
      errors={{
        name: name === "" ? "Enter a name." : undefined,
        colors: colors.size === 0 ? "Choose a color." : undefined,
      }}
      onSubmit={() => {
        onSubmit([name, ...colors]);
      }}
    >
      <TextField name="name" label="Name" hint="Any name." value={name} onChange={setName} />
      <Choices
        name="colors"
        label="Colors"
        empty="There is no color."
        choices={[
          { value: "red", text: "Red", refusal: undefined },
          { value: "blue", text: "Blue", refusal: undefined },
          { value: "pink", text: "Pink", refusal: "Pink is sold out." },
        ]}
        chosen={colors}
        onChange={setColors}
      />
      <button type="submit">Send</button>
    </Form>
  );
}

describe("a form", () => {
  test("says nothing of what is wrong before the user submits it", () => {
    render(<Example onSubmit={vi.fn()} />);
    expect(screen.queryByText("Enter a name.")).toBeNull();
    const name = screen.getByRole("textbox", { name: "Name", description: "Any name." });
    expect(name.hasAttribute("aria-invalid")).toBe(false);
  });

  test("tells what is wrong beside each field and moves to the first of them", async () => {
    const user = userEvent.setup();
    const onSubmit = vi.fn();
    render(<Example onSubmit={onSubmit} />);
    await user.click(screen.getByRole("button", { name: "Send" }));
    const description = "Any name. Enter a name.";
    const name = screen.getByRole("textbox", { name: "Name", description });
    expect(onSubmit).not.toHaveBeenCalled();
    expect(document.activeElement).toBe(name);
    expect(name.getAttribute("aria-invalid")).toBe("true");
    await user.type(name, "Ada");
    expect(name.hasAttribute("aria-invalid")).toBe(false);
    await user.keyboard("{Enter}");
    expect(document.activeElement).toBe(
      screen.getByRole("group", { name: "Colors", description: "Choose a color." }),
    );
    await user.click(screen.getByLabelText("Blue"));
    await user.click(screen.getByLabelText("Red"));
    await user.click(screen.getByLabelText("Blue"));
    await user.click(screen.getByRole("button", { name: "Send" }));
    expect(onSubmit).toHaveBeenCalledExactlyOnceWith(["Ada", "red"]);
  });

  test("moves to the first wrong field on every try", async () => {
    const user = userEvent.setup();
    render(<Example onSubmit={vi.fn()} />);
    const send = screen.getByRole("button", { name: "Send" });
    await user.click(send);
    await user.click(send);
    expect(document.activeElement).toBe(screen.getByLabelText("Name"));
  });
});

test("a choice that cannot be made says why", () => {
  render(<Example onSubmit={vi.fn()} />);
  const why = { name: "Pink", description: "Pink is sold out." };
  expect(screen.getByRole<HTMLInputElement>("checkbox", why).disabled).toBe(true);
});

test("a choice from nothing says so", () => {
  const nothing = { choices: [], chosen: new Set<string>(), onChange: vi.fn() };
  render(<Choices name="colors" label="Colors" empty="There is no color." {...nothing} />);
  screen.getByText("There is no color.");
});

test("a text field offers its suggestions", () => {
  render(
    <TextField name="n" label="Name" value="" onChange={vi.fn()} suggestions={["Ada", "Bo"]} />,
  );
  const list = screen.getByRole<HTMLInputElement>("combobox", { name: "Name" }).list;
  expect([...(list?.options ?? [])].map(({ value }) => value)).toEqual(["Ada", "Bo"]);
});

test("a text area takes several lines, and spelling is for people's texts", async () => {
  const onChange = vi.fn();
  const { rerender } = render(
    <TextAreaField name="m" label="Message" value="" onChange={onChange} />,
  );
  const area = screen.getByRole<HTMLTextAreaElement>("textbox", { name: "Message" });
  expect([area.rows, area.getAttribute("spellcheck")]).toEqual([4, "true"]);
  await userEvent.click(area);
  await userEvent.paste("one\ntwo");
  expect(onChange).toHaveBeenCalledExactlyOnceWith("one\ntwo");
  rerender(<TextAreaField name="m" label="Message" value="" onChange={onChange} rows={9} code />);
  expect([area.rows, area.getAttribute("spellcheck"), area.className]).toEqual([
    9,
    "false",
    "code",
  ]);
});

test("a file field gives the file that is chosen", async () => {
  const onChange = vi.fn();
  render(<FileField name="f" label="Anchor set" accept=".json" onChange={onChange} />);
  const file = new File(["{}"], "set.json", { type: "application/json" });
  await userEvent.upload(screen.getByLabelText("Anchor set"), file);
  expect(onChange).toHaveBeenCalledExactlyOnceWith(file);
});

test("a select field gives the chosen value", async () => {
  const onChange = vi.fn();
  const options = [
    { value: "a", text: "Apple" },
    { value: "b", text: "Banana" },
  ];
  render(
    <SelectField name="fruit" label="Fruit" value="a" onChange={onChange} options={options} />,
  );
  await userEvent.selectOptions(screen.getByLabelText("Fruit"), "Banana");
  expect(onChange).toHaveBeenCalledExactlyOnceWith("b");
});

test("a check field gives its new state", async () => {
  const onChange = vi.fn();
  render(<CheckField label="Ready" checked={false} onChange={onChange} />);
  await userEvent.click(screen.getByLabelText("Ready"));
  expect(onChange).toHaveBeenCalledExactlyOnceWith(true);
});
