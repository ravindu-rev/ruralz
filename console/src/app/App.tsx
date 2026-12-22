// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { Button } from "../ui/Button";
import { Failure } from "../ui/Failure";
import { Loading } from "../ui/Loaded";
import { useLocation, useServices } from "./context";
import { Enroll } from "./Enroll";
import type { Screen } from "./screen";
import { Shell } from "./Shell";
import { Entry, SignIn } from "./SignIn";
import { useStore } from "./store";

/** Ruralz Console: the sign-in and enrollment pages, and the shell with its screens. */
export function App({ screens }: { screens: readonly Screen[] }) {
  const { session } = useServices();
  const state = useStore(session);
  const { segments } = useLocation();
  if (segments.length === 1 && segments[0] === "enroll") {
    return <Enroll />;
  }
  switch (state.phase) {
    case "starting":
      return (
        <Entry title="Signing in">
          {state.error === undefined ? (
            <Loading what="your session" />
          ) : (
            <Failure error={state.error} title="Reading your session failed">
              <Button onClick={session.refresh}>Try again</Button>
            </Failure>
          )}
        </Entry>
      );
    case "signed-out":
      return <SignIn reason={state.reason} />;
    case "signed-in":
      return <Shell principal={state.principal} screens={screens} />;
  }
}
