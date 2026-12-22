// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState } from "react";
import { ProblemError } from "../../api/errors";
import type { Cluster, EnrollmentToken } from "../../api/schema.gen";
import { useAction } from "../../app/action";
import { usePrincipal } from "../../app/context";
import { useAll } from "../../app/pages";
import { refusal } from "../../app/permissions";
import { clustersOf } from "../../control/choose";
import { Led } from "../../control/Findings";
import { toKeys } from "../../control/places";
import { Button } from "../../ui/Button";
import { Dialog } from "../../ui/Dialog";
import { Digest } from "../../ui/Digest";
import { Facts } from "../../ui/Facts";
import { Failure } from "../../ui/Failure";
import { Form, SelectField } from "../../ui/Form";
import { Link } from "../../ui/Link";
import { Secret } from "../../ui/Secret";
import { Time } from "../../ui/Time";

interface EnrollNodeProps {
  /** The Cluster that the user looks at, empty for none. */
  readonly cluster: string;
  readonly onClose: () => void;
}

/** Admits one Node into a Cluster: which one, then the token that does it, shown once. */
export function EnrollNode({ cluster, onClose }: EnrollNodeProps) {
  const principal = usePrincipal();
  const live = useAll("clusters.list", {}, clustersOf);
  const [token, setToken] = useState<EnrollmentToken>();
  if (token !== undefined) {
    return <Minted token={token} onClose={onClose} />;
  }
  const mayEnroll = ({ name, environment }: Cluster) =>
    refusal(principal, "enrollment-tokens.create", { cluster: name, environment }) === undefined;
  return (
    <Dialog title="Enroll a Node" onClose={onClose}>
      <p>
        An enrollment token admits one Node into one Cluster, once. A Kubernetes pod needs none when
        Ruralz Control admits its service account.
      </p>
      <Led what="the Clusters" live={live}>
        {(clusters) => (
          <Mint
            names={clusters.filter(mayEnroll).map(({ name }) => name)}
            asked={cluster}
            onMinted={setToken}
            onClose={onClose}
          />
        )}
      </Led>
    </Dialog>
  );
}

interface MintProps {
  /** The Clusters that the user may admit a Node into. */
  readonly names: readonly string[];
  readonly asked: string;
  readonly onMinted: (token: EnrollmentToken) => void;
  readonly onClose: () => void;
}

/** The code of a deployment that has no anchor set yet, so that a Node could verify nothing. */
const noAnchorSet = "RZ-CP-014";

function Mint({ names, asked, onMinted, onClose }: MintProps) {
  const [cluster, setCluster] = useState(names.includes(asked) ? asked : "");
  const mint = useAction("enrollment-tokens.create", onMinted);
  const { error } = mint;
  return (
    <Form
      errors={{ cluster: cluster === "" ? "Choose a Cluster." : undefined }}
      onSubmit={() => {
        mint.run({ body: { cluster } }, `Mint an enrollment token for Cluster ${cluster}`);
      }}
    >
      <SelectField
        name="cluster"
        label="Cluster"
        hint="Those that your roles let you enroll Nodes into."
        value={cluster}
        onChange={setCluster}
        options={[
          { value: "", text: "Choose a Cluster" },
          ...names.map((name) => ({ value: name, text: name })),
        ]}
      />
      {error !== undefined && (
        <Failure error={error}>
          {error instanceof ProblemError && error.code === noAnchorSet && (
            <Link to={toKeys}>Keys in Settings</Link>
          )}
        </Failure>
      )}
      <div className="buttons">
        <Button onClick={onClose}>Cancel</Button>
        <Button type="submit" look="primary" busy={mint.busy}>
          Mint a token
        </Button>
      </div>
    </Form>
  );
}

/** Shows an enrollment token, once, with how the new Node redeems it. */
function Minted({ token, onClose }: { token: EnrollmentToken; onClose: () => void }) {
  const { id, cluster, expires, serverCaFingerprint, trustRootFingerprint } = token;
  return (
    <Dialog title={`Enroll a Node into Cluster ${cluster}`} onClose={onClose} wide>
      <p>
        This enrollment token admits one Node, until <Time value={expires} />. It is shown only now.
      </p>
      <Secret label="Enrollment token" value={token.token} />
      <p>
        On the new Node&apos;s host, store the token in a file that only <code>ruralzd</code> reads,
        and start <code>ruralzd</code> with these settings. HOST is where Nodes reach Ruralz
        Control.
      </p>
      <Secret label="Address" value="RURALZ_CONFIG=ruralz-control://HOST:8091" />
      <Secret label="Token file" value="RURALZ_ENROLLMENT_TOKEN_FILE=/PATH/TO/FILE" />
      <p>The Node&apos;s first connection trusts only what the token names:</p>
      <Facts
        facts={[
          {
            name: "Server CA",
            value: <Digest value={serverCaFingerprint} what="the server CA's fingerprint" />,
          },
          {
            name: "Trust root",
            value: <Digest value={trustRootFingerprint} what="the trust root's fingerprint" />,
          },
          { name: "Token ID in the audit log", value: <code>{id}</code> },
        ]}
      />
      <div className="buttons">
        <Button look="primary" onClick={onClose}>
          Done
        </Button>
      </div>
    </Dialog>
  );
}
