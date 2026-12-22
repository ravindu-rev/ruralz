// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useRefusal } from "../../app/context";
import { DiffView } from "../../control/DiffView";
import { Badge } from "../../ui/Badge";
import { Button } from "../../ui/Button";
import { Diagnostics, type Place } from "../../ui/Diagnostics";
import { Digest } from "../../ui/Digest";
import { Facts } from "../../ui/Facts";
import { Failure } from "../../ui/Failure";
import { Section } from "../../ui/Page";
import { foundText, type Check } from "./check";

interface FindingsProps {
  readonly environment: string;
  readonly check: Check;
  /** Goes to a place in the files. */
  readonly onOpen: (place: Place) => void;
}

/** What Ruralz Control says of an edit: what is wrong with it, and what it changes. */
export function Findings({ environment, check, onOpen }: FindingsProps) {
  const { last, error, tooLarge, fetch, fetching } = check;
  const answer = last?.answer;
  // The check that fetches artifacts takes the role that submits an edit.
  const refusal = useRefusal("changes.create", { environment }) ?? tooLarge;
  return (
    <>
      <Section
        title="Check"
        actions={
          <Button refusal={refusal} busy={fetching} onClick={fetch}>
            Check the artifacts too
          </Button>
        }
      >
        <p role="status">
          <Outcome check={check} />
        </p>
        {error !== undefined && <Failure error={error} title="The check failed" />}
        {answer !== undefined && tooLarge === undefined && (
          <>
            <Facts
              facts={[
                {
                  name: "Renders",
                  value: answer.digest !== undefined && (
                    <Digest value={answer.digest} what="the digest" revision />
                  ),
                },
                {
                  name: "Plugins and policies",
                  value: last?.online === true ? "Fetched and checked" : "Not fetched",
                },
              ]}
            />
            {answer.diagnostics.length > 0 && (
              <Diagnostics items={answer.diagnostics} onOpen={onOpen} />
            )}
          </>
        )}
      </Section>
      {answer !== undefined && tooLarge === undefined && (
        <Section title={`From the newest Revision of ${environment}`}>
          {answer.diff === undefined ? (
            <p className="empty">Nothing to compare until the errors are gone.</p>
          ) : (
            <DiffView document={answer.diff} />
          )}
        </Section>
      )}
    </>
  );
}

/** How the check stands, in a few words. */
function Outcome({ check: { last, due, error, tooLarge } }: { check: Check }) {
  if (tooLarge !== undefined) {
    return (
      <>
        <Badge tone="bad">Not checked</Badge> {tooLarge}
      </>
    );
  }
  if (due) {
    return (
      <>
        <Badge tone="info">Checking</Badge>{" "}
        {last !== undefined && <span className="hint">What follows is from the last check.</span>}
      </>
    );
  }
  if (error !== undefined || last === undefined) {
    return <Badge tone="warn">Not checked</Badge>;
  }
  const { valid, diagnostics } = last.answer;
  const found = foundText(diagnostics);
  return (
    <>
      {valid ? <Badge tone="ok">Valid</Badge> : <Badge tone="bad">Not valid</Badge>} {found}
    </>
  );
}
