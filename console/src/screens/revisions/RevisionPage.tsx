// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { urlOf } from "../../api/client";
import type { PinnedContent, RevisionDetail } from "../../api/schema.gen";
import { usePages } from "../../app/pages";
import { given, oneOf, useQuery } from "../../app/query";
import { liveEvery, useAPI } from "../../app/resource";
import { Conditions } from "../../control/Conditions";
import { DiffView } from "../../control/DiffView";
import { EnvironmentName } from "../../control/names";
import { toComparison, toPlugins, toRevision } from "../../control/places";
import { bundleKinds, resourcesOf } from "../../control/resource";
import { Signers } from "../../control/Signers";
import { SchemaLevels } from "../../control/SchemaLevels";
import { sourceFacts } from "../../control/source";
import { CopyButton } from "../../ui/Copy";
import { sizeText } from "../../ui/count";
import { Digest, revisionText } from "../../ui/Digest";
import { Facts } from "../../ui/Facts";
import { SelectField } from "../../ui/Form";
import { Json } from "../../ui/Json";
import { Link } from "../../ui/Link";
import { Listed, Loaded } from "../../ui/Loaded";
import { Page, Section } from "../../ui/Page";
import { Table, useMore } from "../../ui/Table";
import { Time } from "../../ui/Time";
import { SigningKey, Use } from "./parts";

const names = ["environment", "kind"] as const;

/** One Revision as an Environment recorded it: where it comes from and what it changes and holds. */
export function RevisionPage({ digest }: { digest: string }) {
  const {
    values: { environment },
  } = useQuery(names);
  const live = useAPI(
    "revisions.get",
    { path: { digest }, query: given({ environment }) },
    liveEvery,
  );
  return (
    <Page
      title={`Revision ${revisionText(digest)}`}
      up={{ to: "/revisions", text: "All Revisions" }}
    >
      <Loaded what="the Revision" live={live}>
        {(revision) => (
          <>
            {revision.tombstoned && (
              <p className="notice bad">
                It holds the hash of a revoked API key, so no Cluster returns to it.
              </p>
            )}
            <About revision={revision} />
            <Section title="Conditions">
              <Conditions conditions={revision.conditions} />
            </Section>
            <Changes revision={revision} />
            {revision.artifacts.length > 0 && <Artifacts revision={revision} />}
            {revision.pinned.length > 0 && <Pinned pinned={revision.pinned} />}
            <Resources revision={revision} />
          </>
        )}
      </Loaded>
    </Page>
  );
}

function About({ revision }: { revision: RevisionDetail }) {
  const { digest, environment, environments, source, bytes, schemaLevels } = revision;
  const { signingKeyId, recordedAt, inUse, tombstoned } = revision;
  const others = environments.filter((name) => name !== environment);
  const content = urlOf("revisions.content", { path: { digest }, query: { environment } });
  return (
    <Facts
      facts={[
        {
          name: "Digest",
          value: (
            <span className="digest">
              <code>{digest}</code>
              <CopyButton text={digest} what="the digest" />
            </span>
          ),
        },
        { name: "Use", value: (inUse || tombstoned) && <Use revision={revision} /> },
        { name: "Environment", value: <EnvironmentName name={environment} /> },
        {
          name: "Recorded by others",
          value: others.length > 0 && (
            <ul className="lines">
              {others.map((name) => (
                <li key={name}>
                  <Link to={toRevision(digest, name)}>{name}</Link>
                </li>
              ))}
            </ul>
          ),
        },
        ...sourceFacts(source),
        { name: "Signing key", value: <SigningKey id={signingKeyId} /> },
        { name: "Recorded", value: <Time value={recordedAt} /> },
        {
          name: "Needs of a Node",
          value: <SchemaLevels levels={schemaLevels} />,
        },
        {
          name: "Content",
          value: (
            <>
              {sizeText(bytes)},{" "}
              <a href={content} download={`${revisionText(digest)}.json`}>
                download
              </a>
            </>
          ),
        },
      ]}
    />
  );
}

