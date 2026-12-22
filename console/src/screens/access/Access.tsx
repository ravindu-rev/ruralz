// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { Screen, ScreenProps } from "../../app/screen";
import { Sections } from "../../app/Sections";
import { Bindings } from "./Bindings";
import { SigningKeys } from "./SigningKeys";
import { Tokens } from "./Tokens";
import { Users } from "./Users";

const sections: readonly Screen[] = [
  { path: "users", title: "Users", reads: ["access.get"], Component: Users },
  { path: "bindings", title: "Role bindings", reads: ["access.get"], Component: Bindings },
  { path: "tokens", title: "API tokens", reads: ["access.get"], Component: Tokens },
  { path: "signing-keys", title: "Signing keys", reads: ["access.get"], Component: SigningKeys },
];

/** Who may do what in Ruralz Control, for an admin to change. */
export function Access({ rest }: ScreenProps) {
  return <Sections title="Access" path="access" sections={sections} rest={rest} />;
}
