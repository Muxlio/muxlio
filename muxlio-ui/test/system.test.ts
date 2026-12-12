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

function createSystemHarness(
  apiMock: (path: string, opts?: any) => Promise<any>,
) {
  const elements: Record<string, any> = {
    systemSummaryCards: { innerHTML: "" },
    systemComparisonNotice: { innerHTML: "" },
    systemContent: { innerHTML: "", querySelectorAll: () => [] },
    refreshSystemConfigBtn: {
      disabled: false,
      handlers: [],
      addEventListener(_t: string, fn: any) {
        this.handlers.push(fn);
      },
    },
    restartServiceBtn: {
      disabled: false,
      handlers: [],
      addEventListener(_t: string, fn: any) {
        this.handlers.push(fn);
      },
    },
    restartServiceStatus: { textContent: "" },
  };
  const timers: Array<() => void> = [];
  const ctx: any = {
    document: {
      addEventListener() {},
      getElementById(id: string) {
        return elements[id] || null;
      },
      querySelectorAll() { return []; },
    },
    window: {
      setTimeout(fn: () => void) {
        timers.push(fn);
      },
    },
    navigator: { clipboard: null },
    api: apiMock,
    message() {},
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
    `${format}\n${system};({loadSystemConfig,renderSystemConfig})`,
    ctx,
  );
  const runTimers = async () => {
    const pending = timers.splice(0);
    for (const fn of pending) fn();
    await new Promise((resolve) => setImmediate(resolve));
    await new Promise((resolve) => setImmediate(resolve));
  };
  return { elements, runTimers, ...exports };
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
      envOverrides: [{ envVar: "MUXLIO_ADDR", field: "addr", applied: true }],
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
      summary:
        "1 configuration section(s) differ from the active running service",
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
  assert.match(harness.elements.systemSummaryCards.innerHTML, /Workspaces/);
  // workspace table rendered; XSS escaped
  assert.match(harness.elements.systemContent.innerHTML, /repo&lt;xss&gt;/);
  assert.doesNotMatch(harness.elements.systemContent.innerHTML, /<script>|repo<xss>/);
  // per-row remove command present
  assert.match(harness.elements.systemContent.innerHTML, /muxlio workspace remove repo/);
});

test("system view merges configured workspace bindings with observed owner state", async () => {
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
      envOverrides: [],
      fieldProvenance: {},
    },
    effective: {
      addr: "127.0.0.1:7600",
      runtimeDir: "/var/lib/muxlio",
      workspaces: [
        {
          workspaceId: "primary",
          workerId: "worker-a",
          path: "/srv/primary",
          aliases: ["main"],
          digestConfigured: true,
          digest: "sha256:abc",
        },
        {
          workspaceId: "secondary",
          workerId: "worker-b",
          path: "/srv/secondary",
          digestConfigured: false,
        },
      ],
      capabilities: [],
      workerCapacity: 2,
      effectiveAttemptTimeout: "45s",
      effectiveShutdownGrace: "10s",
      isolationBackends: [],
      executors: [],
      environmentProfiles: [],
      protectedProfiles: { configured: false, count: 0, redacted: true },
      workerEnv: { configured: false, keys: [] },
      auth: {
        tokenConfigured: false,
        tokenSource: "",
        tokenFileConfigured: false,
        workerTokenConfigured: false,
        scopedGrantsCount: 0,
        tlsEnabled: false,
        tlsCertConfigured: false,
        tlsKeyConfigured: false,
      },
      mcp: { configured: false, tlsEnabled: false, tokenFileConfigured: false },
      admission: { configured: false },
    },
    comparison: {
      status: "in_sync",
      unappliedChanges: false,
      changedSections: [],
      summary: "Configuration matches the running service.",
    },
    validation: {
      static: { status: "valid", summary: "", checks: [] },
      runtime: { status: "ready", summary: "", checks: [] },
    },
    observed: {
      observedAt: "2026-12-11T19:05:00Z",
      uptimeSeconds: 60,
      registeredWorkers: 2,
      connectedWorkers: 1,
      drainingWorkers: 0,
      totalCapacity: 2,
      activeAssignments: 0,
      subsystems: [],
    },
  };
  const catalog = {
    workspaces: [
      {
        workspaceId: "primary",
        aliases: ["main", "prod"],
        aliasesOmitted: 1,
        workerId: "worker-a",
        digestConfigured: true,
        digest: "sha256:abc",
        ownerConnected: true,
        status: "ready",
      },
      {
        workspaceId: "secondary",
        workerId: "worker-b",
        digestConfigured: false,
        ownerConnected: false,
        status: "owner_offline",
      },
    ],
    observedAt: "2026-12-11T19:05:00Z",
    hasMore: false,
    limit: 200,
  };

  const harness = createSystemHarness(async () => snapshot);
  harness.renderSystemConfig(snapshot, catalog);

  assert.match(harness.elements.systemSummaryCards.innerHTML, /Workers online/);
  assert.match(harness.elements.systemSummaryCards.innerHTML, /1 \/ 2/);
  assert.match(harness.elements.systemContent.innerHTML, /\bonline\b/);
  assert.match(harness.elements.systemContent.innerHTML, /owner_offline/);
  assert.match(harness.elements.systemContent.innerHTML, /\+1 more/);
  assert.match(harness.elements.systemContent.innerHTML, /abc/);
  // unpinned digest shown as — when no digest configured
  assert.match(harness.elements.systemContent.innerHTML, /—/);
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

