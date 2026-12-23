// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Answer } from "../../api/client";
import { promotionStateValues, type Promotion } from "../../api/schema.gen";
import { usePages } from "../../app/pages";
import { given, oneOf, useQuery } from "../../app/query";
import { liveEvery } from "../../app/resource";
import { EnvironmentField } from "../../control/choose";
import { promotionStates } from "../../control/promotions";
import { SelectField } from "../../ui/Form";
import { Listed } from "../../ui/Loaded";
import { PromotionsTable } from "./PromotionsTable";

const names = ["environment", "state"] as const;

/** Takes the promotions out of a page. */
function promotionsOf(page: Answer<"promotions.list">): readonly Promotion[] {
  return page.promotions;
}

/** The promotions of every Environment that the user's roles cover, newest first. */
export function Promotions() {
  const { values, change } = useQuery(names);
  const { environment } = values;
  const state = oneOf(values.state, promotionStateValues);
  const live = usePages(
    "promotions.list",
    { query: given({ environment, state }) },
    promotionsOf,
    liveEvery,
  );
  return (
    <>
      <div className="row" role="group" aria-label="Filter the promotions">
        <EnvironmentField
          value={environment}
          onChange={(value) => {
            change({ environment: value });
          }}
          none="Any Environment"
          filters
        />
        <SelectField
          name="state"
          label="State"
          value={state ?? ""}
          onChange={(value) => {
            change({ state: value });
          }}
          options={[
            { value: "", text: "Any state" },
            ...promotionStateValues.map((value) => ({ value, text: promotionStates[value].text })),
          ]}
        />
      </div>
      <Listed what="the promotions" live={live} more="There are older promotions.">
        {(promotions) => <PromotionsTable promotions={promotions} empty="No promotion matches." />}
      </Listed>
    </>
  );
}
