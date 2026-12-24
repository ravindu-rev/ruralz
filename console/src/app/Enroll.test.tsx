// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { screen } from "@testing-library/react";
import { expect, test } from "vitest";
import { openConsole, textOf, type Rendered } from "../test/render";
import { FakeServer, refuse } from "../test/server";
import { manualKey } from "./Enroll";

const token = "rzenroll1.abc";
const password = "correct horse battery";
const uri =
  "otpauth://totp/Ruralz%20Control:ann?algorithm=SHA1&digits=6&issuer=Ruralz%20Control&period=30&secret=ABCDEFGHIJKLMNOPQRSTUVWXYZ234567";

/** Fills the form in and submits it. */
async function redeem({ user }: Rendered, chosen: string, again: string) {
  await user.type(screen.getByLabelText("Enrollment token"), ` ${token} `);
  await user.type(screen.getByLabelText("Password"), chosen);
  await user.type(screen.getByLabelText("Password again"), `${again}{Enter}`);
}

/** Tells whether the browser would ask before it leaves the page. */
function asksToLeave(): boolean {
  return !window.dispatchEvent(new Event("beforeunload", { cancelable: true }));
}

test("redeeming a token shows the TOTP enrollment once, to a user who then signs in", async () => {
  const server = new FakeServer().on("access.enroll", () => ({ user: "ann", totpUri: uri }));
  const page = openConsole("/enroll", server);
  screen.getByRole("heading", { level: 1, name: "Enroll your account" });
  await redeem(page, password, password);
  await screen.findByRole("heading", { level: 1, name: "Set up your authenticator app" });
  expect(server.inputs("access.enroll")).toMatchObject([{ body: { token, password } }]);
  screen.getByRole("img", { name: "QR code of the TOTP enrollment" });
  screen.getByText("ABCD EFGH IJKL MNOP QRST UVWX YZ23 4567");
  screen.getByText(uri);
  expect(asksToLeave()).toBe(true);

  const { user, services } = page;
  const description = "Add the account to your authenticator app first.";
  await user.click(screen.getByRole("button", { name: "Go to sign in", description }));
  screen.getByRole("heading", { level: 1, name: "Set up your authenticator app" });
  await user.click(screen.getByLabelText("My authenticator app shows codes for this account."));
  expect(asksToLeave()).toBe(false);
  const { length } = window.history;
  await user.click(screen.getByRole("button", { name: "Go to sign in" }));
  screen.getByRole("heading", { level: 1, name: "Sign in" });
  expect(services.router.getSnapshot().segments).toEqual([]);
  // Back does not lead to the page of the spent token.
  expect(window.history).toHaveLength(length);
});

test.each([
  ["11 characters are too few", "x".repeat(11), "The password has 12 to 128 characters."],
  ["129 are too many", "x".repeat(129), "The password has 12 to 128 characters."],
  [
    "11 that take 22 code units are too few",
    "🐎".repeat(11),
    "The password has 12 to 128 characters.",
  ],
])("a password of %s", async (_, chosen, message) => {
  const page = openConsole("/enroll", new FakeServer());
  await redeem(page, chosen, chosen);
  screen.getByText(message);
  expect(page.server.calls).toEqual([]);
});

test("the password is typed twice and the token is needed", async () => {
  const page = openConsole("/enroll", new FakeServer());
  await page.user.click(screen.getByRole("button", { name: "Enroll" }));
  screen.getByText("Paste your enrollment token.");
  await redeem(page, password, `${password}!`);
  screen.getByText("The passwords differ.");
  expect(page.server.calls).toEqual([]);
});

test("a token that is spent says so and can be tried again", async () => {
  const server = new FakeServer().on("access.enroll", () =>
    refuse(400, "RZ-CP-025", "the enrollment token is spent"),
  );
  const page = openConsole("/enroll", server);
  await redeem(page, password, password);
  expect(textOf(await screen.findByRole("alert"))).toBe(
    "Enrolling failed. The enrollment token is spent. RZ-CP-025, request r-1",
  );
  screen.getByRole("button", { name: "Enroll" });
});

test("the pages to sign in and to enroll lead to each other", async () => {
  const { user } = openConsole("/", new FakeServer());
  await user.click(screen.getByRole("link", { name: "Enroll with the token an admin gave you" }));
  screen.getByRole("heading", { level: 1, name: "Enroll your account" });
  await user.click(screen.getByRole("link", { name: "Sign in" }));
  screen.getByRole("heading", { level: 1, name: "Sign in" });
});

test("the key to type in is in groups of four characters", () => {
  expect(manualKey("otpauth://totp/x?secret=ABCDEFGHIJ")).toBe("ABCD EFGH IJ");
  expect(manualKey("otpauth://totp/x")).toBe("");
});
