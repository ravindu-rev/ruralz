// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState, type ReactNode } from "react";
import { printable } from "../../api/path";
import type { WriteBack } from "../../api/schema.gen";
import { usePrincipal, useRefusal, useServices } from "../../app/context";
import type { Draft, Edit } from "../../app/drafts";
import { useQuery } from "../../app/query";
import { useAPI } from "../../app/resource";
import type { ScreenProps } from "../../app/screen";
import { useStore } from "../../app/store";
import { useTask } from "../../app/task";
import { EnvironmentField } from "../../control/choose";
import { Led } from "../../control/Findings";
import { toEditor } from "../../control/places";
import { refText } from "../../control/source";
import { Button } from "../../ui/Button";
import { Confirm } from "../../ui/Confirm";
import { CopyButton } from "../../ui/Copy";
import { countText } from "../../ui/count";
import { Failure } from "../../ui/Failure";
import { Link } from "../../ui/Link";
import { Page } from "../../ui/Page";
import type { Position } from "../../ui/TextEditor";
import { isTaken, type OpenBundle } from "./bundle";
import { useCheck, type Check } from "./check";
import { moved, pathsOf } from "./content";
import { Edits } from "./Edits";
import { FilePane } from "./FilePane";
import { Files } from "./Files";
import { Findings } from "./Findings";
import { Submit, Submitted } from "./Submit";

const title = "Bundle editor";

/** The editor of the Bundle of the Environment in the address, or the choice of one. */
export function Editor({ rest: [environment] }: ScreenProps) {
  return environment === undefined ? <Choose /> : <Bundle key={environment} name={environment} />;
}

/** The edits that the user has not submitted, by Environment. */
function useDrafts(): ReadonlyMap<string, Draft> {
  const { user, drafts } = useStore(useServices().drafts);
  return user === usePrincipal().user ? drafts : new Map<string, Draft>();
}

function Choose() {
  const { router } = useServices();
  const drafts = useDrafts();
  return (
    <Page title={title}>
      <p>
        The editor changes the files of an Environment&apos;s Bundle, checks them as you type and
        pushes them to a branch for review.
      </p>
      <div className="row">
        <EnvironmentField
          value=""
          none="Choose an Environment"
          onChange={(chosen) => {
            router.navigate(toEditor(chosen));
          }}
        />
      </div>
      {drafts.size > 0 && (
        <>
          <p>You have not submitted your edits of:</p>
          <ul className="lines">
            {[...drafts].map(([name, { edits }]) => (
              <li key={name}>
                <Link to={toEditor(name)}>{name}</Link>, {countText(edits.size, "file")}
              </li>
            ))}
          </ul>
        </>
      )}
    </Page>
  );
}

/** The Bundle of one Environment at one commit, with the user's edit of it. */
function Bundle({ name: environment }: { name: string }) {
  const { client, drafts, notices, router } = useServices();
  const draft = useDrafts().get(environment);
  const [commit, setCommit] = useState(draft?.base);
  const [written, setWritten] = useState<WriteBack>();
  const files = useAPI("changes.files", {
    query: { environment, ...(commit !== undefined && { commit }) },
  });
  const [none] = useState(() => new Map<string, Edit>());
  const edits = draft?.edits ?? none;
  const taking = useTask(async () => {
    const next = await moved(client, environment, edits);
    if (next.base === files.data?.commit) {
      notices.done("The branch has no newer commit.");
      return;
    }
    drafts.keep(environment, next);
    setCommit(next.base);
    notices.done(`Took in commit ${refText(next.base)}.`);
  });
  const take = (
    <Button busy={taking.busy} onClick={taking.run}>
      Take in the newest commit
    </Button>
  );
  const chooser = (
    <div className="row">
      <EnvironmentField
        value={environment}
        onChange={(chosen) => {
          router.navigate(toEditor(chosen));
        }}
      />
      <div className="buttons">{take}</div>
    </div>
  );
  const told = (
    <>
      {chooser}
      {taking.error !== undefined && (
        <Failure error={taking.error} title="Taking in the newest commit failed" />
      )}
      {written !== undefined && (
        <Submitted
          written={written}
          onClose={() => {
            setWritten(undefined);
          }}
        />
      )}
    </>
  );
  if (files.data === undefined) {
    return (
      <Page title={title}>
        {told}
        <Led what={`the Bundle of ${environment}`} live={files}>
          {() => null}
        </Led>
      </Page>
    );
  }
  const at = files.data;
  return (
    <Workbench
      key={at.commit}
      told={told}
      taking={taking.busy}
      bundle={{
        environment,
        at,
        edits,
        change: (next) => {
          const now = drafts.getSnapshot().drafts.get(environment);
          drafts.keep(environment, { base: at.commit, edits: next(now?.edits ?? none) });
        },
      }}
      onSubmitted={(answer) => {
        drafts.drop(environment);
        setWritten(answer);
      }}
    />
  );
}

