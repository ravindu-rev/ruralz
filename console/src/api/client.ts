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
  /**
   * How long to wait for the answer, in milliseconds, instead of callTimeout; for each part of it,
   * where it is a file.
   */
  timeout?: number;
}

/** The options of one download. */
export interface DownloadOptions extends CallOptions {
  /** Called with how many bytes of the file arrived so far. */
  onProgress?: (received: number) => void;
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
    const { value } = await this.#request(name, input, options, json);
    return value as Answer<O>;
  }

  /**
   * Calls an operation that answers a file and returns the file once it arrived whole, for one that
   * is a write, which no link of the page can ask for.
   */
  async download<O extends DownloadName>(
    name: O,
    input: Input<O>,
    { onProgress, ...options }: DownloadOptions = {},
  ): Promise<Download> {
    const { content, disposition } = await this.#request(name, input, options, {
      accept: "*/*",
      read: (response, heard) =>
        blobOf(response, (received) => {
          heard();
          onProgress?.(received);
        }),
      lost: "There is no file.",
    });
    return { content: content ?? new Blob(), name: fileNameOf(disposition) };
  }

  /** Sends an operation's request and returns the answer, or throws why there is none. */
  async #request<O extends OperationName>(
    name: O,
    input: Input<O>,
    options: CallOptions,
    taking: Taking,
  ): Promise<Reply> {
    const { method, public: open, bodyMedia } = operations[name];
    const headers = new Headers({ Accept: taking.accept });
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
    const reply = await this.#send(urlOf(name, input), init, options, taking);
    const { status, retryAfter, value, foreign } = reply;
    if (status >= 200 && status < 300 && foreign !== true) {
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

  /** Sends a request and reads its answer, each part of which comes before the timeout. */
  async #send(
    url: string,
    init: RequestInit,
    options: CallOptions,
    taking: Taking,
  ): Promise<Reply> {
    const { signal, timeout = callTimeout } = options;
    const abort = new AbortController();
    const cancel = () => {
      abort.abort(signal?.reason);
    };
    signal?.throwIfAborted();
    signal?.addEventListener("abort", cancel);
    const wait = () =>
      setTimeout(() => {
        abort.abort();
      }, timeout);
    let timer = wait();
    const heard = () => {
      clearTimeout(timer);
      timer = wait();
    };
    let answered = false;
    try {
      const response = await this.#fetch(url, { ...init, signal: abort.signal });
      answered = true;
      const time = Date.parse(response.headers.get("Date") ?? "");
      if (!Number.isNaN(time)) {
        this.#onTime?.(time);
      }
      return {
        status: response.status,
        retryAfter: retryAfterOf(response.headers.get("Retry-After")),
        disposition: response.headers.get("Content-Disposition") ?? "",
        // A refusal is a problem document whatever the operation answers.
        ...(await (response.ok ? taking.read : textOf)(response, heard)),
      };
    } catch (thrown) {
      signal?.throwIfAborted();
      const late = abort.signal.aborted;
      if (!late && !answered) {
        throw new UnreachableError("Ruralz Control cannot be reached.", { cause: thrown });
      }
      const why = late
        ? `Ruralz Control did not answer within ${timeout / 1000} s.`
        : "The answer of Ruralz Control broke off.";
      const { lost = init.method === "GET" ? "" : lostWrite } = taking;
      throw new UnreachableError(`${why} ${lost}`.trimEnd(), { cause: thrown });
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
  /** Whether it holds something else where a JSON value belongs. */
  foreign?: boolean;
}

/** What the client reads of a response. */
interface Reply extends Content {
  status: number;
  retryAfter: number | undefined;
  disposition: string;
}

/** How the client takes the answer of a call. */
interface Taking {
  /** The media type it asks for. */
  readonly accept: string;
  /** Reads the body, and calls heard for each part that arrives before the last. */
  readonly read: (response: Response, heard: () => void) => Promise<Content>;
  /** What an answer that did not arrive whole means, by default what it does of the method. */
  readonly lost?: string;
}

/** What it means that the answer to a write did not arrive whole. */
const lostWrite = "The change may have been made: look before you repeat it.";

/** Reads a JSON value, undefined for an empty body. */
async function textOf(response: Response): Promise<Content> {
  const text = await response.text();
  if (text === "") {
    return {};
  }
  try {
    return { value: JSON.parse(text) as unknown };
  } catch {
    return { foreign: true };
  }
}

/** Takes a JSON value. */
const json: Taking = { accept: "application/json", read: textOf };

/** How much of a file is held in the page before the browser takes it, in bytes. */
const partSize = 4 << 20;

/** Reads a file, and calls onPart with how much of it arrived. */
async function blobOf(response: Response, onPart: (received: number) => void): Promise<Content> {
  const reader = response.body?.getReader();
  const parts: Blob[] = [];
  let chunks: BlobPart[] = [];
  let received = 0;
  let loose = 0;
  // A Blob lives outside of the page's own memory, so a large file never fills that.
  const pack = () => {
    parts.push(new Blob(chunks));
    chunks = [];
    loose = 0;
  };
  for (let part = await reader?.read(); part?.done === false; part = await reader?.read()) {
    chunks.push(part.value);
    received += part.value.byteLength;
    loose += part.value.byteLength;
    if (loose >= partSize) {
      pack();
    }
    onPart(received);
  }
  pack();
  return { content: new Blob(parts) };
}

/** Returns the file name of a Content-Disposition header, empty for none. */
function fileNameOf(disposition: string): string {
  return /(?:^|;)\s*filename="?([^";]+)"?/i.exec(disposition)?.[1]?.trim() ?? "";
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
