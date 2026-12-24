// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Client } from "../api/client";
import type { RestoreHold } from "../api/schema.gen";
import { useRefusal } from "../app/context";
import { liveEvery, useAPIs } from "../app/resource";

/** Why nothing that delivers a Revision is offered during the restore hold. */
export const holdRefusal = "The restore hold is on: an admin confirms it in Settings first.";

/**
 * Returns holdRefusal while the restore hold is on. A user whose roles do not show the replicas'
 * health learns of it from Ruralz Control's refusal.
 */
export function useHoldRefusal(): string | undefined {
  const known = useRefusal("replicas.health") === undefined;
  const { data } = useAPIs(known ? readHold : readNothing, liveEvery);
  return data === undefined ? undefined : holdRefusal;
}

async function readHold(client: Client, signal: AbortSignal): Promise<RestoreHold | undefined> {
  return (await client.call("replicas.health", {}, { signal })).hold;
}

function readNothing(): Promise<undefined> {
  return Promise.resolve(undefined);
}
