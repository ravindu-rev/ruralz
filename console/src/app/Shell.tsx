// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useEffect, useRef, useState } from "react";
import { asError } from "../api/errors";
import type { Principal } from "../api/schema.gen";
import { Button } from "../ui/Button";
import { Confirm } from "../ui/Confirm";
import { Dialog } from "../ui/Dialog";
import { ErrorBoundary } from "../ui/ErrorBoundary";
import { Facts } from "../ui/Facts";
import { Link } from "../ui/Link";
import { listText } from "../ui/list";
import { Page } from "../ui/Page";
import { Time } from "../ui/Time";
import { durationText, localText } from "../ui/timeText";
import { idleLimit, idleWarning } from "./activity";
import { PrincipalProvider, useLocation, useNow, useServices } from "./context";
import { grantText, mayAny } from "./permissions";
import { Refused } from "./Refused";
import { groups, type Screen } from "./screen";
import { StepUpDialog } from "./StepUpDialog";
import { useStore } from "./store";

/** How long before a session's end the user is told, in milliseconds (target). */
const endWarning = 10 * 60_000;

/** The Console of a signed-in user: the navigation, the screen at the address and its dialogs. */
export function Shell({
  principal,
  screens,
}: {
  principal: Principal;
  screens: readonly Screen[];
}) {
  const { drafts } = useServices();
  const { segments } = useLocation();
  const [path = "", ...rest] = segments;
  const place = segments.join("/");
  const main = useRef<HTMLElement>(null);
  const shown = useRef(place);
  const [menu, setMenu] = useState(false);
  useEffect(() => {
    // A move to another place is announced as a new page would be: by its heading.
    if (shown.current !== place) {
      shown.current = place;
      main.current?.querySelector("h1")?.focus();
    }
  }, [place]);
  const { user } = principal;
  useEffect(() => {
    drafts.open(user);
  }, [drafts, user]);
  return (
    <PrincipalProvider principal={principal}>
      <a className="skip" href="#main">
        Skip to the content
      </a>
      <header className="header">
        <span className="brand">Ruralz Console</span>
        <button
          type="button"
          className="button menu"
          aria-expanded={menu}
          aria-controls="screens"
          onClick={() => {
            setMenu(!menu);
          }}
        >
          Menu
        </button>
        <User principal={principal} />
      </header>
      <div className="body">
        <nav
          id="screens"
          aria-label="Screens"
          className={menu ? "screens open" : "screens"}
          onClick={(event) => {
            if (event.target instanceof HTMLAnchorElement) {
              setMenu(false);
            }
          }}
        >
          <Screens principal={principal} screens={screens} path={path} />
        </nav>
        <main id="main" ref={main} tabIndex={-1}>
          <SessionEnd principal={principal} />
          <Told />
          <ErrorBoundary place={place}>
            <Shown
              principal={principal}
              screen={screens.find((screen) => screen.path === path)}
              rest={rest}
            />
          </ErrorBoundary>
        </main>
      </div>
      <IdleWarning />
      <StepUpDialog />
    </PrincipalProvider>
  );
}

interface ScreensProps {
  readonly principal: Principal;
  readonly screens: readonly Screen[];
  readonly path: string;
}

/** The links to the screens the user may see, those outside a group first. */
function Screens({ principal, screens, path }: ScreensProps) {
  const seen = screens.filter(({ reads }) => reads.length === 0 || mayAny(principal, reads));
  return [undefined, ...groups].map((group) => {
    const links = seen.filter((screen) => screen.group === group);
    return (
      links.length > 0 && (
        <div key={group ?? ""}>
          {group !== undefined && <h2>{group}</h2>}
          <ul>
            {links.map((screen) => (
              <li key={screen.path}>
                <Link to={`/${screen.path}`} current={screen.path === path}>
                  {screen.title}
                </Link>
              </li>
            ))}
          </ul>
        </div>
      )
    );
  });
}

interface ShownProps {
  readonly principal: Principal;
  readonly screen: Screen | undefined;
  readonly rest: readonly string[];
}

