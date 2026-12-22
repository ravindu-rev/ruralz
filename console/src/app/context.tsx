// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { createContext, use, useSyncExternalStore, type ReactNode } from "react";
import { Client, type ClientOptions } from "../api/client";
import type { OperationName, Principal } from "../api/schema.gen";
import { Activity } from "./activity";
import { Backup } from "./backup";
import { Clock } from "./clock";
import { Drafts } from "./drafts";
import { Notices } from "./notices";
import { refusal, type Target } from "./permissions";
import { Router, type Location } from "./router";
import { Session } from "./session";
import { StepUp } from "./stepup";
import { useStore } from "./store";

/** What the components share, one of each for the page. */
export interface Services {
  readonly client: Client;
  readonly router: Router;
  readonly activity: Activity;
  readonly session: Session;
  readonly stepUp: StepUp;
  readonly notices: Notices;
  readonly drafts: Drafts;
  readonly backup: Backup;
  readonly clock: Clock;
}

/** Returns new services, which a test gives another client. */
export function createServices(options: ClientOptions = {}): Services {
  const clock = new Clock();
  const client = new Client({ onTime: clock.sync, ...options });
  const activity = new Activity();
  const notices = new Notices();
  return {
    client,
    activity,
    session: new Session(client, activity),
    router: new Router(),
    stepUp: new StepUp(),
    notices,
    drafts: new Drafts(),
    backup: new Backup(client, notices),
    clock,
  };
}

const ServicesContext = createContext<Services | undefined>(undefined);
const PrincipalContext = createContext<Principal | undefined>(undefined);

/** Gives the services to the components in it. */
export function ServicesProvider(props: { services: Services; children: ReactNode }) {
  return <ServicesContext value={props.services}>{props.children}</ServicesContext>;
}

/** Gives the signed-in user to the components in it. */
export function PrincipalProvider(props: { principal: Principal; children: ReactNode }) {
  return <PrincipalContext value={props.principal}>{props.children}</PrincipalContext>;
}

/** Returns the services. */
export function useServices(): Services {
  const services = use(ServicesContext);
  if (services === undefined) {
    throw new Error("useServices needs a ServicesProvider above it");
  }
  return services;
}

/** Returns the API client. */
export function useClient(): Client {
  return useServices().client;
}

/** Returns where the Console is. */
export function useLocation(): Location {
  return useStore(useServices().router);
}

/** Returns the signed-in user with their grants. */
export function usePrincipal(): Principal {
  const principal = use(PrincipalContext);
  if (principal === undefined) {
    throw new Error("usePrincipal needs a PrincipalProvider above it");
  }
  return principal;
}

/** Returns why the signed-in user may not call an operation, or undefined when they may. */
export function useRefusal(name: OperationName, target?: Target): string | undefined {
  return refusal(usePrincipal(), name, target);
}

/** Returns the server's current time in milliseconds since 1970, rounded down to a multiple of step. */
export function useNow(step = 10_000): number {
  const { clock } = useServices();
  return useSyncExternalStore(clock.subscribe, () => Math.floor(clock.getSnapshot() / step) * step);
}
