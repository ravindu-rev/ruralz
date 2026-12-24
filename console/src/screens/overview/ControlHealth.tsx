// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { liveEvery, useAPI } from "../../app/resource";
import { Led } from "../../control/Findings";
import { Health } from "../../control/Replicas";
import { Facts } from "../../ui/Facts";
import { Link } from "../../ui/Link";
import { Section } from "../../ui/Page";

/** Sums up the replicas of Ruralz Control and the version of its Control Store. */
export function ControlHealth() {
  const live = useAPI("replicas.health", {}, liveEvery);
  return (
    <Section title="Ruralz Control">
      <Led what="the replicas" live={live}>
        {(health, stale) => (
          <>
            <Health health={health} stale={stale} />
            <Facts facts={[{ name: "Control Store version", value: health.version }]} />
          </>
        )}
      </Led>
      <p>
        <Link to="/settings/replicas">Replicas in Settings</Link>
      </p>
    </Section>
  );
}
