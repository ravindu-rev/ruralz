// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState } from "react";
import type { Trust, UnsignedAnchorSet } from "../../api/schema.gen";
import { useNow } from "../../app/context";
import { Button } from "../../ui/Button";
import { Dialog } from "../../ui/Dialog";
import { digestText } from "../../ui/Digest";
import { Choices, Form, TextField } from "../../ui/Form";
import { fromLocalInput, localText } from "../../ui/timeText";
import { SignAnchorSet, saveAnchorSet } from "./AnchorSets";
import { keyStates } from "./keyStates";
import { keysOf, withoutKeys } from "./trust";

/** The choice of a key that no anchor set names anymore. */
const dropped = "dropped";

interface RemovalProps {
  readonly trust: Trust;
  /** The anchor set that the trust root would sign next. */
  readonly next: UnsignedAnchorSet;
  /** Called when the user wants to upload what the trust root signed. */
  readonly onUpload: () => void;
  readonly onClose: () => void;
}

/** Prepares the anchor set of an emergency removal: which keys were stolen, and since when. */
export function Removal({ trust, next, onUpload, onClose }: RemovalProps) {
  const now = useNow();
  const [stolen, setStolen] = useState<ReadonlySet<string>>(new Set());
  const [since, setSince] = useState("");
  const [saved, setSaved] = useState(false);
  const at = fromLocalInput(since);
  const stay = keysOf(next);
  const choices = [
    ...trust.onlineKeys
      .filter(({ keyId }) => stay.has(keyId))
      .toReversed()
      .map(({ keyId, state, created }) => ({
        value: keyId,
        text: `${digestText(keyId)} ${keyStates[state].text.toLowerCase()}, created ${localText(Date.parse(created))}`,
      })),
    // Nodes trust a key that retired until the next anchor set, which leaves it out in any case.
    ...[...keysOf(trust.anchorSet)]
      .filter((keyId) => !stay.has(keyId))
      .map((keyId) => ({
        value: keyId,
        text: `${digestText(keyId)} not held anymore, and still trusted by Nodes`,
      })),
    // Since when it was stolen counts for every key that the set does not list.
    { value: dropped, text: "A key that an earlier anchor set dropped" },
  ];
  if (saved) {
    return (
      <Dialog title="Remove a stolen key" onClose={onClose} wide>
        <p>
          Sign the file on the host that holds the trust root&apos;s key, and upload what the
          command writes. The key is trusted until then.
        </p>
        <SignAnchorSet />
        <div className="buttons">
          <Button onClick={onClose}>Close</Button>
          <Button look="primary" onClick={onUpload}>
            Upload the anchor set
          </Button>
        </div>
      </Dialog>
    );
  }
  return (
    <Dialog title="Remove a stolen key" onClose={onClose} wide>
      <Form
        errors={{
          keys:
            stolen.size === 0
              ? "Choose the stolen key."
              : [...stay].every((keyId) => stolen.has(keyId))
                ? "One key has to stay, to sign with. Rotate the key first."
                : undefined,
          since:
            at === ""
              ? "Enter since when the key may be stolen."
              : Date.parse(at) > now
                ? "This time is yet to come."
                : undefined,
        }}
        onSubmit={() => {
          saveAnchorSet(withoutKeys(next, stolen, at));
          setSaved(true);
        }}
      >
        <p>
          Whoever holds a stolen online key can sign Revisions that Nodes accept. An anchor set
          without it takes the key away from them: Ruralz Control signs everything again with a key
          that stays, at once and in a new store epoch.
        </p>
        <Choices
          name="keys"
          label="Stolen keys"
          empty="No key is held."
          choices={choices.map((choice) => ({ ...choice, refusal: undefined }))}
          chosen={stolen}
          onChange={setStolen}
        />
        <TextField
          name="since"
          label="Stolen since"
          type="datetime-local"
          hint="At the earliest. A Node that accepted something from the key after it does not start with that again."
          value={since}
          onChange={setSince}
        />
        <div className="buttons">
          <Button onClick={onClose}>Cancel</Button>
          <Button type="submit" look="primary">
            Download the set to sign
          </Button>
        </div>
      </Form>
    </Dialog>
  );
}
