// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { printable } from "../../api/path";
import type { Sources as SourceList } from "../../api/schema.gen";
import { liveEvery, useAPI } from "../../app/resource";
import { Led } from "../../control/Findings";
import { EnvironmentName, PromotionName } from "../../control/names";
import { refText, sourceFacts } from "../../control/source";
import { Why } from "../../control/Why";
import { Badge, StateBadge, type State } from "../../ui/Badge";
import { CopyButton } from "../../ui/Copy";
import { Diagnostics } from "../../ui/Diagnostics";
import { Facts } from "../../ui/Facts";
import { Section } from "../../ui/Page";
import { Table } from "../../ui/Table";
import { Time } from "../../ui/Time";

type Branch = SourceList["git"][number];
type Definitions = SourceList["definitions"][number];

/** The branches that Ruralz Control follows, and how far what the sources define is in force. */
export function Sources() {
  return (
    <Led what="the sources" live={useAPI("sources.list", {}, liveEvery)}>
      {({ git, definitions }) => (
        <>
          <Branches branches={git} />
          {definitions.map((one) => (
            <Defined key={one.kind} definitions={one} />
          ))}
          {definitions.length === 0 && (
            <p className="empty">No Environment and no Cluster is defined yet.</p>
          )}
        </>
      )}
    </Led>
  );
}

function keyOf({ url, branch }: Branch): string {
  return `${url} ${branch}`;
}

function Branches({ branches }: { branches: readonly Branch[] }) {
  return (
    <>
      {branches.length > 0 && (
        <p>
          Ruralz Control looks for new commits on each branch every minute, and at once when a
          webhook tells of one.
        </p>
      )}
      {branches
        .filter(({ code }) => code !== undefined)
        .map((branch) => (
          <Failing key={keyOf(branch)} branch={branch} />
        ))}
      <Table
        caption="Tracked branches"
        rows={branches}
        rowKey={keyOf}
        empty="The process configuration names no Git repository."
        room={72}
        columns={[
          {
            name: "Branch",
            names: true,
            cell: ({ branch }) => <code className="wraps">{printable(branch)}</code>,
          },
          {
            name: "Repository",
            cell: ({ url }) => <code className="wraps">{printable(url)}</code>,
          },
          {
            name: "Newest commit",
            cell: ({ commit }) =>
              commit === undefined ? (
                <span className="none">Not fetched yet</span>
              ) : (
                <span className="digest">
                  <code title={commit}>{refText(commit)}</code>
                  <CopyButton text={commit} what={`the ID of commit ${refText(commit)}`} />
                </span>
              ),
          },
          { name: "Found", cell: ({ at }) => at !== undefined && <Time value={at} /> },
          { name: "Holds", cell: (branch) => <Held branch={branch} /> },
          {
            name: "Fetches",
            cell: ({ code }) =>
              code === undefined ? (
                <Badge tone="ok">Working</Badge>
              ) : (
                <Badge tone="bad">Failing</Badge>
              ),
          },
        ]}
      />
    </>
  );
}

/** Tells since when and why a branch cannot be fetched, and what goes on meanwhile. */
function Failing({ branch: { url, branch, commit, code, error, since } }: { branch: Branch }) {
  return (
    <div className="notice bad">
      <div>
        <strong>
          Fetching {printable(branch)} of {printable(url)} fails
          {since !== undefined && (
            <>
              {" since "}
              <Time value={since} />
            </>
          )}
          .
        </strong>{" "}
        <Why code={code} reason={error} />
        <p>
          It is tried again at least every 5 minutes.{" "}
          {commit !== undefined && "Until it works, the newest commit stays the one below."}
        </p>
      </div>
    </div>
  );
}

/** What a branch holds: the definitions, and the Bundles that Environments build from. */
function Held({ branch: { control, bundles } }: { branch: Branch }) {
  return (
    <ul className="lines">
      {control && (
        <li>
          The Environments and Clusters in <code>control/</code>
        </li>
      )}
      {bundles.map(({ directory, environments }) => (
        <li key={directory}>
          The Bundle in{" "}
          {directory === "." ? "the root" : <code className="wraps">{printable(directory)}</code>}
          {environments.map((name, index) => (
            <span key={name}>
              {index === 0 ? " for " : ", "}
              <EnvironmentName name={name} />
            </span>
          ))}
        </li>
      ))}
    </ul>
  );
}

/** Where definitions of a kind come from. */
const origins: Readonly<Record<Definitions["kind"], string>> = {
  git: "Definitions from Git",
  crd: "Definitions from Kubernetes",
};

/** Returns how far the newest change of the definitions is in force. */
function standingOf({ source, inForce, code }: Definitions): State {
  if (code !== undefined) {
    return { tone: "bad", text: "Refused" };
  }
  return inForce === source.ref
    ? { tone: "ok", text: "In force" }
    : { tone: "warn", text: "Partly in force" };
}

/** How the Environments and Clusters that one kind of source defines stand. */
function Defined({ definitions }: { definitions: Definitions }) {
  const { kind, source, at, inForce, promotion, code, diagnostics = [] } = definitions;
  return (
    <Section title={origins[kind]}>
      {code !== undefined && (
        <p>
          The newest change has an error, so none of it applies. The definitions before it stay in
          force.
        </p>
      )}
      {diagnostics.length > 0 && <Diagnostics items={diagnostics} />}
      <Facts
        facts={[
          { name: "Newest change", value: <StateBadge state={standingOf(definitions)} /> },
          {
            name: "Held back",
            value: promotion !== undefined && (
              <>
                What relaxes a gate, in promotion <PromotionName id={promotion} />
              </>
            ),
          },
          {
            name: "Newest one in force whole",
            value:
              inForce !== source.ref &&
              (inForce === undefined ? (
                <span className="none">None yet</span>
              ) : (
                <code title={inForce}>{refText(inForce)}</code>
              )),
          },
          ...sourceFacts(source),
          { name: "Read", value: <Time value={at} /> },
        ]}
      />
    </Section>
  );
}
