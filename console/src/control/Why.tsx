// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { sentence } from "../api/errors";
import { Identified } from "../ui/Identified";

/**
 * How a Node begins each finding about a Revision, with what stands before it: a place in the
 * rendered Revision, which is no file that a user knows.
 */
const finding = /(^|: | )sha256:[0-9a-f]{64}:\d+:\d+ (error|warning) (RZ-[A-Z]+-\d{3}) /g;

/** A code that stands before the findings and again before the first of them. */
const twice = /(RZ-[A-Z]+-\d{3}): \1: /g;

/** Returns the reason with the findings of a Node by their codes alone, one after the other. */
function findings(reason: string): string {
  return reason
    .replace(finding, (_, before: string, severity: string, code: string) => {
      const about = severity === "warning" ? "warning " : "";
      return `${before === " " ? "; " : before}${about}${code}: `;
    })
    .replace(twice, "$1: ");
}

/** Returns a reason of Ruralz Control as a sentence, without the code that is shown beside it. */
export function reasonText(code: string | undefined, reason: string | undefined): string {
  const text = findings(reason ?? "");
  return sentence(code === undefined ? text : text.replace(`${code}: `, ""));
}

interface WhyProps {
  readonly code?: string | undefined;
  readonly reason?: string | undefined;
}

/** Why something is as it is, with the code that the documents explain unless it ends with that. */
export function Why({ code, reason }: WhyProps) {
  const text = reasonText(code, reason);
  const beside = code !== undefined && !text.endsWith(`${code}.`);
  return (
    <>
      {text !== "" && <Identified text={text} />}
      {text !== "" && beside && " "}
      {beside && <code>{code}</code>}
    </>
  );
}
