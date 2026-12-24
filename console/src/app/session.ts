// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Client } from "../api/client";
import { ProblemError } from "../api/errors";
import type { Principal, SessionRequest } from "../api/schema.gen";
import type { Activity } from "./activity";
import { Resource } from "./resource";
import { Store } from "./store";

/** Why a session is over. */
export type SignedOut = "signed-out" | "ended" | "idle";

/** Who uses the Console. */
export type SessionState =
  | {
      /** The browser holds a session's cookies and the Console reads whose they are. */
      readonly phase: "starting";
      /** Why that did not work yet. */
      readonly error: Error | undefined;
    }
  | { readonly phase: "signed-out"; readonly reason: SignedOut | undefined }
  | { readonly phase: "signed-in"; readonly principal: Principal };

/** How often the session and its grants are read again, in milliseconds (target). */
export const checkEvery = 60_000;

/** How often and how long after a refusal a session is tried again, in milliseconds (target). */
const lagTry = 250;
const lagLimit = 2_000;

/**
 * The user's session. The leader commits a sign-in while any replica may answer the request after
 * it, so a session that a replica refuses is tried again for lagLimit before it counts as over.
 */
export class Session extends Store<SessionState> {
  readonly #client: Client;
  readonly #activity: Activity;
  #principal: Resource<Principal> | undefined;
  #leave: (() => void)[] = [];

  constructor(client: Client, activity: Activity) {
    super(
      client.hasSession()
        ? { phase: "starting", error: undefined }
        : { phase: "signed-out", reason: undefined },
    );
    this.#client = client;
    this.#activity = activity;
  }

  /** Signs in; the state follows. */
  async signIn(request: SessionRequest): Promise<void> {
    await this.#client.call("session.create", { body: request });
    this.#activity.touch();
    this.publish({ phase: "starting", error: undefined });
    this.#watch();
  }

  /** Signs out; rejects when Ruralz Control cannot be told, as the session goes on then. */
  async signOut(): Promise<void> {
    await this.#revoke();
    this.#end("signed-out");
  }

  /** Reads the session and its grants again. */
  readonly refresh = (): void => {
    this.#principal?.refresh();
  };

  protected override started(): void {
    this.#activity.onIdle = () => {
      this.#idle();
    };
    if (this.getSnapshot().phase === "signed-out") {
      return;
    }
    if (this.#activity.expired()) {
      this.#idle();
      return;
    }
    this.#watch();
  }

  protected override stopped(): void {
    this.#activity.onIdle = undefined;
    this.#unwatch();
  }

  #watch(): void {
    this.#unwatch();
    const principal = new Resource((signal) => this.#read(signal), checkEvery);
    this.#principal = principal;
    // Another tab may have signed out while this one was hidden.
    const shown = () => {
      if (document.visibilityState !== "hidden") {
        principal.refresh();
      }
    };
    document.addEventListener("visibilitychange", shown);
    this.#leave = [
      () => {
        document.removeEventListener("visibilitychange", shown);
      },
      this.#client.onUnauthorized((name) => {
        if (name !== "session.get") {
          principal.refresh();
        }
      }),
      principal.subscribe(() => {
        this.#follow(principal);
      }),
    ];
  }

  #unwatch(): void {
    const leave = this.#leave;
    this.#leave = [];
    this.#principal = undefined;
    for (const stop of leave) {
      stop();
    }
  }

  /** Takes over what the resource read. */
  #follow(principal: Resource<Principal>): void {
    const { data, error, busy } = principal.getSnapshot();
    if (busy) {
      return;
    }
    if (error instanceof ProblemError && error.status === 401) {
      this.#end("ended");
    } else if (data !== undefined) {
      const state = this.getSnapshot();
      const known = state.phase === "signed-in" ? JSON.stringify(state.principal) : undefined;
      if (known !== JSON.stringify(data)) {
        this.publish({ phase: "signed-in", principal: data });
      }
    } else {
      this.publish({ phase: "starting", error });
    }
  }

  /** Reads the session, again for a moment while a replica does not know it. */
  async #read(signal: AbortSignal): Promise<Principal> {
    const until = Date.now() + lagLimit;
    for (;;) {
      try {
        return await this.#client.call("session.get", {}, { signal });
      } catch (thrown) {
        const refused = thrown instanceof ProblemError && thrown.status === 401;
        if (!refused || Date.now() >= until) {
          throw thrown;
        }
      }
      await pause(lagTry, signal);
    }
  }

  /** Ends the session of a user who left, here even when Ruralz Control cannot be told. */
  #idle(): void {
    this.#end("idle");
    this.#revoke().catch(() => {
      // The session stays on the server; the time of the last input ends it at the next visit.
    });
  }

  /** Revokes the session on the server, which may have ended it already. */
  async #revoke(): Promise<void> {
    try {
      await this.#client.call("session.delete", {});
    } catch (thrown) {
      if (!(thrown instanceof ProblemError && thrown.status === 401)) {
        throw thrown;
      }
    }
  }

  #end(reason: SignedOut): void {
    this.#unwatch();
    this.publish({ phase: "signed-out", reason });
  }
}

/** Waits, or rejects with the signal's reason when it is aborted. */
function pause(wait: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    const cancel = () => {
      clearTimeout(timer);
      reject(signal.reason as Error);
    };
    const timer = setTimeout(() => {
      signal.removeEventListener("abort", cancel);
      resolve();
    }, wait);
    signal.addEventListener("abort", cancel, { once: true });
  });
}
