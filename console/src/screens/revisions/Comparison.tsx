// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { given, useQuery } from "../../app/query";
import { useAPI } from "../../app/resource";
import { EnvironmentField, RevisionField } from "../../control/choose";
import { DiffView } from "../../control/DiffView";
import { RevisionName } from "../../control/names";
import type { Compared } from "../../control/places";
import { Button } from "../../ui/Button";
import { revisionText } from "../../ui/Digest";
import { Loaded } from "../../ui/Loaded";
import { Page, Section } from "../../ui/Page";

const names = ["from", "fromEnvironment", "to", "environment"] as const;

/** What changes from one Revision to another, each as the Environment chosen recorded it. */
export function Comparison() {
  const { values, change } = useQuery(names);
  const { from, to, environment } = values;
  const compared = {
    ...values,
    // Two of one Environment is the usual question.
    fromEnvironment: values.fromEnvironment === "" ? environment : values.fromEnvironment,
  };
  const { fromEnvironment } = compared;
  return (
    <Page
      title="Compare Revisions"
      up={{ to: "/revisions", text: "All Revisions" }}
      actions={
        <Button
          refusal={from === "" || to === "" ? "Choose both Revisions first." : undefined}
          onClick={() => {
            change({
              from: to,
              fromEnvironment: environment,
              to: from,
              environment: fromEnvironment,
            });
          }}
        >
          Swap
        </Button>
      }
    >
      <div className="row">
        <Side
          legend="From"
          environment={fromEnvironment}
          digest={from}
          none="The one before it"
          onChange={(chosen, digest) => {
            change({ fromEnvironment: chosen, from: digest });
          }}
        />
        <Side
          legend="To"
          environment={environment}
          digest={to}
          none="Choose a Revision"
          onChange={(chosen, digest) => {
            change({ environment: chosen, to: digest });
          }}
        />
      </div>
      {to === "" ? (
        <p className="empty">Choose the Revision whose changes you want to see.</p>
      ) : (
        <Changes compared={compared} />
      )}
    </Page>
  );
}

interface SideProps {
  readonly legend: string;
  readonly environment: string;
  readonly digest: string;
  /** What to call no choice. */
  readonly none: string;
  readonly onChange: (environment: string, digest: string) => void;
}

/** One of the two Revisions, chosen by its Environment. */
function Side({ legend, environment, digest, none, onChange }: SideProps) {
  return (
    <fieldset>
      <legend>{legend}</legend>
      <EnvironmentField
        value={environment}
        onChange={(chosen) => {
          onChange(chosen, "");
        }}
        none="Choose an Environment"
      />
      <RevisionField
        environment={environment}
        value={digest}
        onChange={(chosen) => {
          onChange(environment, chosen);
        }}
        none={none}
      />
      {digest !== "" && (
        <p>
          <RevisionName digest={digest} environment={environment} />
        </p>
      )}
    </fieldset>
  );
}

function Changes({ compared: { from, fromEnvironment, to, environment } }: { compared: Compared }) {
  // Without a Revision to compare with, Ruralz Control takes the one before it.
  const query = given({
    environment,
    from,
    fromEnvironment: from === "" ? undefined : fromEnvironment,
  });
  const live = useAPI("revisions.diff", { path: { digest: to }, query });
  const start = from === "" ? "the Revision before it" : revisionText(from);
  return (
    <Section title={`Changes from ${start} to ${revisionText(to)}`}>
      <Loaded what="the diff" live={live}>
        {(document) => <DiffView document={document} />}
      </Loaded>
    </Section>
  );
}