/** What the Revision changed when it was built, which stays as it is. */
function Changes({ revision }: { revision: RevisionDetail }) {
  const { digest, environment } = revision;
  const live = useAPI("revisions.diff", { path: { digest }, query: { environment } });
  const compared = { from: "", fromEnvironment: "", to: digest, environment };
  return (
    <Section
      title="Changes from the Revision before it"
      actions={<Link to={toComparison(compared)}>Compare with another</Link>}
    >
      <Loaded what="the diff" live={live}>
        {(document) => <DiffView document={document} />}
      </Loaded>
    </Section>
  );
}

function Artifacts({ revision }: { revision: RevisionDetail }) {
  return (
    <Section
      title="Plugin and policy artifacts"
      actions={
        <Link to={toPlugins(revision.digest, revision.environment)}>What the Plugins may do</Link>
      }
    >
      <Table
        caption="Plugin and policy artifacts"
        rows={revision.artifacts}
        rowKey={(artifact) => artifact}
        empty=""
        columns={[
          {
            name: "Artifact",
            names: true,
            cell: (artifact) => <code className="wraps">{artifact}</code>,
          },
          {
            name: "Signatures",
            cell: (artifact) => <Signers revision={revision} artifact={artifact} />,
          },
        ]}
      />
    </Section>
  );
}

/** The files and images that resources pin by digest, which travel beside the Revision's content. */
function Pinned({ pinned }: { pinned: readonly PinnedContent[] }) {
  const { shown, more } = useMore(pinned);
  return (
    <Section title="Pinned content">
      <Table
        caption="Content that the resources pin by digest"
        rows={shown}
        rowKey={({ file, image, digest }) => `${file ?? image ?? ""} ${digest}`}
        empty=""
        columns={[
          {
            name: "Content",
            names: true,
            cell: ({ file, image }) => (
              <>
                {file === undefined ? "Image" : "File"}{" "}
                <code className="wraps">{file ?? image}</code>
              </>
            ),
          },
          {
            name: "Digest",
            cell: ({ file, image, digest }) => (
              <Digest value={digest} what={`the digest of ${file ?? image ?? "the content"}`} />
            ),
          },
          {
            name: "Size",
            numeric: true,
            cell: ({ bytes }) =>
              bytes === undefined ? <span className="none">Not recorded</span> : sizeText(bytes),
          },
          { name: "Pinned by", cell: ({ resources }) => <PinnedBy resources={resources} /> },
        ]}
      />
      {more}
    </Section>
  );
}

/** The resources that pin some content, the first ten until the user asks for more. */
function PinnedBy({ resources }: Pick<PinnedContent, "resources">) {
  const { shown, more } = useMore(resources, 10);
  return (
    <>
      <ul className="lines">
        {shown.map(({ kind, name }) => (
          <li key={`${kind}/${name}`}>
            {kind} {name}
          </li>
        ))}
      </ul>
      {more}
    </>
  );
}

/** The Bundle resources in the Revision as the Nodes read them. */
function Resources({ revision: { digest, environment } }: { revision: RevisionDetail }) {
  const { values, change } = useQuery(names);
  const kind = oneOf(values.kind, bundleKinds);
  const live = usePages(
    "revisions.resources.list",
    { path: { digest }, query: { environment, ...given({ kind }) } },
    resourcesOf,
  );
  return (
    <Section title="Resources">
      <div className="row" role="group" aria-label="Filter the resources">
        <SelectField
          name="kind"
          label="Kind"
          value={kind ?? ""}
          onChange={(value) => {
            change({ kind: value });
          }}
          options={[
            { value: "", text: "Any kind" },
            ...bundleKinds.map((value) => ({ value, text: value })),
          ]}
        />
      </div>
      <Listed what="the resources" live={live}>
        {(resources) => (
          <Table
            caption="Resources by kind and name"
            rows={resources}
            rowKey={(one) => `${one.kind}/${one.metadata.name}`}
            rowName={(one) => `${one.kind} ${one.metadata.name}`}
            empty={`It holds no ${kind ?? "resource"}.`}
            columns={[
              { name: "Kind", cell: (one) => one.kind },
              { name: "Name", names: true, cell: (one) => one.metadata.name },
            ]}
            details={(one) => <Json value={one} />}
          />
        )}
      </Listed>
    </Section>
  );
}
