// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useEffect, useState } from "react";
import { asError } from "../../api/errors";
import type { Trust } from "../../api/schema.gen";
import { useAction } from "../../app/action";
import { Badge } from "../../ui/Badge";
import { Button } from "../../ui/Button";
import { overText, sizeText } from "../../ui/count";
import { Dialog } from "../../ui/Dialog";
import { Digest } from "../../ui/Digest";
import { Facts } from "../../ui/Facts";
import { Failure } from "../../ui/Failure";
import { FileField, Form } from "../../ui/Form";
import { Time } from "../../ui/Time";
import { Changes } from "./AnchorSets";
import {
  changesOf,
  isNewer,
  maxSignedFile,
  readSignedFile,
  signerAfter,
  type NextSigner,
  type SignedContent,
  type SignedFile,
  type SignedKind,
} from "./trust";

/** What the dialog says of each kind of file. */
const texts: Readonly<Record<SignedKind, { title: string; about: string; done: string }>> = {
  "anchor-set": {
    title: "Upload an anchor set",
    about:
      "Choose the file that ruralz trust sign wrote for the anchor set. Every Node receives the set once it is accepted.",
    done: "The anchor set is accepted.",
  },
  "root-link": {
    title: "Upload a root link",
    about:
      "Choose the file that ruralz trust sign wrote for the key of the next trust root. Once it is accepted, only that root signs anchor sets.",
    done: "The root link is accepted.",
  },
};

interface UploadProps {
  readonly kind: SignedKind;
  readonly trust: Trust;
  /** Called with what was accepted, as a sentence. */
  readonly onDone: (text: string) => void;
  readonly onClose: () => void;
}

/** Uploads what the trust root signed, once the user saw what the file holds. */
export function Upload({ kind, trust, onDone, onClose }: UploadProps) {
  const [chosen, setChosen] = useState<File>();
  const { file, error: unread } = useSignedFile(chosen, kind);
  const { title, about, done } = texts[kind];
  const accepted = () => {
    onDone(done);
  };
  const sets = useAction("trust.anchor-sets.create", accepted);
  const links = useAction("trust.root-links.create", accepted);
  const { run, busy, error } = kind === "anchor-set" ? sets : links;
  return (
    <Dialog title={title} busy={busy} onClose={onClose} wide>
      <Form
        errors={{ file: file === undefined ? "Choose a file of ruralz trust sign." : undefined }}
        onSubmit={() => {
          if (file !== undefined) {
            run({ body: file.signed }, title);
          }
        }}
      >
        <p>{about}</p>
        <FileField name="file" label="Signed file" onChange={setChosen} accept=".json" />
        {unread !== undefined && <Failure error={unread} />}
        {file !== undefined && (
          <Preview content={file.content} signer={file.signed.keyId} trust={trust} />
        )}
        {error !== undefined && <Failure error={error} />}
        <div className="buttons">
          <Button onClick={onClose}>Cancel</Button>
          <Button type="submit" look="primary" busy={busy}>
            Upload
          </Button>
        </div>
      </Form>
    </Dialog>
  );
}

/** What became of a file that the user chose. */
interface Read {
  readonly file?: SignedFile;
  readonly error?: Error;
}

/** Reads the file that the user chose last. */
function useSignedFile(chosen: File | undefined, kind: SignedKind): Read {
  const [read, setRead] = useState<Read & { readonly of: File }>();
  useEffect(() => {
    if (chosen === undefined) {
      return undefined;
    }
    let current = true;
    const take = (is: Read) => {
      if (current) {
        setRead({ of: chosen, ...is });
      }
    };
    signedFileIn(chosen, kind).then(
      (file) => {
        take({ file });
      },
      (thrown: unknown) => {
        take({ error: asError(thrown) });
      },
    );
    return () => {
      current = false;
    };
  }, [chosen, kind]);
  return read !== undefined && read.of === chosen ? read : {};
}

async function signedFileIn(file: File, kind: SignedKind): Promise<SignedFile> {
  if (file.size > maxSignedFile) {
    throw new Error(
      `A signed file holds at most ${sizeText(maxSignedFile)}, and this one ${overText(file.size, maxSignedFile)}.`,
    );
  }
  return readSignedFile(await file.text(), kind);
}

interface PreviewProps {
  readonly content: SignedContent;
  /** The ID of the key that signed the file. */
  readonly signer: string;
  readonly trust: Trust;
}

/** What the chosen file would change. Ruralz Control verifies it once it is uploaded. */
function Preview({ content, signer, trust }: PreviewProps) {
  const root = {
    name: "By trust root",
    value: (
      <>
        <Digest value={signer} what="the ID of the root that signed the file" />{" "}
        {signer !== trust.trustRootFingerprint && <Badge tone="bad">Not the newest root</Badge>}
      </>
    ),
  };
  if (content.kind === "root-link") {
    const { link, next } = content;
    return (
      <Facts
        facts={[
          { name: "Signed", value: <Time value={link.version} /> },
          root,
          {
            name: "Next trust root",
            value: <Digest value={next} what="the ID of the next root" />,
          },
        ]}
      />
    );
  }
  const { set } = content;
  const changes = changesOf(set, trust.anchorSet);
  return (
    <Facts
      facts={[
        {
          name: "Signed",
          value: (
            <>
              <Time value={set.version} />{" "}
              {!isNewer(set, trust.anchorSet) && (
                <Badge tone="bad">Not newer than the accepted one</Badge>
              )}
            </>
          ),
        },
        root,
        {
          name: "Store epoch",
          value: !changes.opens && set.storeEpoch !== trust.storeEpoch && (
            <Badge tone="bad">Not the current one</Badge>
          ),
        },
        { name: "It changes", value: <Changes changes={changes} /> },
        { name: "Signs then", value: <Signer signer={signerAfter(trust, set)} /> },
      ]}
    />
  );
}

/** When an online key signs. */
const moments = {
  now: "as now",
  "at once": "at once",
  "once Nodes have it": "once every connected Node has the set",
} as const;

/** Which online key signs once the set is accepted, and when. */
function Signer({ signer }: { signer: NextSigner }) {
  return signer.when === "never" ? (
    <Badge tone="bad">No key that Ruralz Control holds</Badge>
  ) : (
    <>
      <Digest value={signer.keyId} what="the ID of the key that signs then" />{" "}
      {moments[signer.when]}
    </>
  );
}
