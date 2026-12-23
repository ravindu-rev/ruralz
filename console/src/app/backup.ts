// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { isWholeBackup } from "../api/backup";
import type { Client } from "../api/client";
import { asError } from "../api/errors";
import { save } from "../ui/save";
import type { Notices } from "./notices";
import { Store } from "./store";

/** The longest that a backup under way stays silent, in milliseconds (target). */
export const silence = 5 * 60_000;

/** What became of the last backup that this page took. */
export interface BackupState {
  /** How many bytes of it arrived, while it is under way. */
  readonly received?: number;
  /** The file that the browser saved. */
  readonly saved?: { readonly name: string; readonly size: number };
  /** Why there is none. */
  readonly error?: Error;
}

/**
 * The backup that this page takes, one at a time. It goes on while the user looks at other screens,
 * where a notice tells how it ended, and the browser asks before it closes the page meanwhile.
 */
export class Backup extends Store<BackupState> {
  readonly #client: Client;
  readonly #notices: Notices;

  constructor(client: Client, notices: Notices) {
    super({});
    this.#client = client;
    this.#notices = notices;
  }

  /** Takes a backup unless one is under way, and calls done once the browser saves it. */
  readonly start = (done: () => void): void => {
    if (this.getSnapshot().received === undefined) {
      void this.#take(done);
    }
  };

  async #take(done: () => void): Promise<void> {
    this.publish({ received: 0 });
    window.addEventListener("beforeunload", ask);
    try {
      const saved = await this.#download();
      this.publish({ saved });
      if (!this.shown) {
        this.#notices.done(`Backup ${saved.name} is saved.`);
      }
      done();
    } catch (thrown) {
      const error = asError(thrown);
      this.publish({ error });
      if (!this.shown) {
        this.#notices.failed(`The backup failed. ${error.message}`);
      }
    } finally {
      window.removeEventListener("beforeunload", ask);
    }
  }

  async #download(): Promise<{ name: string; size: number }> {
    const { content, name } = await this.#client.download(
      "backup.create",
      {},
      {
        timeout: silence,
        onProgress: (received) => {
          this.publish({ received });
        },
      },
    );
    if (!(await isWholeBackup(content))) {
      throw new Error("What arrived is no whole backup, so nothing was saved. Take another one.");
    }
    save(content, name);
    return { name, size: content.size };
  }
}

/** Has the browser ask whether to close the page. */
function ask(event: BeforeUnloadEvent): void {
  event.preventDefault();
}
