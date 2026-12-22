// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useEffect, type ReactNode } from "react";
import { Link } from "./Link";

interface PageProps {
  readonly title: string;
  readonly children: ReactNode;
  /** The buttons that act on the whole screen. */
  readonly actions?: ReactNode;
}

/** A screen: its title, which names the browser's tab too, its buttons and its content. */
export function Page({ title, children, actions }: PageProps) {
  useEffect(() => {
    document.title = `${title} - Ruralz Console`;
  }, [title]);
  return (
    <>
      <div className="title">
        <h1 tabIndex={-1}>{title}</h1>
        {actions !== undefined && <div className="buttons">{actions}</div>}
      </div>
      {children}
    </>
  );
}

interface SectionProps {
  readonly title: string;
  readonly children: ReactNode;
  readonly actions?: ReactNode;
}

/** A part of a screen under its own heading. */
export function Section({ title, children, actions }: SectionProps) {
  return (
    <section className="section">
      <div className="title">
        <h2>{title}</h2>
        {actions !== undefined && <div className="buttons">{actions}</div>}
      </div>
      {children}
    </section>
  );
}

/** One of the parts a screen shows one at a time, each at its own path. */
export interface Tab {
  readonly to: string;
  readonly title: string;
  readonly current: boolean;
}

/** The links to the parts of a screen. */
export function Tabs({ label, tabs }: { label: string; tabs: readonly Tab[] }) {
  return (
    <nav className="tabs" aria-label={label}>
      <ul>
        {tabs.map(({ to, title, current }) => (
          <li key={to}>
            <Link to={to} current={current}>
              {title}
            </Link>
          </li>
        ))}
      </ul>
    </nav>
  );
}
