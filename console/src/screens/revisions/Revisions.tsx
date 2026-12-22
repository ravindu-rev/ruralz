// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { usePages } from "../../app/pages";
import { given, useQuery } from "../../app/query";
import { liveEvery } from "../../app/resource";
import type { ScreenProps } from "../../app/screen";
import { ConditionsSummary } from "../../control/Conditions";
import { EnvironmentField, revisionsOf } from "../../control/choose";
import { Impact } from "../../control/Impact";
import { EnvironmentName, RevisionName } from "../../control/names";
import { toComparison } from "../../control/places";
import { SourceName } from "../../control/source";
import { revisionText } from "../../ui/Digest";
import { TextField } from "../../ui/Form";
import { Link } from "../../ui/Link";
import { Listed } from "../../ui/Loaded";
import { Page } from "../../ui/Page";
import { Table } from "../../ui/Table";
import { Time } from "../../ui/Time";
import { Comparison } from "./Comparison";
import { prefixOf } from "./find";
import { Use } from "./parts";
import { RevisionPage } from "./RevisionPage";

const names = ["environment", "name"] as const;

/** The recorded Revisions, one of them, or two compared. */
export function Revisions({ rest }: ScreenProps) {
  const [digest] = rest;
  if (digest === undefined) {
    return <RevisionList />;
  }
  return digest === "compare" ? <Comparison /> : <RevisionPage key={digest} digest={digest} />;
}

/** The Revisions of every Environment that the user's roles cover, newest first. */
function RevisionList() {
  const { values, change } = useQuery(names);
  const { environment, name } = values;
  const digestPrefix = prefixOf(name);
  const live = usePages(
    "revisions.list",
    { query: given({ environment, digestPrefix }) },
    revisionsOf,
    liveEvery,
  );
  return (
    <Page
      title="Revisions"
      actions={
        <Link to="/revisions/compare" className="button">
          Compare two
        </Link>
      }
    >
      <div className="row" role="group" aria-label="Filter the Revisions">
        <EnvironmentField
          value={environment}
          onChange={(value) => {
            change({ environment: value });
          }}
          none="Any Environment"
          filters
        />
        <TextField
          name="name"
          label="Revision"
          hint="rev- and 12 digits, or a whole digest"
          value={name}
          onChange={(value) => {
            change({ name: value });
          }}
          code
        />
      </div>
      <Listed what="the Revisions" live={live} more="There are older Revisions.">
        {(revisions) => (
          <Table
            caption="Revisions, newest first"
            rows={revisions}
            rowKey={({ environment: recordedBy, digest }) => `${recordedBy}/${digest}`}
            empty={
              digestPrefix === undefined
                ? "No Revision is recorded, or your roles cover none."
                : `No Environment that your roles cover holds rev-${digestPrefix}.`
            }
            room={78}
            columns={[
              {
                name: "Revision",
                names: true,
                cell: (one) => (
                  <>
                    <RevisionName digest={one.digest} environment={one.environment} />{" "}
                    <Use revision={one} />
                  </>
                ),
              },
              { name: "Environment", cell: (one) => <EnvironmentName name={one.environment} /> },
              {
                name: "Source",
                cell: ({ source, signingKeyId }) => (
                  <>
                    <SourceName source={source} />
                    {signingKeyId === undefined && <p className="hint">Not signed yet</p>}
                  </>
                ),
              },
              { name: "Impact", cell: (one) => <Impact impact={one} /> },
              {
                name: "Conditions",
                cell: ({ conditions }) => <ConditionsSummary conditions={conditions} />,
              },
              { name: "Recorded", cell: ({ recordedAt }) => <Time value={recordedAt} /> },
            ]}
            actions={({ digest, environment: recordedBy }) => (
              <Link
                to={toComparison({
                  from: "",
                  fromEnvironment: "",
                  to: digest,
                  environment: recordedBy,
                })}
                label={`Compare ${revisionText(digest)} of ${recordedBy}`}
              >
                Compare
              </Link>
            )}
          />
        )}
      </Listed>
    </Page>
  );
}
