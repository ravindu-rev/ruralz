// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState } from "react";
import type { ClusterDetail } from "../../api/schema.gen";
import { useAPI } from "../../app/resource";
import { ClusterField } from "../../control/choose";
import { Led } from "../../control/Findings";
import { Revert, Targets } from "../../control/Revert";
import type { Target } from "../../control/targets";
import { Button } from "../../ui/Button";
import { Dialog } from "../../ui/Dialog";

interface StartProps {
  /** The Cluster that the user looks at, empty for none. */
  readonly cluster: string;
  /** The Environment whose Clusters there are to choose from, empty for all. */
  readonly environment: string;
  readonly onClose: () => void;
}

/** Starts a Rollout: a Cluster, the Revision that it returns to, and what that means, in turn. */
export function Start({ cluster, environment, onClose }: StartProps) {
  const [name, setName] = useState(cluster);
  const [chosen, setChosen] = useState<{ cluster: ClusterDetail; target: Target }>();
  if (chosen !== undefined) {
    return <Revert {...chosen} onClose={onClose} />;
  }
  return (
    <Dialog title="Start a Rollout" wide onClose={onClose}>
      <p>
        A new Revision reaches a Cluster through the promotion of its Environment. A Rollout that
        you start returns a Cluster to a Revision that it completed before.
      </p>
      <ClusterField
        value={name}
        onChange={setName}
        none="Choose a Cluster"
        environment={environment}
      />
      {name !== "" && (
        <Choice
          key={name}
          name={name}
          onChoose={(of, target) => {
            setChosen({ cluster: of, target });
          }}
        />
      )}
      <div className="buttons">
        <Button onClick={onClose}>Cancel</Button>
      </div>
    </Dialog>
  );
}

interface ChoiceProps {
  readonly name: string;
  readonly onChoose: (cluster: ClusterDetail, target: Target) => void;
}

function Choice({ name, onChoose }: ChoiceProps) {
  const live = useAPI("clusters.get", { path: { name } });
  return (
    <Led what="the Cluster" live={live}>
      {(cluster) => (
        <Targets
          cluster={cluster}
          onChoose={(target) => {
            onChoose(cluster, target);
          }}
        />
      )}
    </Led>
  );
}
