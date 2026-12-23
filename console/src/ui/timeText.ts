// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

const second = 1_000;
const minute = 60 * second;
const hour = 60 * minute;
const day = 24 * hour;

/** Returns a number with a leading zero below ten. */
function pad(value: number): string {
  return String(value).padStart(2, "0");
}

/** Returns a time in the browser's time zone as 2026-12-22 14:05:09. */
export function localText(at: number): string {
  const date = new Date(at);
  if (Number.isNaN(date.getTime())) {
    return "";
  }
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())} ${pad(date.getHours())}:${pad(date.getMinutes())}:${pad(date.getSeconds())}`;
}

/** Returns a time in UTC as 2026-12-22 13:05:09 UTC. */
export function utcText(at: number): string {
  const date = new Date(at);
  return Number.isNaN(date.getTime())
    ? ""
    : `${date.toISOString().slice(0, 19).replace("T", " ")} UTC`;
}

/** Returns a duration in its largest unit, rounded down, such as "3 min" or "2 days". */
export function durationText(length: number): string {
  const units = [
    [day, "day"],
    [hour, "h"],
    [minute, "min"],
    [second, "s"],
  ] as const;
  for (const [unit, name] of units) {
    const count = Math.floor(length / unit);
    if (count >= 1) {
      return `${count} ${name === "day" && count > 1 ? "days" : name}`;
    }
  }
  return "0 s";
}

/** Says how far a time is from now, such as "3 min ago" or "in 2 h". */
export function relativeText(at: number, now: number): string {
  const distance = at - now;
  if (Math.abs(distance) < 10 * second) {
    return "just now";
  }
  return distance < 0 ? `${durationText(-distance)} ago` : `in ${durationText(distance)}`;
}

/** Reads the value of a datetime-local control in the browser's time zone as an RFC 3339 time. */
export function fromLocalInput(value: string): string {
  const date = new Date(value);
  return value === "" || Number.isNaN(date.getTime()) ? "" : date.toISOString();
}

/** Returns an RFC 3339 time as the value of a datetime-local control. */
export function toLocalInput(value: string): string {
  return localText(Date.parse(value)).slice(0, 16).replace(" ", "T");
}
