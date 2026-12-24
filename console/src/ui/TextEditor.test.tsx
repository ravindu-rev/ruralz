// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { render, screen } from "@testing-library/react";
import { userEvent } from "@testing-library/user-event";
import { useState } from "react";
import { describe, expect, test } from "vitest";
import { TextEditor, offsetOf, positionOf, type Position } from "./TextEditor";

const text = "kind: Route\n  name: a\u{1f600}b\n";

test.each<[string, Position, number, Position]>([
  ["the first character", { line: 1, column: 1 }, 0, { line: 1, column: 1 }],
  ["one of another line", { line: 2, column: 3 }, 14, { line: 2, column: 3 }],
  ["one after a character of two units", { line: 2, column: 11 }, 23, { line: 2, column: 11 }],
  ["one past the end of its line", { line: 1, column: 99 }, 11, { line: 1, column: 12 }],
  ["one past the last line", { line: 9, column: 2 }, text.length, { line: 3, column: 1 }],
  ["one before the first", { line: 1, column: 0 }, 0, { line: 1, column: 1 }],
])("a place at %s has an offset and back", (_, place, offset, back) => {
  expect(offsetOf(text, place)).toBe(offset);
  expect(positionOf(text, offset)).toEqual(back);
});

function Edited({ at }: { at?: Position }) {
  const [value, setValue] = useState("one\ntwo\nthree");
  return <TextEditor name="a.yaml" value={value} onChange={setValue} at={at} />;
}

describe("the text editor", () => {
  test("is as large as its text, with room for a short one, and numbers the lines", async () => {
    const user = userEvent.setup();
    render(<Edited />);
    const field = screen.getByRole<HTMLTextAreaElement>("textbox", { name: "Text of a.yaml" });
    expect([field.rows, field.cols]).toEqual([12, 6]);
    expect(document.querySelector("pre")?.textContent).toBe("1\n2\n3\n");
    await user.click(field);
    await user.keyboard("{Control>}a{/Control}{Delete}");
    await user.keyboard("x{Enter}".repeat(14));
    expect(field.value).toBe("x\n".repeat(14));
    expect(field.rows).toBe(15);
  });

  test("tells where the cursor is and marks its line", async () => {
    const user = userEvent.setup();
    render(<Edited />);
    const field = screen.getByRole<HTMLTextAreaElement>("textbox");
    await user.type(field, "!", { initialSelectionStart: 5, initialSelectionEnd: 5 });
    screen.getByText("Line 2 of 3, column 3");
    expect(document.querySelector("pre strong")?.textContent).toBe("2\n");
  });

  test("puts the cursor where it is asked to and says when it did", () => {
    let placed = 0;
    const { rerender } = render(
      <TextEditor
        name="a.yaml"
        value={"one\ntwo\nthree"}
        onChange={() => undefined}
        at={{ line: 3, column: 4 }}
        onPlaced={() => {
          placed += 1;
        }}
      />,
    );
    const field = screen.getByRole<HTMLTextAreaElement>("textbox");
    expect(document.activeElement).toBe(field);
    expect(field.selectionStart).toBe(11);
    screen.getByText("Line 3 of 3, column 4");
    expect(placed).toBe(1);
    field.blur();
    rerender(<TextEditor name="a.yaml" value={"one\ntwo\nthree"} onChange={() => undefined} />);
    expect(document.activeElement).toBe(document.body);
  });
});
