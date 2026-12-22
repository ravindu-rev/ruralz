// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState } from "react";
import type { Trust } from "../../api/schema.gen";
import { useAction } from "../../app/action";
import { useRefusal, useServices } from "../../app/context";
import { liveEvery, useAPI } from "../../app/resource";
import { Led } from "../../control/Findings";
import { useHoldRefusal } from "../../control/hold";
import { StateBadge } from "../../ui/Badge";
import { Button } from "../../ui/Button";
import { Confirm } from "../../ui/Confirm";
import { Digest, digestText } from "../../ui/Digest";
import { Facts } from "../../ui/Facts";
import { Section } from "../../ui/Page";
import { Table } from "../../ui/Table";
import { Time } from "../../ui/Time";
import { AcceptedAnchorSet, NextAnchorSet } from "./AnchorSets";
import { keyStates } from "./keyStates";
import { Removal } from "./Removal";
import { keysOf, unpinned, type SignedKind } from "./trust";
import { Upload } from "./Upload";

/** What a dialog of the screen is about. */
type Asked = "rotate" | "remove" | SignedKind;

/** The keys that Nodes trust: the online keys, the anchor sets that list them, and their root. */
export function Keys() {
  const live = useAPI("trust.get", {}, liveEvery);
  const { notices } = useServices();
  const [asked, setAsked] = useState<Asked>();
  const close = () => {
    setAsked(undefined);
  };
  const done = (text: string) => {
    notices.done(text);
    close();
    live.settle();
  };
  const trust = live.data;
  return (
    <>
      <Led what="the keys" live={live}>
        {(is) => (
          <>
            <Unsigned trust={is} />
            <OnlineKeys
              trust={is}
              onRotate={() => {
                setAsked("rotate");
              }}
            />
            <NextAnchorSet
              trust={is}
              onRemove={() => {
                setAsked("remove");
              }}
              onUpload={() => {
                setAsked("anchor-set");
              }}
            />
            <AcceptedAnchorSet trust={is} />
            <TrustRoot
              trust={is}
              onUpload={() => {
                setAsked("root-link");
              }}
            />
          </>
        )}
      </Led>
      {asked === "rotate" && trust !== undefined && (
        <Rotate trust={trust} onDone={done} onClose={close} />
      )}
      {asked === "remove" && trust?.nextAnchorSet !== undefined && (
        <Removal
          trust={trust}
          next={trust.nextAnchorSet}
          onUpload={() => {
            setAsked("anchor-set");
          }}
          onClose={close}
        />
      )}
      {(asked === "anchor-set" || asked === "root-link") && trust !== undefined && (
        <Upload key={asked} kind={asked} trust={trust} onDone={done} onClose={close} />
      )}
    </>
  );
}

/** Tells that nothing can be signed, and why. */
function Unsigned({ trust: { activeKeyId, anchorSet } }: { trust: Trust }) {
  return (
    activeKeyId === undefined && (
      <div className="notice bad">
        <span>
          {anchorSet === undefined
            ? "No anchor set is accepted yet"
            : "The accepted anchor set lists no online key that Ruralz Control holds"}
          , so nothing can be signed and no Node receives a Revision. Have the trust root sign the
          next anchor set, and upload it.
        </span>
      </div>
    )
  );
}

interface OnlineKeysProps {
  readonly trust: Trust;
  readonly onRotate: () => void;
}

function OnlineKeys({ trust: { onlineKeys, anchorSet }, onRotate }: OnlineKeysProps) {
  const trusted = keysOf(anchorSet);
  const held = useHoldRefusal() !== undefined;
  return (
    <Section
      title="Online keys"
      actions={
        <Button refusal={useRefusal("trust.rotate")} onClick={onRotate}>
          Rotate the key
        </Button>
      }
    >
      <p>Ruralz Control signs with one of these keys whatever it sends to a Node.</p>
      {held && onlineKeys.some(({ state }) => state === "pending") && (
        <div className="notice info">
          <span>The restore hold is on, so the pending key waits until an admin confirms it.</span>
        </div>
      )}
      <Table
        caption="Online keys, newest first"
        rows={onlineKeys.toReversed()}
        rowKey={({ keyId }) => keyId}
        empty="No online key is held."
        room={64}
        columns={[
          {
            name: "Key",
            names: true,
            cell: ({ keyId }) => <Digest value={keyId} what="the key's ID" />,
          },
          {
            name: "State",
            cell: ({ state }) => (
              <>
                <StateBadge state={keyStates[state]} /> {keyStates[state].meaning}
              </>
            ),
          },
          { name: "Nodes trust it", cell: ({ keyId }) => (trusted.has(keyId) ? "Yes" : "No") },
          { name: "Created", cell: ({ created }) => <Time value={created} /> },
          {
            name: "Held in",
            cell: ({ external }) => (external ? "The external signer" : "The Control Store"),
          },
        ]}
      />
    </Section>
  );
}

