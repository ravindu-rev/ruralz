// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { act, screen } from "@testing-library/react";
import { describe, expect, test, vi } from "vitest";
import type { Environment, Revision } from "../../api/schema.gen";
import { liveEvery } from "../../app/resource";
import { global } from "../../test/data";
import { digestOf, environmentOf, fleetServer, omit, revisionOf } from "../../test/fleet";
import { factsOf, openConsole, rowsOf, tableOf, textOf } from "../../test/render";
import { refuse } from "../../test/server";
import { artifactOf, currentOf, imageOf, limitsText, type PluginSpec } from "./plugin";

const caption = "Plugins of the Revision";
const geo = {
  apiVersion: "ruralz/v1alpha1",
  kind: "Plugin",
  metadata: { name: "geo-block" },
  spec: {
    image: `GHCR.io/acme/geo-block:1.4.0@${digestOf("7")}`,
    abi: "ruralz.plugin.v1",
    phases: ["onRequestHeaders", "onLog"],
    capabilities: ["credentials.read", "log.write"],
    limits: { memoryBytes: 16_777_216, timeout: "5ms" },
  },
};
const plain = {
  ...geo,
  metadata: { name: "plain" },
  spec: {
    image: `registry.example:5000/plain@${digestOf("8")}`,
    abi: "ruralz.plugin.v1",
    phases: ["onLog"],
  },
};

/** Opens the Plugins with what each Revision holds, by the digit of its digest. */
function open(
  path: string,
  environments: Environment[],
  { plugins = [geo], revision = {} }: { plugins?: object[]; revision?: Partial<Revision> } = {},
) {
  const server = fleetServer(global("viewer"))
    .on("environments.list", () => ({ environments }))
    .on("revisions.get", ({ path: { digest } }) => revisionOf(digest.at(-1) ?? "", revision))
    .on("revisions.resources.list", () => ({
      resources: plugins.map((resource) => ({ resource: { ...resource }, conditions: [] })),
    }));
  return openConsole(path, server);
}