test("system view does not offer removal of the reserved default workspace", () => {
  const snapshot = {
    serviceVersion: "0.2.0-test",
    source: { configPath: "/etc/muxlio/config.json" },
    effective: {
      workspaces: [
        {
          workspaceId: "default",
          workerId: "local",
          path: "/srv/default",
          aliases: [],
          digestConfigured: false,
        },
        {
          workspaceId: "primary",
          workerId: "local",
          path: "/srv/primary",
          aliases: [],
          digestConfigured: false,
        },
      ],
    },
    observed: { uptimeSeconds: 60, registeredWorkers: 1, connectedWorkers: 1 },
  };
  const harness = createSystemHarness(async () => snapshot);
  harness.renderSystemConfig(snapshot, null);
  assert.match(harness.elements.systemContent.innerHTML, /<code>default<\/code>/);
  assert.doesNotMatch(
    harness.elements.systemContent.innerHTML,
    /muxlio workspace remove default/,
  );
  assert.match(
    harness.elements.systemContent.innerHTML,
    /muxlio workspace remove primary/,
  );
});

test("isUIPath recognizes /system route", () => {
  const { isUIPath } = vm.runInNewContext(`${core};({isUIPath})`, {
    location: {
      pathname: "/system",
      search: "",
      hash: "",
      href: "http://127.0.0.1/system",
    },
    window: {
      history: { replaceState() {}, pushState() {} },
      dispatchEvent() {},
    },
    document: {
      addEventListener() {},
      querySelector() {
        return null;
      },
    },
  });
  assert.equal(isUIPath("/system"), true);
  assert.equal(isUIPath("/system/"), true);
});

function restartHarness(
  calls: Array<{ path: string; opts?: any }>,
  responses: Array<any>,
) {
  let index = 0;
  const harness = createSystemHarness(async (path: string, opts?: any) => {
    calls.push({ path, opts });
    const response = responses[Math.min(index, responses.length - 1)];
    index++;
    if (response instanceof Error) throw response;
    return response;
  });
  return harness;
}

async function flush() {
  await new Promise((resolve) => setImmediate(resolve));
  await new Promise((resolve) => setImmediate(resolve));
}

test("restart control accepts, reports draining work and deadline, then confirms recovery", async () => {
  const calls: Array<{ path: string; opts?: any }> = [];
  const harness = restartHarness(calls, [
    {
      status: "accepted",
      activeExecutions: 2,
      operation: { instancePid: 111, drainDeadline: "10s", status: "accepted" },
    },
    {
      status: "ready",
      instancePid: 111,
      newInstancePid: 222,
      message: "recovery complete",
    },
    { status: "unavailable" },
  ]);
  const trigger = harness.elements.restartServiceBtn.handlers[0];
  assert.ok(trigger, "restart button must register a handler");
  await trigger();
  assert.match(
    harness.elements.restartServiceStatus.textContent,
    /Accepted\. Draining 2 active execution\(s\)/,
  );
  assert.match(harness.elements.restartServiceStatus.textContent, /10s/);
  assert.match(
    harness.elements.restartServiceStatus.textContent,
    /reconciliation/,
  );
  await flush();
  await harness.runTimers();
  assert.match(
    harness.elements.restartServiceStatus.textContent,
    /durable execution recovery is ready/,
  );
  assert.equal(harness.elements.restartServiceBtn.disabled, false);
  assert.equal(calls[0].path, "/v1/system/restart");
  assert.equal(calls[0].opts?.method, "POST");
  assert.equal(calls[1].path, "/v1/system/restart");
  // After restart confirms, loadSystemConfig fires two parallel requests
  const reloadPaths = new Set(calls.slice(2).map((c) => c.path));
  assert.ok(reloadPaths.has("/v1/system/config"), "should reload config");
  assert.ok(reloadPaths.has("/v1/workspaces?limit=200"), "should reload workspaces");
});

test("restart control surfaces failure and keeps the action available", async () => {
  const harness = restartHarness(
    [],
    [
      {
        status: "accepted",
        activeExecutions: 0,
        operation: { instancePid: 111, drainDeadline: "10s" },
      },
      {
        status: "failed",
        instancePid: 111,
        message: "service failed to start after restart",
      },
    ],
  );
  await harness.elements.restartServiceBtn.handlers[0]();
  await flush();
  await harness.runTimers();
  assert.match(
    harness.elements.restartServiceStatus.textContent,
    /Restart failed: service failed to start after restart/,
  );
  assert.equal(harness.elements.restartServiceBtn.disabled, false);
});

test("restart control reports disconnection while waiting for the same runtime", async () => {
  const harness = restartHarness(
    [],
    [
      {
        status: "accepted",
        activeExecutions: 1,
        operation: { instancePid: 111, drainDeadline: "10s" },
      },
      Object.assign(new Error("network unreachable"), { status: 0 }),
    ],
  );
  await harness.elements.restartServiceBtn.handlers[0]();
  await flush();
  await harness.runTimers();
  assert.match(
    harness.elements.restartServiceStatus.textContent,
    /Service disconnected/,
  );
});

test("restart control reports a rejected request without draining", async () => {
  const harness = restartHarness(
    [],
    [
      Object.assign(
        new Error("restart unavailable: authentication configuration changed"),
        { status: 409 },
      ),
    ],
  );
  await harness.elements.restartServiceBtn.handlers[0]();
  await flush();
  assert.match(
    harness.elements.restartServiceStatus.textContent,
    /restart unavailable: authentication configuration changed/,
  );
  assert.equal(harness.elements.restartServiceBtn.disabled, false);
});
