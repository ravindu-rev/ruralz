// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useDeferredValue } from "react";
import { printable } from "../../api/path";
import type { Content, Edit } from "../../app/drafts";
import { toEditor } from "../../control/places";
import { StateBadge } from "../../ui/Badge";
import { Button } from "../../ui/Button";
import { sizeText } from "../../ui/count";
import { LineDiff } from "../../ui/LineDiff";
import { Link } from "../../ui/Link";
import { Section } from "../../ui/Page";
import { useMore } from "../../ui/Table";
import { editState, type OpenBundle } from "./bundle";
import { bytesOf, changed, editableText, pathsOf } from "./content";

/** The files that an edit changes, each with the lines that differ from the commit's. */
export function Edits({ bundle }: { bundle: OpenBundle }) {
  // Typing goes first: the lines are compared when the browser has time for it.
  const edits = useDeferredValue(bundle.edits);
  const { shown, more } = useMore(pathsOf(edits));
  return (
    <Section title="Edited files">
      {edits.size === 0 && <p className="empty">No file is edited.</p>}
      {shown.map((path) => {
        const edit = edits.get(path);
        return edit !== undefined && <Edited key={path} bundle={bundle} path={path} edit={edit} />;
      })}
      {more}
    </Section>
  );
}

interface EditedProps {
  readonly bundle: OpenBundle;
  readonly path: string;
  readonly edit: Edit;
}

function Edited({ bundle, path, edit }: EditedProps) {
  const { was, is, contested } = edit;
  const state = editState(edit);
  const undo = () => {
    bundle.change((edits) => changed(edits, path, was, was));
  };
  return (
    <section className="edited" aria-label={path}>
      <div className="title">
        <div className="badges">
          <h3>
            <Link to={toEditor(bundle.environment, path)}>{printable(path)}</Link>
          </h3>
          {state !== undefined && <StateBadge state={state} />}
        </div>
        {contested !== true && (
          <div className="buttons">
            <Button look="quiet" label={`Undo the edit of ${path}`} onClick={undo}>
              Undo
            </Button>
          </div>
        )}
      </div>
      {contested === true && (
        <div className="notice warn">
          <span>
            The branch changed this file after your edit began. Below is what your version makes of
            the branch&apos;s.
          </span>
          <Button
            label={`Keep your version of ${path}`}
            onClick={() => {
              bundle.change((edits) => new Map(edits).set(path, { was, is }));
            }}
          >
            Keep yours
          </Button>
          <Button label={`Take the branch's version of ${path}`} onClick={undo}>
            Take the branch&apos;s
          </Button>
        </div>
      )}
      <Difference path={path} was={was} is={is} />
    </section>
  );
}

/** What an edit changes of a file: its lines, or its size where it is no text. */
function Difference({
  path,
  was,
  is,
}: {
  readonly path: string;
  readonly was: Content | undefined;
  readonly is: Content | undefined;
}) {
  const before = was === undefined ? "" : editableText(was);
  const after = is === undefined ? "" : editableText(is);
  if (before === undefined || after === undefined) {
    const [old, new_] = [was, is].map((content) =>
      content === undefined ? "no file" : sizeText(bytesOf(content)),
    );
    return (
      <p>
        No text to compare: {old} before, {new_} after.
      </p>
    );
  }
  return before === after ? (
    <p>An empty file.</p>
  ) : (
    <LineDiff name={path} before={before} after={after} />
  );
}