describe("the Plugins", () => {
  test("are those of the promoted Revision, with what each may do and who signed it", async () => {
    const { server } = open("/plugins", [environmentOf("prod"), environmentOf("staging")], {
      plugins: [geo, plain],
      revision: {
        signatures: [
          { artifact: `ghcr.io/acme/geo-block@${digestOf("7")}`, signers: ["key acme"] },
          {
            artifact: `registry.example:5000/plain@${digestOf("8")}`,
            unverified: "no signature verified",
          },
        ],
      },
    });
    expect(rowsOf(await tableOf(caption))).toEqual([
      [
        "geo-block",
        "GHCR.io/acme/geo-block 1.4.0 sha256:777777777777…Copy",
        "ruralz.plugin.v1",
        "onRequestHeadersonLog",
        "credentials.read High risklog.write",
        "16 MiB of memory, 5ms a call",
        "Signed by key acme",
        "Details",
      ],
      [
        "plain",
        "registry.example:5000/plain sha256:888888888888…Copy",
        "ruralz.plugin.v1",
        "onLog",
        "None",
        "Defaults",
        "Not verified No signature verified.",
        "Details",
      ],
    ]);
    expect(factsOf()).toMatchObject({ Environment: "prod", "Promoted to": "prod-eu" });
    expect(server.inputs("revisions.resources.list")).toMatchObject([
      { path: { digest: digestOf("a") }, query: { environment: "prod", kind: "Plugin" } },
    ]);
  });

  test("are shown in full on request", async () => {
    const { user } = open("/plugins", [environmentOf("prod")]);
    await tableOf(caption);
    await user.click(screen.getByRole("button", { name: /^Details/ }));
    expect(textOf(document.querySelector("pre"))).toContain('"abi": "ruralz.plugin.v1"');
  });

  test("are of another Revision once that is chosen, in the address", async () => {
    const { user, server } = open("/plugins?environment=prod", [
      environmentOf("prod"),
      environmentOf("staging"),
    ]);
    await tableOf(caption);
    await screen.findByRole("option", { name: /^rev-bbbbbbbbbbbb/ });
    await user.selectOptions(screen.getByLabelText("Revision"), digestOf("b"));
    await vi.waitFor(() => {
      expect(factsOf()["Revision"]).toBe("rev-bbbbbbbbbbbbCopy");
    });
    expect(factsOf()["Promoted to"]).toBe("No Cluster now");
    expect(window.location.search).toBe(
      `?environment=prod&digest=${encodeURIComponent(digestOf("b"))}`,
    );
    // Another Environment has Revisions of its own.
    await user.selectOptions(screen.getByLabelText("Environment"), "staging");
    expect(window.location.search).toBe("?environment=staging");
    await tableOf(caption);
    expect(server.inputs("revisions.get").at(-1)?.query["environment"]).toBe("staging");
  });

  test("follow what is promoted, and tell of Clusters that differ", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { server } = open("/plugins", [environmentOf("prod")]);
    await tableOf(caption);
    server.on("environments.list", () => ({
      environments: [
        environmentOf("prod", {
          mixed: true,
          clusters: [
            { name: "prod-eu", promoted: digestOf("b") },
            { name: "prod-us", promoted: digestOf("a") },
          ],
        }),
      ],
    }));
    await act(() => vi.advanceTimersByTimeAsync(liveEvery));
    await vi.waitFor(() => {
      expect(factsOf()["Revision"]).toBe("rev-bbbbbbbbbbbbCopy");
    });
    expect(factsOf()["Promoted to"]).toBe(
      "prod-euThe Clusters of prod have different Revisions now.",
    );
  });

  test("say when there is no Plugin, no Revision and no Environment", async () => {
    const first = open("/plugins", [environmentOf("prod")], { plugins: [] });
    await screen.findByText("The Revision holds no Plugin.");
    act(() => {
      first.services.router.navigate("/plugins?environment=qa");
    });
    await screen.findByText("There is no Environment qa, or your roles do not cover it.");
    first.server.on("environments.list", () => ({
      environments: [omit(environmentOf("new", { clusters: [] }), "revision")],
    }));
    act(() => {
      first.services.router.navigate("/");
    });
    act(() => {
      first.services.router.navigate("/plugins");
    });
    await screen.findByText("new has no Revision yet.");
  });

  test("have nothing to choose from for a user whose roles cover no Environment", async () => {
    open("/plugins", []);
    await screen.findByText("There is no Environment, or your roles cover none.");
    expect(screen.queryByRole("table")).toBeNull();
  });

  test("say why a Revision cannot be read", async () => {
    const { server } = open("/plugins?digest=sha256:0", [environmentOf("prod")]);
    server.on("revisions.get", () => refuse(404, "RZ-CP-025", "no Revision sha256:0"));
    await screen.findByText(/^Reading the Revision failed/);
  });
});

test.each([
  [
    `ghcr.io/acme/geo:1.4.0@${digestOf("7")}`,
    { name: "ghcr.io/acme/geo", tag: "1.4.0", digest: digestOf("7") },
    `ghcr.io/acme/geo@${digestOf("7")}`,
  ],
  [
    `Registry.example:5000/Geo@${digestOf("7")}`,
    { name: "Registry.example:5000/Geo", tag: undefined, digest: digestOf("7") },
    `registry.example:5000/Geo@${digestOf("7")}`,
  ],
])("the image %s has its parts and its artifact's name", (reference, image, artifact) => {
  expect(imageOf(reference)).toEqual(image);
  expect(artifactOf(imageOf(reference))).toBe(artifact);
});

test.each<[PluginSpec["limits"], string]>([
  [{ memoryBytes: 1_048_576 }, "1.0 MiB of memory"],
  [{ memoryBytes: "16Mi", timeout: "10ms" }, "16Mi of memory, 10ms a call"],
  [{}, ""],
])("the limits %j are %j", (limits, want) => {
  expect(limitsText({ image: "", abi: "", phases: [], limits: limits ?? {} })).toBe(want);
});

test("an Environment without a complete Rollout stands for its newest Revision", () => {
  const environment = environmentOf("prod", { clusters: [{ name: "prod-eu" }] });
  expect(currentOf({ ...environment, revision: digestOf("c") })).toBe(digestOf("c"));
  expect(currentOf(omit(environment, "revision"))).toBeUndefined();
});
