// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { ProblemError, UnreachableError, isProblem } from "./errors";
import { operations, type OperationName, type OperationTypes } from "./schema.gen";

type PathOf<O extends OperationName> = OperationTypes[O] extends { path: infer P }
  ? { path: P }
  : { path?: never };
type QueryOf<O extends OperationName> = OperationTypes[O] extends { query: infer Q }
  ? { query?: Q }
  : { query?: never };
type BodyOf<O extends OperationName> = OperationTypes[O] extends { body: infer B }
  ? { body: B }
  : { body?: never };

/** What an operation takes: its path parameters, its query and its body. */
export type Input<O extends OperationName> = PathOf<O> & QueryOf<O> & BodyOf<O>;

/** What an operation answers, undefined for one without content. */
export type Answer<O extends OperationName> = OperationTypes[O] extends { answer: infer A }
  ? A
  : undefined;

/** The operations that answer a file: the browser fetches one of a GET from urlOf. */
export type DownloadName = {
  [O in OperationName]: OperationTypes[O] extends { download: string } ? O : never;
}[OperationName];

/** A file an operation answered. */
export interface Download {
  readonly content: Blob;
  /** The name the answer gives it, empty for none. */
  readonly name: string;
}

/** The options of one call. */
export interface CallOptions {
  /** Cancels the request. */
  signal?: AbortSignal;
  /** A TOTP code, for an operation that needs step-up. */
  totp?: string;
  /** How long to wait for the answer, in milliseconds, instead of callTimeout. */
  timeout?: number;
}

/** What a client needs of its surroundings, which the tests replace. */
export interface ClientOptions {
  /** Sends a request, by default the browser's. */
  fetch?: typeof globalThis.fetch;
  /** Returns the page's cookies, by default document.cookie. */
  cookies?: () => string;
  /** Takes the server's time of every answer, in milliseconds since 1970. */
  onTime?: (server: number) => void;
}

/** The longest a call waits for its answer, in milliseconds (target). */
export const callTimeout = 30_000;

/** The cookie whose value every write of a session echoes in csrfHeader. */
export const csrfCookie = "ruralz-csrf";
const csrfHeader = "X-Ruralz-CSRF";
const totpHeader = "X-Ruralz-TOTP";

/** Returns the URL of an operation, relative to the origin that serves the Console. */
export function urlOf<O extends OperationName>(name: O, input: Input<O>): string {
  const params = (input.path ?? {}) as Readonly<Record<string, string>>;
  const path = operations[name].path.replace(/\{([^}]+)\}/g, (_, key: string) =>
    encodeURIComponent(params[key] ?? ""),
  );
  const query = new URLSearchParams();
  const values = Object.entries(input.query ?? {}) as [string, string | number | boolean][];
  for (const [key, value] of values) {
    if (value !== "") {
      query.set(key, String(value));
    }
  }
  const text = query.toString();
  return text === "" ? path : `${path}?${text}`;
}

/**
 * The client of Ruralz Control's REST API. Every request goes to the origin that serves the
 * Console with the session cookie, a write echoes the CSRF cookie, and a failure is a ProblemError
 * or an UnreachableError; a cancelled call rejects with its signal's reason.
 */
export class Client {
  readonly #fetch: typeof globalThis.fetch;
  readonly #cookies: () => string;
  readonly #onTime: ((server: number) => void) | undefined;
  readonly #unauthorized = new Set<(name: OperationName) => void>();

  constructor(options: ClientOptions = {}) {
    // The one use of the browser's fetch, which refuses to run unbound.
    // eslint-disable-next-line no-restricted-globals
    this.#fetch = options.fetch ?? fetch.bind(globalThis);
    this.#cookies = options.cookies ?? (() => document.cookie);
    this.#onTime = options.onTime;
  }

  /** Calls listener when an operation refuses the session, which ended or was revoked. */
  onUnauthorized(listener: (name: OperationName) => void): () => void {
    this.#unauthorized.add(listener);
    return () => {
      this.#unauthorized.delete(listener);
    };
  }

  /** Reports whether the browser holds the cookies of a session, which may have ended. */
  hasSession(): boolean {
    return this.#csrf() !== "";
  }

  /** Calls an operation and returns its answer. */
  async call<O extends OperationName>(
    name: O,
    input: Input<O>,
    options: CallOptions = {},
  ): Promise<Answer<O>> {
    const { value } = await this.#request(name, input, options, "application/json", textOf);
    return value as Answer<O>;
  }

  /**
   * Calls an operation that answers a file and returns the file once it arrived whole, for one that
   * is a write, which no link of the page can ask for.
   */
  async download<O extends DownloadName>(
    name: O,
    input: Input<O>,
    options: CallOptions = {},
  ): Promise<Download> {
    const { content, disposition } = await this.#request(name, input, options, "*/*", blobOf);
    return { content: content ?? new Blob(), name: fileNameOf(disposition) };
  }

