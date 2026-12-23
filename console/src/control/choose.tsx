// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { ReactNode } from "react";
import type { Answer } from "../api/client";
import type { Cluster, Environment, OperationName, Revision } from "../api/schema.gen";
import { usePrincipal } from "../app/context";
import { useAll } from "../app/pages";
import { refusal } from "../app/permissions";
import { revisionText } from "../ui/Digest";
import { SelectField } from "../ui/Form";
import { Led } from "./Findings";
import { sourceText } from "./source";

/** Takes the Environments out of a page. */
export function environmentsOf(page: Answer<"environments.list">): readonly Environment[] {
  return page.environments;
}

/** Takes the Clusters out of a page. */
export function clustersOf(page: Answer<"clusters.list">): readonly Cluster[] {
  return page.clusters;
}

/** Takes the Revisions out of a page. */
export function revisionsOf(page: Answer<"revisions.list">): readonly Revision[] {
  return page.revisions;
}

interface NamesProps {
  readonly value: string;
  readonly onChange: (value: string) => void;
  /** What to call no choice, such as "Any Environment"; without it a name is always chosen. */
  readonly none?: string;
  /** Whether it only narrows a list, which it is left out of while there is nothing to choose. */
  readonly filters?: boolean;
}

/** Returns what to choose from, the chosen one among it even while that is read. */
function optionsOf(
  values: readonly string[],
  value: string,
  none: string | undefined,
  textOf = (one: string) => one,
) {
  const known = value === "" || values.includes(value) ? values : [value, ...values];
  return [
    ...(none === undefined ? [] : [{ value: "", text: none }]),
    ...known.map((one) => ({ value: one, text: textOf(one) })),
  ];
}

/** Says why there is nothing to choose from, once that is known. */
function noneOf(kind: string, data: readonly unknown[] | undefined) {
  return data?.length === 0 ? { hint: `There is no ${kind}, or your roles cover none.` } : {};
}

/** A choice of one of the Environments that the user's roles cover. */
export function EnvironmentField({ value, onChange, none, filters = false }: NamesProps) {
  const { data } = useAll("environments.list", {}, environmentsOf);
  if (filters && value === "" && data?.length === 0) {
    return null;
  }
  const names = (data ?? []).map(({ name }) => name);
  return (
    <SelectField
      name="environment"
      label="Environment"
      {...noneOf("Environment", data)}
      value={value}
      onChange={onChange}
      options={optionsOf(names, value, none)}
    />
  );
}

/** A choice of one of the Clusters that the user's roles cover, of one Environment if that is chosen. */
export function ClusterField({
  value,
  onChange,
  none,
  filters = false,
  environment = "",
}: NamesProps & { readonly environment?: string }) {
  const { data } = useAll("clusters.list", {}, clustersOf);
  if (filters && value === "" && data?.length === 0) {
    return null;
  }
  const names = (data ?? [])
    .filter((cluster) => environment === "" || cluster.environment === environment)
    .map(({ name }) => name);
  return (
    <SelectField
      name="cluster"
      label="Cluster"
      {...noneOf("Cluster", data)}
      value={value}
      onChange={onChange}
      options={optionsOf(names, value, none)}
    />
  );
}

interface ClustersForProps {
  /** The operation that acts on a Cluster. */
  readonly name: OperationName;
  readonly children: (names: readonly string[]) => ReactNode;
}

/** Reads the names of the Clusters for which the user's roles let them call an operation. */
export function ClustersFor({ name, children }: ClustersForProps) {
  const principal = usePrincipal();
  const live = useAll("clusters.list", {}, clustersOf);
  return (
    <Led what="the Clusters" live={live}>
      {(clusters) =>
        children(
          clusters
            .filter(
              ({ name: cluster, environment }) =>
                refusal(principal, name, { cluster, environment }) === undefined,
            )
            .map((cluster) => cluster.name),
        )
      }
    </Led>
  );
}

interface RevisionProps extends NamesProps {
  readonly none: string;
  /** The Environment that recorded them, empty while none is chosen. */
  readonly environment: string;
}

/** A choice of one of the Revisions that an Environment recorded, newest first, by digest. */
export function RevisionField(props: RevisionProps) {
  return props.environment === "" ? (
    <RevisionSelect {...props} revisions={[]} />
  ) : (
    <Recorded key={props.environment} {...props} />
  );
}

function Recorded(props: RevisionProps) {
  const { environment } = props;
  const { data = [] } = useAll("revisions.list", { query: { environment } }, revisionsOf);
  return <RevisionSelect {...props} revisions={data} />;
}

function RevisionSelect({
  value,
  onChange,
  none,
  revisions,
}: RevisionProps & { readonly revisions: readonly Revision[] }) {
  const sources = new Map(revisions.map(({ digest, source }) => [digest, sourceText(source)]));
  const textOf = (digest: string) =>
    [revisionText(digest), sources.get(digest)].filter((part) => part !== undefined).join(", ");
  return (
    <SelectField
      name="revision"
      label="Revision"
      value={value}
      onChange={onChange}
      options={optionsOf([...sources.keys()], value, none, textOf)}
    />
  );
}