/** The screen at the address, or why there is none. */
function Shown({ principal, screen, rest }: ShownProps) {
  if (screen === undefined) {
    return (
      <Page title="Nothing here">
        <p>
          Ruralz Console has no screen at this address. Go to the <Link to="/">Overview</Link>.
        </p>
      </Page>
    );
  }
  const { title, reads, Component } = screen;
  const [first] = reads;
  if (first !== undefined && !mayAny(principal, reads)) {
    return (
      <Page title={title}>
        <Refused name={first} />
      </Page>
    );
  }
  return <Component rest={rest} />;
}

/** Who is signed in, with their roles and the way out. */
function User({ principal }: { principal: Principal }) {
  const { session, notices, drafts } = useServices();
  const unsubmitted = [...useStore(drafts).drafts.keys()];
  const [busy, setBusy] = useState(false);
  const [asking, setAsking] = useState(false);
  const signOut = async (): Promise<void> => {
    setBusy(true);
    try {
      await session.signOut();
      drafts.clear();
    } catch (thrown) {
      notices.failed(`You are still signed in. ${asError(thrown).message}`);
      setBusy(false);
    }
  };
  return (
    <>
      <button type="button" className="button user" popoverTarget="user">
        {principal.user}
      </button>
      <div id="user" popover="auto" className="popover" role="group" aria-label="Your account">
        <Facts
          facts={[
            { name: "User", value: principal.user },
            {
              name: "Roles",
              value:
                principal.grants.length === 0 ? (
                  "None"
                ) : (
                  <ul>
                    {principal.grants.map((grant) => (
                      <li key={grantText(grant)}>{grantText(grant)}</li>
                    ))}
                  </ul>
                ),
            },
            {
              name: "Session ends",
              value: principal.expires !== undefined && <Time value={principal.expires} />,
            },
          ]}
        />
        <Button
          busy={busy}
          onClick={() => {
            if (unsubmitted.length > 0) {
              setAsking(true);
            } else {
              void signOut();
            }
          }}
        >
          Sign out
        </Button>
      </div>
      {asking && (
        <Confirm
          title="Sign out"
          action="Sign out"
          danger
          busy={false}
          error={undefined}
          onConfirm={() => {
            setAsking(false);
            void signOut();
          }}
          onClose={() => {
            setAsking(false);
          }}
        >
          <p>
            You have not submitted your edit of the Bundle of {listText(unsubmitted)}. Signing out
            drops it.
          </p>
        </Confirm>
      )}
    </>
  );
}

/** Tells the last minutes of a session, which nothing extends. */
function SessionEnd({ principal }: { principal: Principal }) {
  const now = useNow();
  const ends = Date.parse(principal.expires ?? "");
  return (
    <div role="status">
      {ends - now <= endWarning && (
        <p className="notice warn">
          Your session ends at {localText(ends)}. Finish what you are doing, then sign out and in
          again.
        </p>
      )}
    </div>
  );
}

/** What the last action did, kept in one place that assistive technology reads out. */
function Told() {
  const { notices } = useServices();
  const notice = useStore(notices);
  return (
    <div className="told" role="status">
      {notice !== undefined && (
        <div className={`notice ${notice.tone}`}>
          <span>{notice.text}</span>
          <Button look="quiet" label="Dismiss this message" onClick={notices.clear}>
            Dismiss
          </Button>
        </div>
      )}
    </div>
  );
}

/** Warns a user without input before they are signed out; any input keeps them signed in. */
function IdleWarning() {
  const { activity } = useServices();
  const left = useStore(activity);
  if (left === undefined) {
    return null;
  }
  return (
    <Dialog title="Are you still there?" onClose={activity.touch}>
      <p>
        There was no input for {(idleLimit - idleWarning) / 60_000} minutes. You will be signed out
        in {durationText(left)}.
      </p>
      <div className="buttons">
        <Button look="primary" onClick={activity.touch}>
          Stay signed in
        </Button>
      </div>
    </Dialog>
  );
}
