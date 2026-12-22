// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { RolloutDetail } from "../../api/schema.gen";
import { approvalsText } from "../../control/approval";
import { Impact } from "../../control/Impact";
import { toComparison } from "../../control/places";
import { holdReasons } from "../../control/rollouts";
import { revisionText } from "../../ui/Digest";
import { Facts } from "../../ui/Facts";
import { Link } from "../../ui/Link";
import { Section } from "../../ui/Page";
import { Time } from "../../ui/Time";

/** What a revert that needs an approval changes, why it needs one and who gave theirs. */
export function Approval({ rollout }: { rollout: RolloutDetail }) {
  const { held, impact } = rollout;
  if (held === undefined) {
    return null;
  }
  const { reasons, needs, approvals = [] } = held;
  return (
    <Section title="Approval of the revert">
      <Facts
        facts={[
          {
            name: "Needed for",
            value: (
              <ul className="lines">
                {reasons.map((reason) => (
                  <li key={reason}>{holdReasons[reason]}</li>
                ))}
              </ul>
            ),
          },
          {
            name: "Approvals",
            value: (
              <>
                {approvalsText(approvals, needs)}
                {approvals.length > 0 && (
                  <ul className="lines">
                    {approvals.map(({ user, at }) => (
                      <li key={user}>
                        {user}, <Time value={at} />
                      </li>
                    ))}
                  </ul>
                )}
              </>
            ),
          },
          { name: "Impact", value: impact !== undefined && <Impact impact={impact} /> },
          { name: "What changes", value: <CompareLink rollout={rollout} /> },
        ]}
      />
    </Section>
  );
}

/** Leads to what a Rollout changes in its Cluster, if that ran anything before. */
export function CompareLink({ rollout }: { rollout: RolloutDetail }) {
  const { previous, digest, environment } = rollout;
  if (previous === undefined) {
    return <span className="none">Everything, as the Cluster ran nothing before</span>;
  }
  return (
    <Link
      to={toComparison({ from: previous, fromEnvironment: environment, to: digest, environment })}
    >
      Compare it with {revisionText(previous)}
    </Link>
  );
}
