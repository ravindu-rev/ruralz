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

/** Returns what goes to a place in the files, undefined for one that the user has not at hand. */
export type Opener = (place: Place) => (() => void) | undefined;

interface DiagnosticsProps {
  readonly items: readonly Diagnostic[];
  readonly opener?: Opener;
}

/** The findings about a Bundle or a definition, each with its place, its field and what helps. */
export function Diagnostics({ items, opener }: DiagnosticsProps) {
  const { shown, more } = useMore(items);
  return (
    <>
      <ul className="diagnostics">
        {shown.map((item, index) => (
          <li key={index}>
            <Finding item={item} opener={opener} />
          </li>
        ))}
      </ul>
      {more}
    </>
  );
}

interface FindingProps {
  readonly item: Diagnostic;
  readonly opener: Opener | undefined;
}

function Finding({ item, opener }: FindingProps) {
  const { code, severity, resource, path = [], message, hint, related = [], environment } = item;
  return (
    <>
      <p className="finding">
        {severity === "error" ? (
          <Badge tone="bad">Error</Badge>
        ) : (
          <Badge tone="warn">Warning</Badge>
        )}{" "}
        <code>{code}</code> <Placed at={item} opener={opener} />{" "}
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
          {printable(other.message ?? "See")} <Placed at={other} opener={opener} />
        </p>
      ))}
    </>
  );
}

interface PlacedProps {
  readonly at: Partial<Place>;
  readonly opener: Opener | undefined;
}

/** A place in the files, which can be gone to where the user has the file at hand. */
function Placed({ at: { file, line, column }, opener }: PlacedProps) {
  if (file === undefined) {
    return null;
  }
  const place: Place = {
    file,
    ...(line !== undefined && { line }),
    ...(column !== undefined && { column }),
  };
  const text = <code>{placeText(place)}</code>;
  const open = opener?.(place);
  return open === undefined ? (
    text
  ) : (
    <Button look="quiet" label={`Go to ${placeText(place)}`} onClick={open}>
      {text}
    </Button>
  );
}
