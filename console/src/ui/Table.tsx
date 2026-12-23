// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { Fragment, use, useId, useState, type ReactNode } from "react";
import { Button } from "./Button";
import { useMedia } from "./media";
import { RoomContext } from "./room";

/** One column of a table. */
export interface Column<T> {
  readonly name: string;
  readonly cell: (row: T) => ReactNode;
  /** Whether its values are numbers, which line up at the right. */
  readonly numeric?: boolean;
  /** Whether it names the row, one column of each table. */
  readonly names?: boolean;
}

interface TableProps<T> {
  /** What the table lists, for assistive technology. */
  readonly caption: string;
  readonly columns: readonly Column<T>[];
  readonly rows: readonly T[];
  readonly rowKey: (row: T) => string;
  /** What to say instead of a table without rows. */
  readonly empty: ReactNode;
  /** The rest of a row, shown under it on request. */
  readonly details?: (row: T) => ReactNode;
  /** Names a row for its button that opens the details. */
  readonly rowName?: (row: T) => string;
  /** The buttons that act on a row. */
  readonly actions?: (row: T) => ReactNode;
  /** The narrowest window that holds its columns, in rem. */
  readonly room?: number;
}

/**
 * A table of rows. A window or a dialog too narrow for its columns shows each row as a block with
 * the column names before the values, which the explicit roles keep a table for assistive
 * technology.
 */
export function Table<T>({
  caption,
  columns,
  rows,
  rowKey,
  empty,
  details,
  rowName = rowKey,
  actions,
  room = 52,
}: TableProps<T>) {
  const id = useId();
  const [open, setOpen] = useState<ReadonlySet<string>>(new Set());
  const narrow = useMedia(`(width < ${room}rem)`);
  const stacked = use(RoomContext) < room || narrow;
  if (rows.length === 0) {
    return <p className="empty">{empty}</p>;
  }
  const toggle = (key: string) => {
    const next = new Set(open);
    if (!next.delete(key)) {
      next.add(key);
    }
    setOpen(next);
  };
  const width = columns.length + (details === undefined ? 0 : 1) + (actions === undefined ? 0 : 1);
  return (
    <table className={stacked ? "table stacked" : "table"} role="table">
      <caption>{caption}</caption>
      <thead role="rowgroup">
        <tr role="row">
          {columns.map((column) => (
            <th
              key={column.name}
              scope="col"
              role="columnheader"
              className={column.numeric === true ? "numeric" : undefined}
            >
              {column.name}
            </th>
          ))}
          {details !== undefined && (
            <th scope="col" role="columnheader">
              <span className="hidden">Details</span>
            </th>
          )}
          {actions !== undefined && (
            <th scope="col" role="columnheader">
              <span className="hidden">Actions</span>
            </th>
          )}
        </tr>
      </thead>
      <tbody role="rowgroup">
        {rows.map((row) => {
          const key = rowKey(row);
          const shown = open.has(key);
          return (
            <Fragment key={key}>
              <tr role="row" className={shown ? "open" : undefined}>
                {columns.map((column) => {
                  const className = column.numeric === true ? "numeric" : undefined;
                  return column.names === true ? (
                    <th
                      key={column.name}
                      scope="row"
                      role="rowheader"
                      data-name={column.name}
                      className={className}
                    >
                      {column.cell(row)}
                    </th>
                  ) : (
                    <td key={column.name} role="cell" data-name={column.name} className={className}>
                      {column.cell(row)}
                    </td>
                  );
                })}
                {details !== undefined && (
                  <td role="cell" className="actions">
                    <button
                      type="button"
                      className="button quiet"
                      aria-label={`Details of ${rowName(row)}`}
                      aria-expanded={shown}
                      aria-controls={shown ? `${id}-${key}` : undefined}
                      onClick={() => {
                        toggle(key);
                      }}
                    >
                      Details
                    </button>
                  </td>
                )}
                {actions !== undefined && (
                  <td role="cell" className="actions">
                    {actions(row)}
                  </td>
                )}
              </tr>
              {details !== undefined && shown && (
                <tr role="row" id={`${id}-${key}`} className="details">
                  <td role="cell" colSpan={width}>
                    {details(row)}
                  </td>
                </tr>
              )}
            </Fragment>
          );
        })}
      </tbody>
    </table>
  );
}

/** How many rows a list that arrived whole shows at once, and more on each request. */
export const rowsAtOnce = 100;

/** Returns the first rows of a list and what shows more of them, so many at once. */
export function useMore<T>(
  rows: readonly T[],
  atOnce = rowsAtOnce,
): { shown: readonly T[]; more: ReactNode } {
  const [count, setCount] = useState(atOnce);
  const left = rows.length - count;
  return {
    shown: rows.slice(0, count),
    more: left > 0 && (
      <More
        text={`Showing ${count} of ${rows.length}.`}
        onMore={() => {
          setCount(count + atOnce);
        }}
      />
    ),
  };
}

interface MoreProps {
  readonly text?: string;
  readonly busy?: boolean;
  readonly onMore: () => void;
}

/** The line under a table that has more rows. */
export function More({ text, busy = false, onMore }: MoreProps) {
  return (
    <p className="more">
      {text}{" "}
      <Button busy={busy} onClick={onMore}>
        Show more
      </Button>
    </p>
  );
}
