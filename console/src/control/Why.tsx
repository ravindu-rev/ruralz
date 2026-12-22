// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { sentence } from "../api/errors";
import { Identified } from "../ui/Identified";

/** Returns a reason of Ruralz Control as a sentence, without the code that is shown beside it. */
export function reasonText(code: string | undefined, reason: string | undefined): string {
  const text = reason ?? "";
  return sentence(code === undefined ? text : text.replace(`${code}: `, ""));
}

interface WhyProps {
  readonly code?: string | undefined;
  readonly reason?: string | undefined;
}

/** Why something is as it is, with the code that the documents explain. */
export function Why({ code, reason }: WhyProps) {
  const text = reasonText(code, reason);
  return (
    <>
      {text !== "" && <Identified text={text} />}
      {text !== "" && code !== undefined && " "}
      {code !== undefined && <code>{code}</code>}
    </>
  );
}
