// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { render, screen, within } from "@testing-library/react";
import { userEvent, type UserEvent } from "@testing-library/user-event";
import type { ReactNode } from "react";
import { App } from "../app/App";
import { PrincipalProvider, ServicesProvider, createServices, type Services } from "../app/context";
import { screens } from "../screens";
import { FakeServer } from "./server";

/** What a test acts with. */
export interface Rendered {
  readonly user: UserEvent;
  readonly server: FakeServer;
  readonly services: Services;
}

/** Renders a component with the services, and the server's user as the one who is signed in. */
export function renderWith(children: ReactNode, server = new FakeServer()): Rendered {
  const services = createServices({ fetch: server.fetch, cookies: () => server.cookies });
  const principal = server.principal ?? { kind: "session", user: "ann", grants: [] };
  render(
    <ServicesProvider services={services}>
      <PrincipalProvider principal={principal}>{children}</PrincipalProvider>
    </ServicesProvider>,
  );
  return { user: userEvent.setup({ delay: null }), server, services };
}

/** Opens the whole Console at a path, such as /access/users. */
export function openConsole(path: string, server: FakeServer, shown = screens): Rendered {
  window.history.replaceState(null, "", `/console${path}`);
  const services = createServices({ fetch: server.fetch, cookies: () => server.cookies });
  render(
    <ServicesProvider services={services}>
      <App screens={shown} />
    </ServicesProvider>,
  );
  return { user: userEvent.setup({ delay: null }), server, services };
}

/** Answers the question for a TOTP code with one that the server takes. */
export async function giveCode({ user, server }: Rendered): Promise<void> {
  const dialog = await screen.findByRole("dialog", { name: "Confirm with a code" });
  await user.type(within(dialog).getByLabelText("Code"), server.code());
  await user.click(within(dialog).getByRole("button", { name: "Confirm" }));
}

/** Returns an element's text on one line, as a reader of the page has it. */
export function textOf(element: Element | null | undefined): string {
  return (element?.textContent ?? "").replaceAll(/\s+/g, " ").trim();
}

/** Returns the texts of a table's rows, cell by cell, without its header. */
export function rowsOf(table: HTMLElement): string[][] {
  const [, ...rows] = within(table).getAllByRole("row");
  return rows.map((row) => [...row.querySelectorAll("th, td")].map(textOf));
}

/** Waits for a dialog by its title, and returns the queries within it. */
export async function dialogOf(name: string) {
  return within(await screen.findByRole("dialog", { name }));
}

/** Waits for a table by its caption. */
export function tableOf(name: string): Promise<HTMLElement> {
  return screen.findByRole("table", { name });
}

/** Returns what the page tells by name, or a part of it. */
export function factsOf(part: HTMLElement = document.body): Record<string, string> {
  return Object.fromEntries(
    within(part)
      .getAllByRole("term")
      .map((term) => [textOf(term), textOf(term.nextElementSibling)]),
  );
}