/** Returns why an edit cannot be submitted as it is. */
function submitRefusal(edits: ReadonlyMap<string, Edit>, check: Check): string | undefined {
  if (edits.size === 0) {
    return "Nothing is edited.";
  }
  const contested = pathsOf(edits).find((path) => edits.get(path)?.contested === true);
  return contested === undefined
    ? check.tooLarge
    : `Choose your version of ${contested} or the branch's first.`;
}

interface WorkbenchProps {
  readonly bundle: OpenBundle;
  /** What stands above the files: which Bundle it is, and what became of the last action. */
  readonly told: ReactNode;
  /** Whether the newest commit is being taken in, during which nothing can be edited. */
  readonly taking: boolean;
  readonly onSubmitted: (written: WriteBack) => void;
}

/** The files of a Bundle with the one that is open, the check of the edit and what it changes. */
function Workbench({ bundle, told, taking, onSubmitted }: WorkbenchProps) {
  const { router } = useServices();
  const { environment, at, edits } = bundle;
  const {
    values: { file },
  } = useQuery(["file"]);
  const [place, setPlace] = useState<{ readonly file: string; readonly at: Position }>();
  const [asked, setAsked] = useState<"submit" | "undo">();
  const check = useCheck(bundle);
  const role = useRefusal("changes.create", { environment });
  const tip = check.last?.answer.tip ?? at.commit;
  const close = () => {
    setAsked(undefined);
  };
  return (
    <Page
      title={title}
      actions={
        <>
          {edits.size > 0 && (
            <Button
              busy={taking}
              onClick={() => {
                setAsked("undo");
              }}
            >
              Undo every edit
            </Button>
          )}
          <Button
            look="primary"
            refusal={role ?? submitRefusal(edits, check)}
            busy={taking}
            onClick={() => {
              setAsked("submit");
            }}
          >
            Submit
          </Button>
        </>
      }
    >
      {told}
      <p>
        Directory <code>{printable(at.directory)}/</code> of <code>{printable(at.url)}</code>,
        branch <code>{printable(at.branch)}</code>, commit{" "}
        <code title={at.commit}>{refText(at.commit)}</code>{" "}
        <CopyButton text={at.commit} what="the commit ID" />
      </p>
      {tip !== at.commit && (
        <p className="notice info">
          <span>
            Branch {printable(at.branch)} has moved to commit{" "}
            <code title={tip}>{refText(tip)}</code>. The edit stays on the commit above until you
            take in the newest one, and can be submitted unless the branch changed one of its files.
          </span>
        </p>
      )}
      <div className="editor" inert={taking}>
        <Files bundle={bundle} open={file} />
        <div>
          {file === "" ? (
            <p className="empty">Choose a file, or add one.</p>
          ) : (
            <FilePane
              key={file}
              bundle={bundle}
              path={file}
              place={place?.file === file ? place.at : undefined}
              onPlaced={() => {
                setPlace(undefined);
              }}
            />
          )}
        </div>
      </div>
      <Findings
        environment={environment}
        check={check}
        opener={({ file: name, line = 1, column = 1 }) =>
          // A finding about the overlay lies where control/ names it, which is outside the Bundle.
          isTaken(bundle, name) === false
            ? undefined
            : () => {
                setPlace({ file: name, at: { line, column } });
                if (name !== file) {
                  router.navigate(toEditor(environment, name));
                }
              }
        }
      />
      <Edits bundle={bundle} />
      {asked === "submit" && (
        <Submit
          bundle={bundle}
          check={check}
          onDone={(written) => {
            close();
            onSubmitted(written);
          }}
          onClose={close}
        />
      )}
      {asked === "undo" && (
        <Confirm
          title="Undo every edit"
          action="Undo"
          danger
          busy={false}
          error={undefined}
          onConfirm={() => {
            bundle.change(() => new Map());
            close();
          }}
          onClose={close}
        >
          <p>
            {countText(edits.size, "file")} of the Bundle of {environment}{" "}
            {edits.size === 1 ? "goes" : "go"} back to what commit {refText(at.commit)} has.
          </p>
        </Confirm>
      )}
    </Page>
  );
}
