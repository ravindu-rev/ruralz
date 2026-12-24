// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import type { ScreenProps } from "../../app/screen";
import { Sections } from "../../app/Sections";
import { EnvironmentPage } from "./EnvironmentPage";
import { PromotionPage } from "./PromotionPage";
import { sections } from "./sections";

/** The Environments and the changes on their way through them. */
export function Environments({ rest }: ScreenProps) {
  const [part, name] = rest;
  if (name !== undefined && part === "chain") {
    return <EnvironmentPage key={name} name={name} />;
  }
  if (name !== undefined && part === "promotions") {
    return <PromotionPage key={name} id={name} />;
  }
  return <Sections title="Environments" path="environments" sections={sections} rest={rest} />;
}
