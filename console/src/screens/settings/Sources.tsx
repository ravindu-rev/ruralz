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
type CustomResource = NonNullable<SourceList["customResourceDefinitions"]>[number];

/**
 * The branches that Ruralz Control follows, how far what the sources define is in force, and how
 * the versions of the Kubernetes objects are converted.
 */
export function Sources() {
  return (
    <Led what="the sources" live={useAPI("sources.list", {}, liveEvery)}>
      {({ git, definitions, customResourceDefinitions: resources }) => (
        <>
          <Branches branches={git} />
          {definitions.map((one) => (
            <Defined key={one.kind} definitions={one} />
          ))}
          {definitions.length === 0 && (
            <p className="empty">No Environment and no Cluster is defined yet.</p>
          )}
          {resources !== undefined && <CustomResources resources={resources} />}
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

/** How the objects of a definition are converted between its versions. */
const conversions: Readonly<Record<CustomResource["status"], State>> = {
  single: { tone: "neutral", text: "Not needed" },
  named: { tone: "ok", text: "Working" },
  other: { tone: "ok", text: "By another deployment" },
  unnamed: { tone: "warn", text: "No webhook" },
  failing: { tone: "bad", text: "Failing" },
  early: { tone: "warn", text: "Not served yet" },
  foreign: { tone: "info", text: "Not of Ruralz" },
  missing: { tone: "bad", text: "Not installed" },
  unread: { tone: "warn", text: "Not read" },
};

/** The CustomResourceDefinitions of the Kubernetes cluster, as the leader last saw them. */
function CustomResources({ resources }: { resources: readonly CustomResource[] }) {
  return (
    <Section title="CustomResourceDefinitions">
      <p>
        Kubernetes stores an object in the version that its definition says when the object is
        written, and asks the conversion webhook that the definition names for any other. The leader
        looks at the definitions every minute, and names the webhook of this deployment where one is
        needed.
      </p>
      {saidOf(resources).map(({ status, message, names }) => (
        <div key={`${status} ${message}`} className={`notice ${conversions[status].tone}`}>
          <div>
            <strong>
              {names.length === resources.length ? "Each definition" : names.join(", ")}:
            </strong>{" "}
            <Why reason={message} />
          </div>
        </div>
      ))}
      <Table
        caption="CustomResourceDefinitions"
        rows={resources}
        rowKey={({ name }) => name}
        empty=""
        room={64}
        columns={[
          {
            name: "Definition",
            names: true,
            cell: ({ name }) => <code className="wraps">{name}</code>,
          },
          {
            name: "Versions",
            cell: ({ versions }) => <span className="words">{versions.join(", ")}</span>,
          },
          { name: "Stored in", cell: ({ storage }) => <span className="words">{storage}</span> },
          {
            name: "Webhook",
            cell: ({ webhook, versions }) =>
              webhook === undefined ? (
                versions.length > 0 && <span className="none">None</span>
              ) : (
                <code className="wraps">{printable(webhook)}</code>
              ),
          },
          {
            name: "Conversion",
            cell: ({ status }) => <StateBadge state={conversions[status]} />,
          },
        ]}
      />
    </Section>
  );
}

/** What there is to know or to do about the definitions that stand alike. */
interface Said {
  readonly status: CustomResource["status"];
  readonly message: string;
  readonly names: string[];
}

/** Returns what the leader says of the definitions, each thing once. */
function saidOf(resources: readonly CustomResource[]): readonly Said[] {
  const all: Said[] = [];
  for (const { name, status, message } of resources) {
    if (message !== undefined) {
      const same = all.find((one) => one.status === status && one.message === message);
      if (same === undefined) {
        all.push({ status, message, names: [name] });
      } else {
        same.names.push(name);
      }
    }
  }
  return all;
}
