// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { act, render, screen } from "@testing-library/react";
import { userEvent } from "@testing-library/user-event";
import { describe, expect, test, vi } from "vitest";
import { ProblemError } from "../api/errors";
import type { Diagnostic, Problem } from "../api/schema.gen";
import type { Live } from "../app/resource";
import { inMinutes, now } from "../test/browser";
import { renderWith, textOf } from "../test/render";
import { Diagnostics } from "./Diagnostics";
import { Digest, digestText, revisionText } from "./Digest";
import { ErrorBoundary } from "./ErrorBoundary";
import { Facts } from "./Facts";
import { Failure } from "./Failure";
import { Identified } from "./Identified";
import { Link } from "./Link";
import { Loaded } from "./Loaded";
import { Page, Tabs } from "./Page";
import { QRCode } from "./QRCode";
import { ExactTime, RelativeTime, Time } from "./Time";
import { localText, utcText } from "./timeText";

const digest = `sha256:0123456789abcdef${"0".repeat(48)}`;
const problem: Problem = {
  title: "Conflict",
  status: 409,
  code: "RZ-CP-019",
  requestId: "r-1",
  detail: "it leads",
};

describe("a digest", () => {
  test("of a Revision is shown as rev and 12 digits", () => {
    expect(revisionText(digest)).toBe("rev-0123456789ab");
    expect(revisionText("unknown")).toBe("unknown");
  });

  test("of other content keeps its algorithm", () => {
    expect(digestText(digest)).toBe("sha256:0123456789ab…");
    expect(digestText("sha256:0123")).toBe("sha256:0123");
  });

  test("gives its full value to copy", async () => {
    const user = userEvent.setup();
    render(<Digest value={digest} what="the Revision's digest" revision />);
    expect(screen.getByText("rev-0123456789ab").title).toBe(digest);
    await user.click(screen.getByRole("button", { name: "Copy the Revision's digest" }));
    await expect(navigator.clipboard.readText()).resolves.toBe(digest);
  });
});

test("facts without a value are left out, but not a zero", () => {
  render(
    <Facts
      facts={[
        { name: "Index", value: 0 },
        { name: "Role", value: undefined },
        { name: "Source", value: "" },
        { name: "Leader", value: false },
        { name: "User", value: "ann" },
      ]}
    />,
  );
  expect(screen.getAllByRole("term").map((term) => term.textContent)).toEqual(["Index", "User"]);
  expect(screen.getAllByRole("definition").map((one) => one.textContent)).toEqual(["0", "ann"]);
});

test("identifiers in a text are code", () => {
  const id = "01JZXV5E2W8Q4N7M3K6T9R0PAB";
  const { container } = render(<Identified text={`${id} of ann (token)`} />);
  expect(container.textContent).toBe(`${id} of ann (token)`);
  expect(screen.getByText(id).tagName).toBe("CODE");
  expect(container.querySelectorAll("code")).toHaveLength(1);
});

test("digests in a text are short, and its times are the browser's", () => {
  const { container } = render(
    <Identified text={`it runs ${digest} since 2026-12-22T13:05:00.25Z`} />,
  );
  expect(textOf(container)).toBe("it runs sha256:0123456789ab…Copy since 2026-12-22 13:05:00");
  expect(screen.getByText("sha256:0123456789ab…").title).toBe(digest);
  screen.getByRole("button", { name: "Copy the digest" });
});

test.each<[string, string]>([
  ["SHA-1", "954253a922f3dbc8e5b5960aff2572091674afad"],
  ["SHA-256", "954253a922f3dbc8e5b5960aff2572091674afad0123456789abcdef01234567"],
])("commits by %s in a text are short, and digits of another length are not", (_, id) => {
  const { container } = render(<Identified text={`building commit ${id} of ${"a".repeat(41)}`} />);
  expect(textOf(container)).toBe(`building commit 954253a922f3 of ${"a".repeat(41)}`);
  expect(screen.getByText("954253a922f3").title).toBe(id);
});

describe("a failure", () => {
  test("names the code and the request", () => {
    render(<Failure error={new ProblemError(problem)} title="Removing failed" />);
    expect(textOf(screen.getByRole("alert"))).toBe(
      "Removing failed. It leads. RZ-CP-019, request r-1",
    );
  });

  test("tells when it may work again", () => {
    render(<Failure error={new ProblemError(problem, 90_000)} />);
    expect(textOf(screen.getByRole("alert"))).toBe(
      "It leads. Try again in 1 min. RZ-CP-019, request r-1",
    );
  });

  test("without a problem document has its message alone", () => {
    render(<Failure error={new Error("Ruralz Control cannot be reached.")} />);
    expect(textOf(screen.getByRole("alert"))).toBe("Ruralz Control cannot be reached.");
  });

  test("lists the diagnostics of a refused definition", () => {
    const diagnostics = [{ code: "RZ-CFG-004", severity: "error", message: "is wrong" }] as const;
    render(<Failure error={new ProblemError({ ...problem, diagnostics })} />);
    expect(screen.getAllByRole("listitem").map(textOf)).toEqual(["Error RZ-CFG-004 is wrong"]);
  });
});

