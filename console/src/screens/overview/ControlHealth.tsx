// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useAPI } from "../../app/resource";
import { Led } from "../../control/Findings";
import { healthEvery } from "../../control/health";
import { Health } from "../../control/Replicas";
import { Facts } from "../../ui/Facts";
import { Link } from "../../ui/Link";

/** Sums up the replicas of Ruralz Control and the version of its Control Store. */
export function ControlHealth() {
  const live = useAPI("replicas.health", {}, healthEvery);
  return (
    <>
      <Led what="the replicas" live={live}>
        {(health) => (
          <>
            <Health health={health} />
            <Facts facts={[{ name: "Control Store version", value: health.version }]} />
          </>
        )}
      </Led>
      <p>
        <Link to="/settings/replicas">Replicas in Settings</Link>
      </p>
    </>
  );
}
