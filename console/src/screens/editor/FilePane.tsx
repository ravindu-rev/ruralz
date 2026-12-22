// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useMemo, useState, type ReactNode } from "react";
import { hiddenIn, printable } from "../../api/path";
import type { Content, Edit } from "../../app/drafts";
import { useAPI } from "../../app/resource";
import { StateBadge } from "../../ui/Badge";
import { Button } from "../../ui/Button";
import { sizeText } from "../../ui/count";
import { Loaded } from "../../ui/Loaded";
import { Section } from "../../ui/Page";
import { save } from "../../ui/save";
import { TextEditor, type Position } from "../../ui/TextEditor";
import { Rename, Replace } from "./Add";
import { editState, type OpenBundle } from "./bundle";
import {
  bytesOf,
  changed,
  contentOf,
  editableText,
  encoded,
  endingOf,
  fromField,
  maxEdit,
  toField,
} from "./content";

interface FilePaneProps {
  readonly bundle: OpenBundle;
  readonly path: string;
  /** Where to put the cursor, until it is there. */
  readonly place: Position | undefined;
  readonly onPlaced: () => void;
}

/** One file of a Bundle, to read and to edit. */
export function FilePane(props: FilePaneProps) {
  const { bundle, path } = props;
  // What the edit holds when the file is opened saves reading it, and what is read later stays.
  const [start] = useState(bundle.edits.get(path));
  return start === undefined ? <Read {...props} /> : <File {...props} was={start.was} />;
}

function Read(props: FilePaneProps) {
  const { bundle, path } = props;
  const { environment, at } = bundle;
  const live = useAPI("changes.file", { query: { environment, commit: at.commit, path } });
  return (
    <Loaded what={path} live={live}>
      {(file) => <File {...props} was={contentOf(file)} />}
    </Loaded>
  );
}

interface FileProps extends FilePaneProps {
  /** The file at the commit. */
  readonly was: Content | undefined;
}

/** What a user does to a whole file. */
type Asked = "rename" | "replace";

function File({ bundle, path, place, onPlaced, was }: FileProps) {
  const [asked, setAsked] = useState<Asked>();
  const edit = bundle.edits.get(path);
  const is = edit === undefined ? was : edit.is;
  const put = (content: Content | undefined) => {
    bundle.change((edits) => changed(edits, path, was, content));
  };
  const close = () => {
    setAsked(undefined);
  };
  const state = editState(edit);
  return (
    <Section
      title={printable(path)}
      actions={
        <>
          {is !== undefined && (
            <>
              <Button
                onClick={() => {
                  setAsked("rename");
                }}
              >
                Rename
              </Button>
              <Button
                onClick={() => {
                  setAsked("replace");
                }}
              >
                Replace
              </Button>
              <Button
                onClick={() => {
                  put(undefined);
                }}
              >
                Delete
              </Button>
            </>
          )}
          {edit !== undefined && was !== undefined && (
            <Button
              onClick={() => {
                put(was);
              }}
            >
              {is === undefined ? "Restore" : "Undo the edit"}
            </Button>
          )}
        </>
      }
    >
      {state !== undefined && (
        <p>
          <StateBadge state={state} />
        </p>
      )}
      {is === undefined ? (
        <p className="empty">
          {was === undefined ? "The Bundle has no such file." : "This edit deletes the file."}
        </p>
      ) : (
        <Editable path={path} is={is} edit={edit} place={place} onPlaced={onPlaced} put={put} />
      )}
      {asked === "rename" && is !== undefined && (
        <Rename bundle={bundle} path={path} was={was} is={is} onClose={close} />
      )}
      {asked === "replace" && <Replace bundle={bundle} path={path} was={was} onClose={close} />}
    </Section>
  );
}

interface EditableProps {
  readonly path: string;
  readonly is: Content;
  readonly edit: Edit | undefined;
  readonly place: Position | undefined;
  readonly onPlaced: () => void;
  readonly put: (content: Content) => void;
}

/** The content of a file: a text to edit, or what can be done with any other one. */
function Editable({ path, is, edit, place, onPlaced, put }: EditableProps) {
  const text = editableText(is);
  if (text === undefined) {
    const bytes = bytesOf(is);
    return (
      <>
        <p>
          {bytes > maxEdit
            ? `This file holds ${sizeText(bytes)}, more than the ${sizeText(maxEdit)} of an edit.`
            : `This file holds ${sizeText(bytes)} that are no text, so replace it as a whole.`}
        </p>
        <div className="buttons">
          <Button
            onClick={() => {
              save(new Blob([encoded(is)]), path.split("/").at(-1) ?? path);
            }}
          >
            Download
          </Button>
        </div>
      </>
    );
  }
  // An edited file keeps the line ends that it had.
  const before = edit?.was;
  const file = before !== undefined && "text" in before ? before.text : text;
  return (
    <>
      <TextNotes text={text} />
      <TextEditor
        name={path}
        value={toField(text)}
        at={place}
        onPlaced={onPlaced}
        onChange={(value) => {
          put({ text: fromField(value, file) });
        }}
      />
    </>
  );
}

/** What a text field cannot show of a text, or would change of it. */
function TextNotes({ text }: { text: string }) {
  const hidden = useMemo(() => hiddenIn(text), [text]);
  const notes: ReactNode[] = [];
  if (endingOf(text) === undefined) {
    notes.push(
      "Some of its lines end as on Windows and some do not. An edit here ends all of them with a line feed.",
    );
  }
  if (hidden !== undefined) {
    notes.push(
      <>
        Line {hidden.line} holds <code>{hidden.code}</code>, a character that the field does not
        show or shows as a space.
      </>,
    );
  }
  return notes.map((note, index) => (
    <p key={index} className="notice warn">
      <span>{note}</span>
    </p>
  ));
}
