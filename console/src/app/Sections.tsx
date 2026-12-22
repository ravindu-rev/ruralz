// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { Link } from "../ui/Link";
import { Page, Tabs } from "../ui/Page";
import { usePrincipal } from "./context";
import { mayAny } from "./permissions";
import { Refused } from "./Refused";
import type { Screen } from "./screen";

interface SectionsProps {
  readonly title: string;
  /** The first path segment of the screen. */
  readonly path: string;
  readonly sections: readonly Screen[];
  /** The path segments after it, whose first one names a section. */
  readonly rest: readonly string[];
}

/**
 * A screen in several parts, each a module of its own at a path of its own. Without one in the
 * path it shows the first part that the user may see.
 */
export function Sections({ title, path, sections, rest }: SectionsProps) {
  const principal = usePrincipal();
  const seen = sections.filter(({ reads }) => mayAny(principal, reads));
  const [name, ...further] = rest;
  const section = name === undefined ? seen[0] : sections.find((one) => one.path === name);
  const [read] = section?.reads ?? [];
  return (
    <Page title={title}>
      <Tabs
        label={`Parts of ${title}`}
        tabs={seen.map((one) => ({
          to: `/${path}/${one.path}`,
          title: one.title,
          current: one === section,
        }))}
      />
      {section === undefined ? (
        <p>
          {title} has no such part. Go to <Link to={`/${path}`}>{title}</Link>.
        </p>
      ) : read !== undefined && !seen.includes(section) ? (
        <Refused name={read} />
      ) : (
        <section.Component key={section.path} rest={further} />
      )}
    </Page>
  );
}
