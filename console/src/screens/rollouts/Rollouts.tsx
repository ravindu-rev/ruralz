// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState } from "react";
import type { Answer } from "../../api/client";
import { rolloutStateValues, type Rollout } from "../../api/schema.gen";
import { useRefusal } from "../../app/context";
import { usePages } from "../../app/pages";
import { given, oneOf, useQuery } from "../../app/query";
import { liveEvery } from "../../app/resource";
import type { ScreenProps } from "../../app/screen";
import { ClusterField, EnvironmentField } from "../../control/choose";
import { useHoldRefusal } from "../../control/hold";
import { RolloutsTable } from "../../control/RolloutsTable";
import { rolloutStates } from "../../control/rollouts";
import { Button } from "../../ui/Button";
import { SelectField } from "../../ui/Form";
import { Listed } from "../../ui/Loaded";
import { Page } from "../../ui/Page";
import { RolloutPage } from "./RolloutPage";
import { Start } from "./Start";

const names = ["environment", "cluster", "state"] as const;

/** The Rollouts, or one of them. */
export function Rollouts({ rest }: ScreenProps) {
  const [id] = rest;
  return id === undefined ? <RolloutList /> : <RolloutPage key={id} id={id} />;
}

/** Takes the Rollouts out of a page. */
function rolloutsOf(page: Answer<"rollouts.list">): readonly Rollout[] {
  return page.rollouts;
}

/** The Rollouts to every Cluster that the user's roles cover, newest first. */
function RolloutList() {
  const { values, change } = useQuery(names);
  const { environment, cluster } = values;
  const state = oneOf(values.state, rolloutStateValues);
  const [starting, setStarting] = useState(false);
  const role = useRefusal("rollouts.start");
  const hold = useHoldRefusal();
  const live = usePages(
    "rollouts.list",
    { query: given({ environment, cluster, state }) },
    rolloutsOf,
    liveEvery,
  );
  return (
    <Page
      title="Rollouts"
      actions={
        <Button
          refusal={role ?? hold}
          onClick={() => {
            setStarting(true);
          }}
        >
          Start a Rollout
        </Button>
      }
    >
      <div className="row" role="group" aria-label="Filter the Rollouts">
        <EnvironmentField
          value={environment}
          onChange={(value) => {
            // A Cluster belongs to one Environment.
            change({ environment: value, cluster: "" });
          }}
          none="Any Environment"
        />
        <ClusterField
          value={cluster}
          onChange={(value) => {
            change({ cluster: value });
          }}
          none="Any Cluster"
          environment={environment}
        />
        <SelectField
          name="state"
          label="State"
          value={state ?? ""}
          onChange={(value) => {
            change({ state: value });
          }}
          options={[
            { value: "", text: "Any state" },
            ...rolloutStateValues.map((value) => ({ value, text: rolloutStates[value].text })),
          ]}
        />
      </div>
      <Listed what="the Rollouts" live={live} more="There are older Rollouts.">
        {(rollouts) => (
          <RolloutsTable
            caption="Rollouts, newest first"
            rollouts={rollouts}
            empty="No Rollout matches."
          />
        )}
      </Listed>
      {starting && (
        <Start
          cluster={cluster}
          environment={environment}
          onClose={() => {
            setStarting(false);
          }}
        />
      )}
    </Page>
  );
}
