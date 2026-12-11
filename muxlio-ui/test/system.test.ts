import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import vm from "node:vm";
import test from "node:test";

const format = readFileSync(
  new URL("./.generated/format.js", import.meta.url),
  "utf8",
);
const system = readFileSync(
  new URL("./.generated/system.js", import.meta.url),
  "utf8",
);
const core = readFileSync(
  new URL("./.generated/core.js", import.meta.url),
  "utf8",
);

function createSystemHarness(apiMock: (path: string) => Promise<any>) {
  const elements: Record<string, any> = {
    systemSummaryCards: { innerHTML: "" },
    systemComparisonNotice: { innerHTML: "" },
    systemContent: { innerHTML: "" },
    refreshSystemConfigBtn: { disabled: false, addEventListener() {} },
  };
  const ctx: any = {
    document: {
      addEventListener() {},
      getElementById(id: string) {
        return elements[id] || null;
      },
    },
    api: apiMock,
    esc: (s: unknown) =>
      String(s ?? "").replace(
        /[&<>"']/g,
        (c) =>
          ({
            "&": "&amp;",
            "<": "&lt;",
            ">": "&gt;",
            '"': "&quot;",
            "'": "&#39;",
          })[c]!,
      ),
  };
  const exports = vm.runInNewContext(
    `${format}\n${system};({loadSystemConfig,renderSystemConfig,systemToneForStatus})`,
    ctx,
  );
  return { elements, ...exports };
}

test("system view renders effective config, provenance, validation, observed state, and unapplied changes safely", async () => {
  const snapshot = {
    serviceVersion: "0.2.0-test",
    startedAt: "2026-12-11T19:00:00Z",
    deploymentMode: "service",
    observedAt: "2026-12-11T19:05:00Z",
    source: {
      mode: "service",
      configPath: "/etc/muxlio/config.json",
      configPathSource: "flag:--config",
      fileExists: true,
      fileStatus: "loaded",
      envOverrides: [
        { envVar: "MUXLIO_ADDR", field: "addr", applied: true },
      ],
      fieldProvenance: {
        addr: "env:MUXLIO_ADDR",
        workerCapacity: "config_file",
      },
    },
    effective: {
      addr: "127.0.0.1:7600",
      runtimeDir: "/var/lib/muxlio",
      adaptersDir: "/opt/muxlio/adapters",
      uiDir: "/opt/muxlio/ui",
      workspace: "/srv/workspace",
      workspaces: [
        {
          workspaceId: "repo<xss>",
          workerId: "local",
          path: "/srv/workspace",
          aliases: ["main"],
          digestConfigured: false,
        },
      ],
      capabilities: ["codex"],
      workerCapacity: 2,
      attemptTimeoutSeconds: 45,
      effectiveAttemptTimeout: "45s",
      effectiveShutdownGrace: "10s",
      isolationBackends: ["docker-sandbox"],
      admission: { configured: true, globalCap: 8, perRunCap: 3 },
      executors: [
        {
          name: "codex",
          allow: true,
          timeoutSeconds: 30,
          authorizationMode: "restricted",
          envKeys: ["OPENAI_API_KEY"],
          secretHandles: ["HANDLE_A"],
        },
      ],
      environmentProfiles: [
        {
          name: "sandbox",
          runtime: "docker-sandbox",
          networkMode: "coordinator_only",
          allowedCapabilities: ["codex"],
        },
      ],
      protectedProfiles: { configured: true, count: 1, redacted: true },
      workerEnv: { configured: true, keys: ["PATH"] },
      auth: {
        tokenConfigured: true,
        tokenSource: "env:MUXLIO_TOKEN",
        tokenFileConfigured: false,
        workerTokenConfigured: true,
        scopedGrantsCount: 2,
        tlsEnabled: true,
        tlsCertConfigured: true,
        tlsKeyConfigured: true,
      },
      mcp: {
        configured: true,
        listen: "127.0.0.1:9090",
        tlsEnabled: false,
        tokenFileConfigured: true,
      },
    },
    comparison: {
      status: "unapplied_changes",
      unappliedChanges: true,
      changedSections: ["workerCapacity"],
      summary: "1 configuration section(s) differ from the active running service",
    },
    validation: {
      static: {
        status: "valid",
        summary: "All static checks passed.",
        checks: [
          {
            name: "config_source",
            scope: "static",
            status: "pass",
            message: "Configuration source loaded.",
          },
        ],
      },
      runtime: {
        status: "ready",
        summary: "All runtime checks passed.",
        checks: [
          {
            name: "live_workers",
            scope: "workers",
            status: "pass",
            message: "1 connected worker(s) observed.",
          },
        ],
      },
    },
    observed: {
      observedAt: "2026-12-11T19:05:00Z",
      uptimeSeconds: 300,
      registeredWorkers: 1,
      connectedWorkers: 1,
      drainingWorkers: 0,
      totalCapacity: 2,
      activeAssignments: 1,
      subsystems: [{ name: "storage", status: "ok" }],
    },
  };

  const harness = createSystemHarness(async () => snapshot);
  await harness.loadSystemConfig();

  assert.match(harness.elements.systemSummaryCards.innerHTML, /0\.2\.0-test/);
  assert.match(harness.elements.systemSummaryCards.innerHTML, /Unapplied changes/);
  assert.match(harness.elements.systemComparisonNotice.innerHTML, /workerCapacity/);
  assert.match(harness.elements.systemContent.innerHTML, /Configuration Source &amp; Provenance/);
  assert.match(harness.elements.systemContent.innerHTML, /Validation &amp; Environment Checks/);
  assert.match(harness.elements.systemContent.innerHTML, /Observed Runtime &amp; Worker State/);
  assert.match(harness.elements.systemContent.innerHTML, /definitions redacted/);
  assert.doesNotMatch(harness.elements.systemContent.innerHTML, /<script>|repo<xss>/);
  assert.match(harness.elements.systemContent.innerHTML, /repo&lt;xss&gt;/);
});

test("system view handles unauthorized errors cleanly", async () => {
  const harness = createSystemHarness(async () => {
    throw Object.assign(new Error("forbidden"), { status: 403 });
  });
  await harness.loadSystemConfig();
  assert.match(
    harness.elements.systemContent.innerHTML,
    /Operator authorization is required/,
  );
});

test("isUIPath recognizes /system route", () => {
  const { isUIPath } = vm.runInNewContext(`${core};({isUIPath})`, {
    location: { pathname: "/system", search: "", hash: "", href: "http://127.0.0.1/system" },
    window: { history: { replaceState() {}, pushState() {} }, dispatchEvent() {} },
    document: { addEventListener() {}, querySelector() { return null; } },
  });
  assert.equal(isUIPath("/system"), true);
  assert.equal(isUIPath("/system/"), true);
});
