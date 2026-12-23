// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Trust, UnsignedAnchorSet } from "../../api/schema.gen";
import { useRefusal } from "../../app/context";
import { Badge } from "../../ui/Badge";
import { Button } from "../../ui/Button";
import { countText } from "../../ui/count";
import { Digest } from "../../ui/Digest";
import { Facts } from "../../ui/Facts";
import { Json } from "../../ui/Json";
import { Section } from "../../ui/Page";
import { save } from "../../ui/save";
import { Secret } from "../../ui/Secret";
import { Time } from "../../ui/Time";
import { changesOf, isUnchanged, jsonFile, unpinned, type SetChanges } from "./trust";

/** The name of the file with the anchor set to sign next. */
const anchorSetFile = "anchor-set.json";

/** How the trust root signs the file of an anchor set, on its own host. */
export function SignAnchorSet() {
  return (
    <Secret
      label="Sign"
      value={`ruralz trust sign ${anchorSetFile} --root-key-file FILE --output-file anchor-set.signed.json`}
    />
  );
}

/** Gives the user the file of an anchor set to sign. */
export function saveAnchorSet(set: UnsignedAnchorSet): void {
  save(jsonFile(set), anchorSetFile);
}

interface NextAnchorSetProps {
  readonly trust: Trust;
  readonly onRemove: () => void;
  readonly onUpload: () => void;
}

/** The anchor set that the trust root is to sign next, with how it gets to Ruralz Control. */
export function NextAnchorSet({ trust, onRemove, onUpload }: NextAnchorSetProps) {
  const { nextAnchorSet: next, anchorSet: accepted } = trust;
  const refusal = useRefusal("trust.anchor-sets.create") ?? unpinned(trust);
  if (next === undefined) {
    return (
      <Section title="Next anchor set">
        <p className="empty">
          There is nothing to sign yet: Ruralz Control holds no online key or no server CA.
        </p>
      </Section>
    );
  }
  const changes = changesOf(next, accepted);
  const settled = isUnchanged(changes);
  return (
    <Section
      title="Next anchor set"
      actions={
        <>
          <Button
            look={settled ? "plain" : "primary"}
            onClick={() => {
              saveAnchorSet(next);
            }}
          >
            Download it to sign
          </Button>
          <Button refusal={refusal} onClick={onUpload}>
            Upload an anchor set
          </Button>
          {accepted !== undefined && (
            <Button refusal={refusal} onClick={onRemove}>
              Remove a stolen key
            </Button>
          )}
        </>
      }
    >
      {settled ? (
        <p>The accepted anchor set holds all of this already, so nothing waits to be signed.</p>
      ) : (
        <>
          <p>Nothing of this holds before the trust root signs it and the file is uploaded:</p>
          <Changes changes={changes} />
        </>
      )}
      <p>
        Download the file, sign it on the host that holds the trust root&apos;s key, and upload what
        the command writes.
      </p>
      <SignAnchorSet />
    </Section>
  );
}

/** What an anchor set changes about the accepted one, a line each. */
export function Changes({ changes }: { changes: SetChanges }) {
  const { adds, drops, opens, serverCa, policy, compromisedSince } = changes;
  if (isUnchanged(changes)) {
    return "Nothing";
  }
  return (
    <ul className="lines">
      {adds.map((id) => (
        <li key={id}>
          Adds online key <Digest value={id} what="the ID of the key it adds" />
        </li>
      ))}
      {drops.map((id) => (
        <li key={id}>
          Drops online key <Digest value={id} what="the ID of the key it drops" />
        </li>
      ))}
      {serverCa && <li>Names another server CA</li>}
      {policy && <li>Brings another Plugin trust policy</li>}
      {compromisedSince !== undefined && (
        <li>
          Has Nodes refuse what a key outside it signed after <Time value={compromisedSince} />
        </li>
      )}
      {opens && <li>Opens a new store epoch, so everything is signed again</li>}
    </ul>
  );
}

/** The anchor set that Nodes trust. */
export function AcceptedAnchorSet({ trust }: { trust: Trust }) {
  const { anchorSet, signedAnchorSet, onlineKeys } = trust;
  if (anchorSet === undefined) {
    return (
      <Section title="Accepted anchor set">
        <p className="empty">None yet.</p>
      </Section>
    );
  }
  const { version, storeEpoch, serverCaFingerprint, pluginTrustPolicy, compromisedSince } =
    anchorSet;
  const held = new Set(onlineKeys.map(({ keyId }) => keyId));
  return (
    <Section title="Accepted anchor set">
      <Facts
        facts={[
          { name: "Signed", value: <Time value={version} /> },
          {
            name: "By trust root",
            value: signedAnchorSet !== undefined && (
              <Digest value={signedAnchorSet.keyId} what="the ID of the root that signed it" />
            ),
          },
          {
            name: "Store epoch",
            value: storeEpoch === version ? "Opened by this set" : <Time value={storeEpoch} />,
          },
          {
            name: "Online keys",
            value: (
              <ul className="lines">
                {anchorSet.onlineKeys.map(({ keyId }) => (
                  <li key={keyId}>
                    <Digest value={keyId} what="the ID of a trusted online key" />{" "}
                    {!held.has(keyId) && <Badge tone="neutral">Not held anymore</Badge>}
                  </li>
                ))}
              </ul>
            ),
          },
          {
            name: "Server CA",
            value: (
              <Digest value={serverCaFingerprint} what="the fingerprint of the trusted server CA" />
            ),
          },
          {
            name: "Compromised since",
            value: compromisedSince !== undefined && (
              <>
                <Time value={compromisedSince} />, for every key outside this set
              </>
            ),
          },
          { name: "Plugin trust policy", value: <PluginTrust policy={pluginTrustPolicy} /> },
        ]}
      />
    </Section>
  );
}

function lengthOf(value: unknown): number {
  return Array.isArray(value) ? value.length : 0;
}

/** Which Plugins Nodes trust, in short and in full. */
function PluginTrust({ policy }: { policy: Readonly<Record<string, unknown>> | undefined }) {
  if (policy === undefined) {
    return "None, so Nodes refuse every Plugin";
  }
  const { mode = "enforce", identities, keys } = policy;
  return (
    <details>
      <summary>
        <code>{String(mode)}</code>, {countText(lengthOf(identities), "identity", "identities")} and{" "}
        {countText(lengthOf(keys), "key")}
      </summary>
      <Json value={policy} />
    </details>
  );
}
