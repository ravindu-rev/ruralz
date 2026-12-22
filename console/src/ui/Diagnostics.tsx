// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { pathText, printable } from "../api/path";
import type { Diagnostic } from "../api/schema.gen";
import { Badge } from "./Badge";
import { Button } from "./Button";
import { useMore } from "./Table";

/** Where in the files of a Bundle something is. */
export interface Place {
  readonly file: string;
  readonly line?: number;
  readonly column?: number;
}

/** Returns a place as compilers write it, such as routes/orders.yaml:12:5. */
export function placeText({ file, line, column }: Place): string {
  return printable([file, line, column].filter((part) => part !== undefined).join(":"));
}

interface DiagnosticsProps {
  readonly items: readonly Diagnostic[];
  /** Goes to a place in the files, where the user has them at hand. */
  readonly onOpen?: (place: Place) => void;
}

/** The findings about a Bundle or a definition, each with its place, its field and what helps. */
export function Diagnostics({ items, onOpen }: DiagnosticsProps) {
  const { shown, more } = useMore(items);
  return (
    <>
      <ul className="diagnostics">
        {shown.map((item, index) => (
          <li key={index}>
            <Finding item={item} onOpen={onOpen} />
          </li>
        ))}
      </ul>
      {more}
    </>
  );
}

interface FindingProps {
  readonly item: Diagnostic;
  readonly onOpen: ((place: Place) => void) | undefined;
}

function Finding({ item, onOpen }: FindingProps) {
  const { code, severity, resource, path = [], message, hint, related = [], environment } = item;
  return (
    <>
      <p className="finding">
        {severity === "error" ? (
          <Badge tone="bad">Error</Badge>
        ) : (
          <Badge tone="warn">Warning</Badge>
        )}{" "}
        <code>{code}</code> <Placed at={item} onOpen={onOpen} />{" "}
        {resource !== undefined && (
          <span>
            {resource.kind} {printable(resource.name)}
          </span>
        )}{" "}
        {path.length > 0 && <code>{pathText(path)}</code>}{" "}
        {environment !== undefined && <span>in Environment {environment}</span>}
      </p>
      <p>{printable(message)}</p>
      {hint !== undefined && <p className="hint">{printable(hint)}</p>}
      {related.map((other, index) => (
        <p key={index} className="hint">
          {printable(other.message ?? "See")} <Placed at={other} onOpen={onOpen} />
        </p>
      ))}
    </>
  );
}

interface PlacedProps {
  readonly at: Partial<Place>;
  readonly onOpen: ((place: Place) => void) | undefined;
}

/** A place in the files, which can be gone to where there is something to go to. */
function Placed({ at: { file, line, column }, onOpen }: PlacedProps) {
  if (file === undefined) {
    return null;
  }
  const place: Place = {
    file,
    ...(line !== undefined && { line }),
    ...(column !== undefined && { column }),
  };
  const text = <code>{placeText(place)}</code>;
  return onOpen === undefined ? (
    text
  ) : (
    <Button
      look="quiet"
      label={`Go to ${placeText(place)}`}
      onClick={() => {
        onOpen(place);
      }}
    >
      {text}
    </Button>
  );
}
