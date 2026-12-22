// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState } from "react";
import { useServices } from "../../app/context";
import type { Content } from "../../app/drafts";
import { useTask } from "../../app/task";
import { toEditor } from "../../control/places";
import { Button } from "../../ui/Button";
import { sizeText } from "../../ui/count";
import { Dialog } from "../../ui/Dialog";
import { Failure } from "../../ui/Failure";
import { FileField, Form, TextField } from "../../ui/Form";
import { isTaken, vacate, type OpenBundle } from "./bundle";
import { changed, decoded, maxEdit, pathRefusal } from "./content";

/** Returns why a file of the user's device cannot be part of an edit. */
function fileRefusal(file: File | undefined): string | undefined {
  return file !== undefined && file.size > maxEdit
    ? `An edit holds at most ${sizeText(maxEdit)}, and this file ${sizeText(file.size)}.`
    : undefined;
}

/** Returns why a file cannot be put at a path of a Bundle. */
function spotRefusal(bundle: OpenBundle, path: string): string | undefined {
  return (
    pathRefusal(path) ??
    (isTaken(bundle, path) === true ? "The Bundle has a file there already." : undefined)
  );
}

/** Reads a file of the user's device. */
async function contentIn(file: File): Promise<Content> {
  return decoded(new Uint8Array(await file.arrayBuffer()));
}

interface DialogProps {
  readonly bundle: OpenBundle;
  readonly onClose: () => void;
}

/** Adds a file to a Bundle, an empty one or one of the user's device, and opens it. */
export function Add({ bundle, onClose }: DialogProps) {
  const { client, router } = useServices();
  const [path, setPath] = useState("");
  const [file, setFile] = useState<File>();
  const { run, busy, error } = useTask(async (wanted: string, from: File | undefined) => {
    const was = await vacate(client, bundle, wanted);
    const is = from === undefined ? { text: "" } : await contentIn(from);
    bundle.change((edits) => changed(edits, wanted, was, is));
    onClose();
    router.navigate(toEditor(bundle.environment, wanted));
  });
  const wanted = path.trim();
  return (
    <Dialog title="Add a file" busy={busy} onClose={onClose}>
      <Form
        errors={{ path: spotRefusal(bundle, wanted), file: fileRefusal(file) }}
        onSubmit={() => {
          run(wanted, file);
        }}
      >
        <TextField
          name="path"
          label="Path"
          hint={`From ${bundle.at.directory}/ on, such as routes/orders.yaml.`}
          value={path}
          onChange={setPath}
          code
        />
        <FileField
          name="file"
          label="Content"
          hint="A file of your device. Without one the new file is empty."
          onChange={(chosen) => {
            setFile(chosen);
            if (chosen !== undefined && wanted === "") {
              setPath(chosen.name);
            }
          }}
        />
        {error !== undefined && <Failure error={error} />}
        <div className="buttons">
          <Button onClick={onClose}>Cancel</Button>
          <Button type="submit" look="primary" busy={busy}>
            Add
          </Button>
        </div>
      </Form>
    </Dialog>
  );
}

/** What a dialog about one file of the Bundle gets. */
interface FileDialogProps extends DialogProps {
  readonly path: string;
  /** The file at the commit, and as the edit leaves it. */
  readonly was: Content | undefined;
}

/** Puts a file of the user's device in place of one of the Bundle. */
export function Replace({ bundle, path, was, onClose }: FileDialogProps) {
  const [file, setFile] = useState<File>();
  const { run, busy, error } = useTask(async (from: File) => {
    const is = await contentIn(from);
    bundle.change((edits) => changed(edits, path, was, is));
    onClose();
  });
  return (
    <Dialog title={`Replace ${path}`} busy={busy} onClose={onClose}>
      <Form
        errors={{ file: file === undefined ? "Choose a file." : fileRefusal(file) }}
        onSubmit={() => {
          if (file !== undefined) {
            run(file);
          }
        }}
      >
        <FileField name="file" label="A file of your device" onChange={setFile} />
        {error !== undefined && <Failure error={error} />}
        <div className="buttons">
          <Button onClick={onClose}>Cancel</Button>
          <Button type="submit" look="primary" busy={busy}>
            Replace
          </Button>
        </div>
      </Form>
    </Dialog>
  );
}

/** Moves a file of a Bundle to another path, and follows it there. */
export function Rename({
  bundle,
  path: from,
  was,
  is,
  onClose,
}: FileDialogProps & { readonly is: Content }) {
  const { client, router } = useServices();
  const [path, setPath] = useState(from);
  const { run, busy, error } = useTask(async (to: string) => {
    const there = await vacate(client, bundle, to);
    bundle.change((edits) => changed(changed(edits, from, was, undefined), to, there, is));
    onClose();
    router.navigate(toEditor(bundle.environment, to), { replace: true });
  });
  const to = path.trim();
  return (
    <Dialog title={`Rename ${from}`} busy={busy} onClose={onClose}>
      <Form
        errors={{ path: to === from ? "Enter another path." : spotRefusal(bundle, to) }}
        onSubmit={() => {
          run(to);
        }}
      >
        <TextField name="path" label="New path" value={path} onChange={setPath} code />
        {error !== undefined && <Failure error={error} />}
        <div className="buttons">
          <Button onClick={onClose}>Cancel</Button>
          <Button type="submit" look="primary" busy={busy}>
            Rename
          </Button>
        </div>
      </Form>
    </Dialog>
  );
}
