// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState } from "react";
import type { Answer } from "../../api/client";
import { revocationTypeValues, type Revocation } from "../../api/schema.gen";
import { useServices } from "../../app/context";
import { usePages } from "../../app/pages";
import { given, oneOf, useQuery } from "../../app/query";
import { liveEvery, useAPI } from "../../app/resource";
import { ClusterField } from "../../control/choose";
import { Led } from "../../control/Findings";
import { useHoldRefusal } from "../../control/hold";
import { Button } from "../../ui/Button";
import { SelectField } from "../../ui/Form";
import { MoreOf } from "../../ui/Loaded";
import { Page, Section } from "../../ui/Page";
import { Entries } from "./Entries";
import { kinds } from "./item";
import { Remove } from "./Remove";
import { Revoke } from "./Revoke";
import { States } from "./States";

const names = ["cluster", "type"] as const;

/** Takes the entries out of a page. */
function entriesOf(page: Answer<"revocations.list">): readonly Revocation[] {
  return page.entries;
}

/** What the user is about to do: revoke a credential, one that an entry names too, or remove one. */
type Asked =
  | { readonly action: "revoke"; readonly like?: Revocation }
  | { readonly action: "remove"; readonly entry: Revocation };

/** The revocation lists of the Clusters that the user's roles cover, and what is on them. */
export function Revocations() {
  const { values, change } = useQuery(names);
  const { cluster } = values;
  const type = oneOf(values.type, revocationTypeValues);
  const { notices } = useServices();
  const held = useHoldRefusal() !== undefined;
  const [asked, setAsked] = useState<Asked>();
  // The state is one of whole lists: a page of one entry tells it as well as any.
  const lists = useAPI(
    "revocations.list",
    { query: { ...given({ cluster }), limit: 1 } },
    liveEvery,
  );
  const live = usePages(
    "revocations.list",
    { query: given({ cluster, type }) },
    entriesOf,
    liveEvery,
  );
  const close = () => {
    setAsked(undefined);
  };
  const done = (text: string) => {
    notices.done(text);
    close();
    live.settle();
    lists.settle();
  };
  return (
    <Page
      title="Revocations"
      actions={
        <Button
          onClick={() => {
            setAsked({ action: "revoke" });
          }}
        >
          Revoke a credential
        </Button>
      }
    >
      {held && (
        <p className="notice warn">
          The restore hold is on, so no entry reaches a Node before an admin confirms it in
          Settings. Until then the Nodes refuse what their lists named before.
        </p>
      )}
      <div className="row" role="group" aria-label="Filter the revocations">
        <ClusterField
          value={cluster}
          onChange={(value) => {
            change({ cluster: value });
          }}
          none="Any Cluster"
          filters
        />
        <SelectField
          name="type"
          label="Type"
          value={type ?? ""}
          onChange={(value) => {
            change({ type: value });
          }}
          options={[
            { value: "", text: "Any type" },
            ...revocationTypeValues.map((value) => ({ value, text: kinds[value].name })),
          ]}
        />
      </div>
      <Led what="the revocation lists" live={lists}>
        {({ clusters }, stale) => (
          <>
            <Section title="Lists">
              <States states={clusters} />
            </Section>
            <Section title="Entries">
              <Led brief={stale} what="the entries" live={live}>
                {({ items }) => (
                  <>
                    <Entries
                      entries={items}
                      states={clusters}
                      filtered={type !== undefined}
                      onAdd={(like) => {
                        setAsked({ action: "revoke", like });
                      }}
                      onRemove={(entry) => {
                        setAsked({ action: "remove", entry });
                      }}
                    />
                    <MoreOf live={live} />
                  </>
                )}
              </Led>
            </Section>
          </>
        )}
      </Led>
      {asked?.action === "revoke" && (
        <Revoke
          cluster={cluster}
          like={asked.like}
          entries={live.data?.items ?? []}
          onDone={done}
          onClose={close}
        />
      )}
      {asked?.action === "remove" && (
        <Remove
          entry={asked.entry}
          states={lists.data?.clusters ?? []}
          onDone={done}
          onClose={close}
        />
      )}
    </Page>
  );
}