describe("diagnostics", () => {
  const found = (change: Partial<Diagnostic>): Diagnostic => ({
    code: "RZ-CFG-009",
    severity: "error",
    message: "no such Upstream",
    ...change,
  });
  const lines = () =>
    screen
      .getAllByRole("listitem")
      .map((item) => [...item.querySelectorAll("p")].map((line) => textOf(line)));

  test.each<[string, Partial<Diagnostic>, string[]]>([
    ["nothing but a code", {}, ["Error RZ-CFG-009", "no such Upstream"]],
    [
      "a file, a line and a column",
      { file: "routes/a.yaml", line: 3, column: 5 },
      ["Error RZ-CFG-009 routes/a.yaml:3:5", "no such Upstream"],
    ],
    [
      "a file alone, as a warning",
      { file: "a.yaml", severity: "warning" },
      ["Warning RZ-CFG-009 a.yaml", "no such Upstream"],
    ],
    [
      "a resource and a field of it",
      {
        resource: { kind: "Route", name: "shop" },
        path: ["spec", "steps", { name: "stock" }, "upstream"],
      },
      ["Error RZ-CFG-009 Route shop spec.steps[name=stock].upstream", "no such Upstream"],
    ],
    [
      "an Environment, a hint and related places",
      {
        environment: "prod",
        hint: 'did you mean "stock"?',
        related: [{ file: "b.yaml", line: 7, message: "declared in" }, { file: "c.yaml" }],
      },
      [
        "Error RZ-CFG-009 in Environment prod",
        "no such Upstream",
        'did you mean "stock"?',
        "declared in b.yaml:7",
        "See c.yaml",
      ],
    ],
    [
      "characters that hide",
      { file: "a\u202eb.yaml", message: "bad\u200b name" },
      ["Error RZ-CFG-009 a\\u202eb.yaml", "bad\\u200b name"],
    ],
  ])("have %s", (_, change, want) => {
    render(<Diagnostics items={[found(change)]} />);
    expect(lines()).toEqual([want]);
    expect(screen.queryByRole("button")).toBeNull();
  });

  test("lead to their places where the files are at hand", async () => {
    const open = vi.fn();
    const related = [{ file: "b.yaml", message: "declared in" }, { file: "c.yaml" }];
    render(
      <Diagnostics
        items={[found({ file: "a.yaml", line: 3, column: 5, related })]}
        opener={(place) =>
          place.file === "c.yaml"
            ? undefined
            : () => {
                open(place);
              }
        }
      />,
    );
    await userEvent.click(screen.getByRole("button", { name: "Go to a.yaml:3:5" }));
    expect(open).toHaveBeenLastCalledWith({ file: "a.yaml", line: 3, column: 5 });
    await userEvent.click(screen.getByRole("button", { name: "Go to b.yaml" }));
    expect(open).toHaveBeenLastCalledWith({ file: "b.yaml" });
    screen.getByText("c.yaml");
    expect(screen.queryByRole("button", { name: "Go to c.yaml" })).toBeNull();
  });

  test("that are many are shown in parts", async () => {
    render(<Diagnostics items={Array.from({ length: 130 }, () => found({}))} />);
    expect(screen.getAllByRole("listitem")).toHaveLength(100);
    screen.getByText("Showing 100 of 130.");
    await userEvent.click(screen.getByRole("button", { name: "Show more" }));
    expect(screen.getAllByRole("listitem")).toHaveLength(130);
  });
});

describe("an answer", () => {
  const live: Live<string> = {
    data: undefined,
    error: undefined,
    busy: true,
    at: undefined,
    refresh: vi.fn(),
    settle: vi.fn(),
  };
  const show = (more: Partial<Live<string>>) =>
    render(
      <Loaded what="the replicas" live={{ ...live, ...more }}>
        {(data) => <p>{data}</p>}
      </Loaded>,
    );

  test("that is on its way says so", () => {
    show({});
    expect(textOf(screen.getByRole("status"))).toBe("Reading the replicas…");
  });

  test("is shown", () => {
    show({ data: "three", busy: false, at: now });
    screen.getByText("three");
    expect(screen.queryByRole("status")).toBeNull();
    expect(screen.queryByRole("alert")).toBeNull();
  });

  test("that did not come says why and tries again", async () => {
    const refresh = vi.fn();
    show({ error: new ProblemError(problem), busy: false, refresh });
    expect(textOf(screen.getByRole("alert"))).toMatch(/^Reading the replicas failed\. It leads\./);
    await userEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(refresh).toHaveBeenCalledTimes(1);
  });

  test("whose refresh failed stays, with its time", () => {
    show({ data: "three", error: new ProblemError(problem), busy: false, at: now });
    screen.getByText("three");
    expect(textOf(screen.getByRole("alert"))).toContain(
      `Reading the replicas failed, this is from ${localText(now)}. It leads.`,
    );
  });
});