  /** Sends an operation's request and returns the answer, or throws why there is none. */
  async #request<O extends OperationName>(
    name: O,
    input: Input<O>,
    options: CallOptions,
    accept: string,
    read: Read,
  ): Promise<Reply> {
    const { method, public: open, bodyMedia } = operations[name];
    const headers = new Headers({ Accept: accept });
    const init: RequestInit = {
      method,
      headers,
      cache: "no-store",
      credentials: "same-origin",
      redirect: "error",
    };
    if (input.body !== undefined) {
      headers.set("Content-Type", bodyMedia ?? "application/json");
      init.body = input.body instanceof Blob ? input.body : JSON.stringify(input.body);
    }
    if (method !== "GET" && !open) {
      headers.set(csrfHeader, this.#csrf());
    }
    if (options.totp !== undefined) {
      headers.set(totpHeader, options.totp);
    }
    const reply = await this.#send(urlOf(name, input), init, options, read);
    const { status, retryAfter, value } = reply;
    if (status >= 200 && status < 300) {
      return reply;
    }
    if (!isProblem(value)) {
      throw new UnreachableError(
        `The answer to ${name} is HTTP ${status} and not one of Ruralz Control. A proxy in between may have sent it.`,
      );
    }
    if (status === 401 && !open) {
      for (const listener of this.#unauthorized) {
        listener(name);
      }
    }
    throw new ProblemError(value, retryAfter);
  }

  /** Sends a request and reads its answer before the timeout. */
  async #send(url: string, init: RequestInit, options: CallOptions, read: Read): Promise<Reply> {
    const { signal, timeout = callTimeout } = options;
    const abort = new AbortController();
    const cancel = () => {
      abort.abort(signal?.reason);
    };
    signal?.throwIfAborted();
    signal?.addEventListener("abort", cancel);
    const timer = setTimeout(() => {
      abort.abort();
    }, timeout);
    try {
      const response = await this.#fetch(url, { ...init, signal: abort.signal });
      const time = Date.parse(response.headers.get("Date") ?? "");
      if (!Number.isNaN(time)) {
        this.#onTime?.(time);
      }
      return {
        status: response.status,
        retryAfter: retryAfterOf(response.headers.get("Retry-After")),
        disposition: response.headers.get("Content-Disposition") ?? "",
        // A refusal is a problem document whatever the operation answers.
        ...(await (response.ok ? read : textOf)(response)),
      };
    } catch (thrown) {
      signal?.throwIfAborted();
      const write = init.method !== "GET";
      if (abort.signal.aborted) {
        throw new UnreachableError(
          `Ruralz Control did not answer within ${timeout / 1000} s.${write ? " The change may have been made: look before you repeat it." : ""}`,
          { cause: thrown },
        );
      }
      throw new UnreachableError("Ruralz Control cannot be reached.", { cause: thrown });
    } finally {
      clearTimeout(timer);
      signal?.removeEventListener("abort", cancel);
    }
  }

  /** Returns the value of the CSRF cookie, empty without a session. */
  #csrf(): string {
    for (const cookie of this.#cookies().split(";")) {
      const [key, value] = cookie.trim().split("=", 2);
      if (key === csrfCookie) {
        return value ?? "";
      }
    }
    return "";
  }
}

/** What a response holds: a JSON value, or a file. */
interface Content {
  value?: unknown;
  content?: Blob;
}

/** What the client reads of a response. */
interface Reply extends Content {
  status: number;
  retryAfter: number | undefined;
  disposition: string;
}

/** Reads the body of a response. */
type Read = (response: Response) => Promise<Content>;

/** Reads a JSON value, undefined for an empty body. */
async function textOf(response: Response): Promise<Content> {
  const text = await response.text();
  return { value: text === "" ? undefined : parse(text) };
}

/** Reads a file. */
async function blobOf(response: Response): Promise<Content> {
  return { content: await response.blob() };
}

/** Returns the file name of a Content-Disposition header, empty for none. */
function fileNameOf(disposition: string): string {
  return /(?:^|;)\s*filename="?([^";]+)"?/i.exec(disposition)?.[1]?.trim() ?? "";
}

/** Returns the JSON value of a text, or undefined for a text that is none. */
function parse(text: string): unknown {
  try {
    return JSON.parse(text) as unknown;
  } catch {
    return undefined;
  }
}

/** Reads a Retry-After header, seconds or a date, in milliseconds from now. */
function retryAfterOf(header: string | null): number | undefined {
  if (header === null) {
    return undefined;
  }
  const seconds = Number(header);
  const wait = Number.isNaN(seconds) ? Date.parse(header) - Date.now() : seconds * 1000;
  return Number.isNaN(wait) ? undefined : Math.max(0, wait);
}
