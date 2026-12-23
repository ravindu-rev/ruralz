// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState } from "react";
import { ProblemError, UnreachableError } from "../../api/errors";
import { printable } from "../../api/path";
import type { WriteBack } from "../../api/schema.gen";
import { useAction } from "../../app/action";
import { refText } from "../../control/source";
import { Button } from "../../ui/Button";
import { CopyButton } from "../../ui/Copy";
import { sizeText } from "../../ui/count";
import { Dialog } from "../../ui/Dialog";
import { Failure } from "../../ui/Failure";
import { Form, TextAreaField } from "../../ui/Form";
import { useMore } from "../../ui/Table";
import { editState, type OpenBundle } from "./bundle";
import { foundText, type Check } from "./check";
import { editedFiles, pathsOf } from "./content";

/** The longest a submission waits for its answer, which a fetch and a push precede (target). */
const submitTimeout = 120_000;

/** The most bytes of a commit message (target). */
const maxMessage = 16 << 10;

/** Returns why a text cannot be the message of a commit. */
export function messageRefusal(message: string): string | undefined {
  if (message.trim() === "") {
    return "Say what the edit does.";
  }
  if (new Blob([message.trim()]).size > maxMessage) {
    return `At most ${sizeText(maxMessage)}.`;
  }
  return /(?![\n\t])\p{Cc}/u.test(message) ? "It holds a control character." : undefined;
}

interface SubmitProps {
  readonly bundle: OpenBundle;
  readonly check: Check;
  readonly onDone: (written: WriteBack) => void;
  readonly onClose: () => void;
}

/** Asks for the commit message of an edit and pushes it to a branch of its own. */
export function Submit({ bundle, check, onDone, onClose }: SubmitProps) {
  const { environment, at, edits } = bundle;
  const [message, setMessage] = useState("");
  const { run, busy, error } = useAction("changes.create", onDone, { timeout: submitTimeout });
  const { shown, more } = useMore(pathsOf(edits));
  return (
    <Dialog title="Submit the edit" busy={busy} onClose={onClose}>
      <Form
        errors={{ message: messageRefusal(message) }}
        onSubmit={() => {
          run(
            { body: { environment, base: at.commit, files: editedFiles(edits), message } },
            `Submit the edit of ${environment}`,
          );
        }}
      >
        <p>
          Ruralz Control commits these files for you and pushes them to a new branch of{" "}
          <code>{printable(at.url)}</code>. They reach the Nodes only once that branch is merged
          into {printable(at.branch)}.
        </p>
        <ul className="lines">
          {shown.map((path) => (
            <li key={path}>
              {editState(edits.get(path))?.text} <code>{printable(path)}</code>
            </li>
          ))}
        </ul>
        {more}
        <Judged check={check} />
        <TextAreaField
          name="message"
          label="Commit message"
          hint="A title of one line. More may follow after an empty line."
          value={message}
          onChange={setMessage}
        />
        {error !== undefined && (
          <Failure error={error}>
            {error instanceof UnreachableError && (
              <span>It may be pushed all the same: the audit log tells.</span>
            )}
            {error instanceof ProblemError && error.code === "RZ-CP-012" && (
              <span>
                If the branch changed a file of the edit, close this, take in the newest commit and
                submit the edit again.
              </span>
            )}
          </Failure>
        )}
        <div className="buttons">
          <Button onClick={onClose}>Cancel</Button>
          <Button type="submit" look="primary" busy={busy}>
            Submit
          </Button>
        </div>
      </Form>
    </Dialog>
  );
}

/** What the last check says of an edit that is about to be submitted. */
function Judged({ check: { last, due } }: { check: Check }) {
  if (due || last === undefined) {
    return <p className="notice warn">The edit as it is now is not checked yet.</p>;
  }
  const { valid, diagnostics } = last.answer;
  return valid ? null : (
    <p className="notice warn">
      <span>
        The check found {foundText(diagnostics)}. You can submit it all the same: the checks of its
        pull request judge it.
      </span>
    </p>
  );
}

interface SubmittedProps {
  readonly written: WriteBack;
  readonly onClose: () => void;
}

/** Where a submitted edit is, and what is left to do with it. */
export function Submitted({ written: { commit, branch, url }, onClose }: SubmittedProps) {
  return (
    <div className="notice ok" role="status">
      <div>
        <p>
          Pushed commit <code title={commit}>{refText(commit)}</code> to branch{" "}
          <code>{branch}</code> of <code>{printable(url)}</code>{" "}
          <CopyButton text={branch} what="the branch" />
        </p>
        <p className="hint">
          Open a pull request from it. The Nodes get the change after its merge.
        </p>
      </div>
      <Button look="quiet" onClick={onClose}>
        Dismiss
      </Button>
    </div>
  );
}
