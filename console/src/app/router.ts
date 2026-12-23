// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { Store } from "./store";

/** The path Ruralz Control serves the Console at. */
export const base = "/console";

/** Where the Console is, without base. */
export interface Location {
  /** The decoded path segments: none on Overview, ["access", "users"] at /access/users. */
  readonly segments: readonly string[];
  /** The query string, with its question mark, or empty. */
  readonly search: string;
}

/** How to move to another place. */
export interface NavigateOptions {
  /** Replaces the current history entry rather than adding one. */
  readonly replace?: boolean;
}

/**
 * The Console's router over the browser's History API: a screen's place, and its filters in the
 * query string, are the URL, so a link, a reload and the browser's Back button keep them.
 */
export class Router extends Store<Location> {
  constructor() {
    super(read());
  }

  /** Moves to a path without base, such as /audit?action=user.changed. */
  readonly navigate = (to: string, options: NavigateOptions = {}): void => {
    if (options.replace === true) {
      window.history.replaceState(null, "", hrefOf(to));
    } else {
      window.history.pushState(null, "", hrefOf(to));
    }
    this.publish(read());
  };

  protected override started(): void {
    window.addEventListener("popstate", this.#popped);
  }

  protected override stopped(): void {
    window.removeEventListener("popstate", this.#popped);
  }

  readonly #popped = (): void => {
    this.publish(read());
  };
}

/** Returns the href of a path without base. */
export function hrefOf(to: string): string {
  return base + to;
}

/** Returns a path from its segments and its query values, leaving empty ones out. */
export function pathOf(
  segments: readonly string[],
  query: Readonly<Record<string, string>> = {},
): string {
  const params = new URLSearchParams();
  for (const [key, value] of Object.entries(query)) {
    if (value !== "") {
      params.set(key, value);
    }
  }
  const text = params.toString();
  return `/${segments.map(encodeURIComponent).join("/")}${text === "" ? "" : `?${text}`}`;
}

/** Reads the browser's location. */
function read(): Location {
  const { pathname, search } = window.location;
  const path = pathname.startsWith(`${base}/`) ? pathname.slice(base.length + 1) : "";
  return { segments: path.split("/").filter(Boolean).map(decode), search };
}

/** Decodes a path segment, keeping one that is badly encoded as it is. */
function decode(segment: string): string {
  try {
    return decodeURIComponent(segment);
  } catch {
    return segment;
  }
}
