// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useMemo, useState } from "react";
import { printable } from "../../api/path";
import { useServices } from "../../app/context";
import { toEditor } from "../../control/places";
import { StateBadge } from "../../ui/Badge";
import { Button } from "../../ui/Button";
import { countText, numberText, sizeText } from "../../ui/count";
import { Form, TextField } from "../../ui/Form";
import { Link } from "../../ui/Link";
import { Search, matches } from "../../ui/Search";
import { useMore } from "../../ui/Table";
import { Add } from "./Add";
import { comparePaths, editState, type OpenBundle } from "./bundle";
import { bytesOf, pathRefusal } from "./content";

interface FilesProps {
  readonly bundle: OpenBundle;
  /** The file that is open, empty for none. */
  readonly open: string;
}

/** The files of a Bundle, those that the edit adds among them, each a link that opens it. */
export function Files({ bundle, open }: FilesProps) {
  const { environment, at, edits } = bundle;
  const [filter, setFilter] = useState("");
  const [adding, setAdding] = useState(false);
  const listed = useMemo(() => new Set(at.files.map(({ path }) => path)), [at]);
  const added = [...edits.keys()].filter((path) => !listed.has(path)).join("\n");
  const files = useMemo(() => {
    const more = added === "" ? [] : added.split("\n");
    return [...at.files, ...more.map((path) => ({ path, bytes: 0 }))].sort((a, b) =>
      comparePaths(a.path, b.path),
    );
  }, [at, added]);
  const found = files.filter(({ path }) => matches(filter, path));
  const { shown, more } = useMore(found);
  return (
    <section className="files" aria-label="Files">
      <div className="toolbar">
        <Search label="Filter the files by path" value={filter} onChange={setFilter} />
        <Button
          onClick={() => {
            setAdding(true);
          }}
        >
          Add a file
        </Button>
      </div>
      {adding && (
        <Add
          bundle={bundle}
          onClose={() => {
            setAdding(false);
          }}
        />
      )}
      {found.length === 0 ? (
        <p className="empty">
          {files.length === 0 ? "The Bundle has no file." : "No file matches."}
        </p>
      ) : (
        <ul>
          {shown.map(({ path, bytes }) => {
            const edit = edits.get(path);
            const state = editState(edit);
            const size = edit?.is === undefined ? bytes : bytesOf(edit.is);
            return (
              <li key={path}>
                <Link to={toEditor(environment, path)} current={path === open}>
                  {printable(path)}
                </Link>{" "}
                {state !== undefined && (
                  <>
                    <StateBadge state={state} />{" "}
                  </>
                )}
                <span className="hint">{sizeText(size)}</span>
              </li>
            );
          })}
        </ul>
      )}
      {more}
      {at.truncated === true && <Unlisted environment={environment} shown={at.files.length} />}
    </section>
  );
}

/** Opens a file by its path, for a Bundle with more of them than the API lists. */
function Unlisted({ environment, shown }: { environment: string; shown: number }) {
  const { router } = useServices();
  const [path, setPath] = useState("");
  const refusal = pathRefusal(path.trim());
  return (
    <Form
      label="Open a file by its path"
      errors={refusal === undefined ? {} : { path: refusal }}
      onSubmit={() => {
        router.navigate(toEditor(environment, path.trim()));
      }}
    >
      <p className="hint">
        The list ends after {countText(shown, "file")}: the Bundle has more than {numberText(shown)}
        .
      </p>
      <TextField name="path" label="Path of another file" value={path} onChange={setPath} code />
      <div className="buttons">
        <Button type="submit">Open</Button>
      </div>
    </Form>
  );
}
