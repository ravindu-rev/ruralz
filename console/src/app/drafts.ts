// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { Store } from "./store";

/** What a file holds: text, or its bytes in base64 where they are none. */
export type Content = { readonly text: string } | { readonly base64: string };

/** What an edit makes of one file. */
export interface Edit {
  /** The file at the commit the edit is made on, undefined where that has none. */
  readonly was: Content | undefined;
  /** The file after the edit, undefined where the edit deletes it. */
  readonly is: Content | undefined;
  /** Whether the branch changed the file since the edit began, so that the user has to choose. */
  readonly contested?: boolean;
}

/** An edit of an Environment's Bundle that is not submitted. */
export interface Draft {
  /** The commit of the tracked branch that it is made on. */
  readonly base: string;
  /** What it makes of each file that it changes, by path. */
  readonly edits: ReadonlyMap<string, Edit>;
}

/** The edits that one user has not submitted. */
export interface Held {
  readonly user: string;
  /** By Environment, each with a change of one file at least. */
  readonly drafts: ReadonlyMap<string, Draft>;
}

/**
 * The edits that the user has not submitted. Only the page's memory holds them: they outlast a
 * look at another screen and the end of the session, and signing out or the sign-in of another
 * user drops them. The browser asks before it closes a page that holds one.
 */
export class Drafts extends Store<Held> {
  constructor() {
    super({ user: "", drafts: new Map() });
  }

  /** Gives the page to a user, who sees nothing of what another one left. */
  readonly open = (user: string): void => {
    if (user !== this.getSnapshot().user) {
      this.#set(user, new Map());
    }
  };

  /** Keeps an edit in place of the last one of that Environment, or none that changes nothing. */
  readonly keep = (environment: string, draft: Draft): void => {
    const { user, drafts } = this.getSnapshot();
    const next = new Map(drafts);
    if (draft.edits.size === 0) {
      next.delete(environment);
    } else {
      next.set(environment, draft);
    }
    this.#set(user, next);
  };

  /** Forgets the edit of an Environment. */
  readonly drop = (environment: string): void => {
    this.keep(environment, { base: "", edits: new Map() });
  };

  /** Forgets every edit. */
  readonly clear = (): void => {
    this.#set(this.getSnapshot().user, new Map());
  };

  #set(user: string, drafts: ReadonlyMap<string, Draft>): void {
    if (drafts.size > 0) {
      window.addEventListener("beforeunload", ask);
    } else {
      window.removeEventListener("beforeunload", ask);
    }
    this.publish({ user, drafts });
  }
}

/** Has the browser ask whether to close the page. */
function ask(event: BeforeUnloadEvent): void {
  event.preventDefault();
}