interface AskProps {
  readonly trust: Trust;
  readonly onDone: (text: string) => void;
  readonly onClose: () => void;
}

/** Asks before the next online key is created, or recorded for an external signer. */
function Rotate({ trust: { onlineKeys }, onDone, onClose }: AskProps) {
  const rotate = useAction("trust.rotate", ({ keyId }) => {
    onDone(
      onlineKeys.some((key) => key.keyId === keyId)
        ? `The signer still names online key ${digestText(keyId)}, which waits for an anchor set already.`
        : `Online key ${digestText(keyId)} waits for an anchor set that adds it.`,
    );
  });
  const waiting = onlineKeys.find(({ state }) => state === "new");
  return (
    <Confirm
      title="Rotate the online key"
      action="Create the next key"
      busy={rotate.busy}
      error={rotate.error}
      onConfirm={() => {
        rotate.run({}, "Rotate the online key");
      }}
      onClose={onClose}
    >
      <p>
        Ruralz Control creates the next online key. It takes over once the trust root signed an
        anchor set that adds it, the set is uploaded and every connected Node has it. The key that
        signs now then retires by itself.
      </p>
      {onlineKeys.some(({ external }) => external) && (
        <p>
          An external signer holds the keys: create the next one there and restart Ruralz Control
          first, since this only records the key that the signer names.
        </p>
      )}
      {waiting !== undefined && (
        <p>
          Key <code>{digestText(waiting.keyId)}</code> waits for an anchor set already. Create
          another one only when nobody should trust that one.
        </p>
      )}
    </Confirm>
  );
}

interface TrustRootProps {
  readonly trust: Trust;
  readonly onUpload: () => void;
}

/** The trust root, whose key never enters Ruralz Control, and the roots before it. */
function TrustRoot({ trust, onUpload }: TrustRootProps) {
  const { roots, trustRootFingerprint, serverCaFingerprint } = trust;
  return (
    <Section
      title="Trust root"
      actions={
        <Button
          refusal={useRefusal("trust.root-links.create") ?? unpinned(trust)}
          onClick={onUpload}
        >
          Upload a root link
        </Button>
      }
    >
      <p>
        The trust root signs the anchor sets, on a host of its own that holds its key. Another root
        takes its place through a root link, the next root&apos;s public key signed by the one
        before it. A Node&apos;s first connection trusts what these fingerprints name.
      </p>
      <Facts
        facts={[
          {
            name: "Trust root",
            value:
              trustRootFingerprint === undefined ? (
                <span className="none">None pinned</span>
              ) : (
                <Digest value={trustRootFingerprint} what="the trust root's fingerprint" />
              ),
          },
          {
            name: "Server CA",
            value: serverCaFingerprint !== undefined && (
              <Digest value={serverCaFingerprint} what="the server CA's fingerprint" />
            ),
          },
        ]}
      />
      {roots.length > 1 && (
        <Table
          caption="Trust roots, newest first"
          rows={roots.toReversed()}
          rowKey={({ keyId }) => keyId}
          empty=""
          columns={[
            {
              name: "Root",
              names: true,
              cell: ({ keyId }) => <Digest value={keyId} what="the root's ID" />,
            },
            {
              name: "Signs since",
              cell: ({ since }) =>
                since === undefined ? "The first ruralz control serve" : <Time value={since} />,
            },
          ]}
        />
      )}
    </Section>
  );
}
