// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useMemo } from "react";
import { printableLines } from "../api/path";
import { countText } from "./count";
import { diffLines, hunksOf, type Line } from "./lines";
import { useMore } from "./Table";

/** Says, as a line of its own, that a text does not end its last one, as git does. */
const unended = "\\ No newline at the end of the file";

/** The signs before the lines, and what assistive technology reads in place of each. */
const signs: Readonly<Record<Line["kind"], readonly [sign: string, word: string]>> = {
  same: [" ", ""],
  removed: ["-", "Removed"],
  added: ["+", "Added"],
};

/** Returns the lines of a file, none for one that is empty or not there. */
function linesOf(text: string): readonly string[] {
  if (text === "") {
    return [];
  }
  const lines = printableLines(text);
  return text.endsWith("\n") ? lines.slice(0, -1) : [...lines, unended];
}

interface LineDiffProps {
  /** What the texts are of, such as a file's path. */
  readonly name: string;
  readonly before: string;
  readonly after: string;
}

/** The lines that differ between two texts, with those around them and the numbers of each. */
export function LineDiff({ name, before, after }: LineDiffProps) {
  const rows = useMemo(
    () =>
      hunksOf(diffLines(linesOf(before), linesOf(after))).flatMap((hunk): (Line | number)[] =>
        "left" in hunk ? [hunk.left] : [...hunk.lines],
      ),
    [before, after],
  );
  const { shown, more } = useMore(rows);
  return (
    <>
      <table className="line-diff">
        <caption className="hidden">Changes of {name}</caption>
        <thead className="hidden">
          <tr>
            <th scope="col">Line before</th>
            <th scope="col">Line after</th>
            <th scope="col">Text</th>
          </tr>
        </thead>
        <tbody>
          {shown.map((row, index) =>
            typeof row === "number" ? (
              <tr key={index} className="left">
                <td colSpan={3}>{countText(row, "line")} without a change</td>
              </tr>
            ) : (
              <Row key={index} line={row} />
            ),
          )}
        </tbody>
      </table>
      {more}
    </>
  );
}

function Row({ line: { kind, text, before, after } }: { line: Line }) {
  const [sign, word] = signs[kind];
  return (
    <tr className={kind}>
      <td className="numeric">{before}</td>
      <td className="numeric">{after}</td>
      <td>
        <span aria-hidden="true">{sign} </span>
        {word !== "" && <span className="hidden">{word} </span>}
        <code>{text}</code>
      </td>
    </tr>
  );
}