describe("a time", () => {
  test("is local with its distance, and in UTC on request", () => {
    const at = now - 3 * 60_000;
    renderWith(<Time value={inMinutes(-3)} />);
    const time = screen.getByRole<HTMLTimeElement>("time");
    expect(textOf(time)).toBe(`${localText(at)} 3 min ago`);
    expect(time.title).toBe(utcText(at));
    expect(time.dateTime).toBe(inMinutes(-3));
  });

  test("has its distance from the server's time, which goes on", () => {
    const { services } = renderWith(<RelativeTime value={inMinutes(0)} />);
    expect(textOf(screen.getByRole("time"))).toBe("just now");
    act(() => {
      services.clock.sync(now + 3_600_000);
    });
    expect(textOf(screen.getByRole("time"))).toBe("1 h ago");
  });

  test("among many others is local alone", () => {
    render(<ExactTime value={inMinutes(-3)} />);
    expect(textOf(screen.getByRole("time"))).toBe(localText(now - 3 * 60_000));
  });
});

describe("a link", () => {
  test("moves within the Console and clears the last message", async () => {
    const { user, services } = renderWith(<Link to="/audit?actor=ann">Audit</Link>);
    services.notices.done("Deleted user bo.");
    expect(screen.getByRole("link").getAttribute("href")).toBe("/console/audit?actor=ann");
    await user.click(screen.getByRole("link"));
    expect(services.router.getSnapshot()).toEqual({ segments: ["audit"], search: "?actor=ann" });
    expect(services.notices.getSnapshot()).toBeUndefined();
  });

  test("leaves a click for a new tab to the browser", async () => {
    const { user, services } = renderWith(<Link to="/audit">Audit</Link>);
    const followed = vi.fn((event: Event) => {
      expect(event.defaultPrevented).toBe(false);
      event.preventDefault();
    });
    window.addEventListener("click", followed);
    await user.keyboard("{Control>}");
    await user.click(screen.getByRole("link"));
    await user.keyboard("{/Control}");
    window.removeEventListener("click", followed);
    expect(followed).toHaveBeenCalledTimes(1);
    expect(services.router.getSnapshot().segments).toEqual([]);
  });
});

test("a page names the browser's tab, and its tabs name the one that is shown", () => {
  renderWith(
    <Page title="Access" actions={<button type="button">Refresh</button>}>
      <Tabs
        label="Parts of Access"
        tabs={[
          { to: "/access/users", title: "Users", current: false },
          { to: "/access/tokens", title: "API tokens", current: true },
        ]}
      />
    </Page>,
  );
  expect(document.title).toBe("Access - Ruralz Console");
  screen.getByRole("heading", { level: 1, name: "Access" });
  screen.getByRole("navigation", { name: "Parts of Access" });
  screen.getByRole("link", { name: "API tokens", current: "page" });
  screen.getByRole("link", { name: "Users", current: false });
});

describe("a QR code", () => {
  test("is a picture with a name and a light margin of four modules", () => {
    render(<QRCode text="ruralz" label="QR code of the TOTP enrollment" />);
    const picture = screen.getByRole("img", { name: "QR code of the TOTP enrollment" });
    expect(picture.getAttribute("viewBox")).toBe("0 0 29 29");
    // The upper left finder's first row: seven dark modules after the margin.
    expect(picture.querySelector("path")?.getAttribute("d")).toMatch(/^M4 4h7v1h-7z/);
  });

  test("of a text that is too long is left out", () => {
    const { container } = render(<QRCode text={"x".repeat(300)} label="QR code" />);
    expect(container.childElementCount).toBe(0);
  });
});

describe("an error boundary", () => {
  function Defect({ broken }: { broken: { now: boolean } }) {
    if (broken.now) {
      throw new Error("cannot read x");
    }
    return <p>All is well.</p>;
  }

  test("shows the defect of a screen, and the screen again on request", async () => {
    vi.spyOn(console, "error").mockImplementation(() => undefined);
    const broken = { now: true };
    render(
      <ErrorBoundary place="audit">
        <Defect broken={broken} />
      </ErrorBoundary>,
    );
    expect(textOf(screen.getByRole("alert"))).toContain(
      "This screen failed, which is a defect of Ruralz Console. cannot read x",
    );
    broken.now = false;
    await userEvent.click(screen.getByRole("button", { name: "Show it again" }));
    screen.getByText("All is well.");
  });

  test("forgets the defect at another place", () => {
    vi.spyOn(console, "error").mockImplementation(() => undefined);
    const { rerender } = render(
      <ErrorBoundary place="audit">
        <Defect broken={{ now: true }} />
      </ErrorBoundary>,
    );
    rerender(
      <ErrorBoundary place="access">
        <Defect broken={{ now: false }} />
      </ErrorBoundary>,
    );
    screen.getByText("All is well.");
  });
});
