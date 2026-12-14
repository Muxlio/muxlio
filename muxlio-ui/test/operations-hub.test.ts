import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import vm from "node:vm";
import test from "node:test";

const format = readFileSync(
  new URL("./.generated/format.js", import.meta.url),
  "utf8",
);
const usage = readFileSync(
  new URL("./.generated/usage-summary.js", import.meta.url),
  "utf8",
);
const operations = readFileSync(
  new URL("./.generated/operations.js", import.meta.url),
  "utf8",
);
const hub = readFileSync(
  new URL("./.generated/operations-hub.js", import.meta.url),
  "utf8",
);
const helpers = vm.runInNewContext(
  `${format}\n${usage}\n${operations}\n${hub};({evidenceDocument,reportRows,evidenceMarkup,hubAccounting,hubClientPage,comparisonMarkup,attemptRowMarkup})`,
  {
    document: {
      addEventListener() {},
      getElementById() {
        return null;
      },
    },
    loadWorkers() {},
    showWbTab() {},
    esc: (s) =>
      String(s ?? "").replace(
        /[&<>"']/g,
        (c) =>
          ({
            "&": "&amp;",
            "<": "&lt;",
            ">": "&gt;",
            '"': "&quot;",
            "'": "&#39;",
          })[c],
      ),
    stateClass: () => "",
    date: String,
    current: null,
  },
);

test("cancelled attempts with unresolved effects can be resolved", () => {
  const row = helpers.attemptRowMarkup({
    id: "attempt",
    runId: "run",
    state: "cancelled",
    awaitReconciliationReason: "External outcome unknown",
  });
  assert.match(row, /Resolve uncertain execution/);
  assert.doesNotMatch(
    helpers.attemptRowMarkup({ id: "done", state: "cancelled" }),
    /Resolve uncertain execution/,
  );
});

test("the schedule picker distinguishes versions and submits the selected digest", async () => {
  const launch = readFileSync(
    new URL("./.generated/workflow-launch.js", import.meta.url),
    "utf8",
  );
  const digest = (character: string) => "sha256:" + character.repeat(64);
  const version = (character: string, current: boolean, retired = false) => ({
    digest: digest(character),
    name: "Example workflow",
    createdAt: "2026-01-01T00:00:00Z",
    workflows: [{ workflowId: "example", current }],
    retired,
  });
  const sharedVersion = version("a", true);
  sharedVersion.workflows.push({ workflowId: "archive", current: false });
  const archiveVersion = {
    ...version("d", true),
    createdAt: "2026-01-02T00:00:00Z",
    workflows: [{ workflowId: "archive", current: true }],
  };
  const form = {
    elements: {
      id: { value: "example-schedule" },
      workflowDigest: { value: digest("b") },
      workspaceId: { value: "default" },
      input: { value: "{}" },
      kind: { value: "once", onchange() {} },
      startAt: { value: "" },
      overlap: { value: "skip" },
      maxCatchUp: { value: "1" },
      namedItem(name: string) {
        return this[name] ?? null;
      },
    },
    querySelectorAll: () => [],
    querySelector: () => null,
  };
  let markup = "";
  let submit: (value: typeof form) => Promise<void> = async () => {};
  const context = vm.createContext({
    document: {
      addEventListener() {},
      getElementById: () => null,
      querySelector: () => ({
        addEventListener() {},
        querySelector: () => ({ addEventListener() {} }),
        querySelectorAll: () => [],
      }),
    },
    esc: String,
    date: String,
    loadWorkers() {},
    showWbTab() {},
    URLSearchParams,
    AbortSignal,
    currentRoute: () => "/automation",
    CSS: { escape: (s: string) => s },
    async uiFetch(path: string) {
      if (path.startsWith("/v1/workspaces")) {
        return {
          ok: true,
          status: 200,
          json: async () => ({
            workspaces: [
              { workspaceId: "default", status: "configured" },
              { workspaceId: "staging", status: "configured" },
            ],
            hasMore: false,
          }),
        };
      }
      throw new Error(`Unexpected uiFetch: ${path}`);
    },
    async api(path: string, init?: RequestInit) {
      if (path === "/v1/workflow-versions") {
        return {
          workflowVersions: [
            version("b", false),
            sharedVersion,
            version("c", false, true),
            archiveVersion,
          ],
        };
      }
      assert.equal(path, "/v1/schedules");
      assert.equal(init?.method, "POST");
      assert.equal(JSON.parse(String(init?.body)).workflowDigest, digest("b"));
    },
    captureDialog(_title: string, fields: string, handler: typeof submit) {
      markup = fields;
      submit = handler;
      return form;
    },
  });
  vm.runInContext(
    `${launch}\n${operations}\n${hub}\nhubDialog = captureDialog;
     loadAutomation = async () => {};
     hubState.automation = "schedules";`,
    context,
  );
  await vm.runInContext("createOperationalAutomation()", context);
  assert.match(
    markup,
    /<optgroup label="Default versions">.*Example workflow · example · 2026-01-01T00:00:00Z · a{12}<\/option><\/optgroup><optgroup label="Other versions">.*Example workflow · example · 2026-01-01T00:00:00Z · b{12}<\/option><\/optgroup>/,
  );
  assert.ok(!markup.includes(digest("c")));
  assert.equal(markup.split(digest("a")).length, 2);
  await submit(form);
});

test("worker operations show configured slots and zero capacity as draining", async () => {
  const elements = Object.fromEntries(
    ["workerRoster", "workerCapacitySummary", "workerList"].map((id) => [
      id,
      { innerHTML: "" },
    ]),
  );
  const context = vm.createContext({
    document: {
      addEventListener() {},
      getElementById: (id) => elements[id],
    },
    loadWorkers() {},
    attemptRowMarkup() {},
    renderRunOperations() {},
    showWbTab() {},
    api: async () => ({
      serverTime: "2026-01-01T00:00:00Z",
      registeredWorkers: [
        {
          workerId: "accepting",
          capacity: 4,
          lastSeen: "2026-01-01T00:00:00Z",
        },
        { workerId: "paused", capacity: 0, lastSeen: "2026-01-01T00:00:00Z" },
      ],
      workers: [
        {
          workerId: "paused",
          runId: "finishing",
          activationId: "work",
          leaseUntil: "2026-01-01T00:01:00Z",
          generation: 1,
          state: "active",
        },
      ],
    }),
    replaceHTMLPreservingDetails: (el, html) => (el.innerHTML = html),
    stateClass: String,
    esc: String,
    date: String,
    fmtDuration: String,
  });
  vm.runInContext(hub, context);
  await vm.runInContext("loadWorkers()", context);
  assert.match(elements.workerRoster.innerHTML, /Occupied \/ configured slots/);
  assert.match(
    elements.workerRoster.innerHTML,
    /accepting.*state idle.*0 \/ 4/,
  );
  assert.match(
    elements.workerRoster.innerHTML,
    /paused.*state draining.*1 \/ 0/,
  );
  assert.match(elements.workerCapacitySummary.innerHTML, /0 \/ 4/);
});

test("evidence import recognizes actual evaluation and raw benchmark bundles", () => {
  const report = { manifest: { datasetId: "typed" }, results: [] };
  assert.equal(helpers.evidenceDocument([report]).kind, "evaluation");
  const raw = helpers.evidenceDocument([
    { suite: "muxlio-reference/v1", schemaVersion: 1 },
    { schemaVersion: 1, case: "generic", correct: false },
  ]);
  assert.equal(raw.kind, "benchmark");
  assert.equal(raw.document.observations[0].correct, false);
  assert.throws(() => helpers.evidenceDocument([{ random: "file" }]));
});
test("evaluation views retain zero scores and unavailable usage without claiming missing cases", () => {
  const report = {
    name: "<script>bad</script>",
    kind: "evaluation",
    document: {
      manifest: { datasetId: "cases", versions: [{ id: "v1" }, { id: "v2" }] },
      results: [
        {
          versionId: "v1",
          caseId: "<img>",
          durationMs: 0,
          execution: {
            state: "succeeded",
            success: true,
            accounting: {
              tokens: { knownSubtotal: "0", completeness: "partial" },
              costs: [],
              credits: [],
            },
          },
          scores: { quality: { value: 0 } },
        },
      ],
    },
  };
  const html = helpers.evidenceMarkup(report);
  assert.match(html, /quality: 0/);
  assert.match(html, /Tokens: 0 · partial/);
  assert.match(html, /Expected case identities are not included/);
  assert.match(html, /v2/);
  assert.doesNotMatch(html, /<script>|<img>|NaN|undefined/);
});
test("benchmark views retain failed and uncollected repetitions", () => {
  const report = {
    name: "recorded",
    kind: "benchmark",
    document: {
      manifest: {
        suite: "muxlio-reference/v1",
        cases: ["generic"],
        repetitions: 3,
      },
      observations: [
        { case: "generic", repetition: 1, correct: false, wallTimeMs: 3600000 },
      ],
    },
  };
  const html = helpers.evidenceMarkup(report);
  assert.match(html, /0 \/ 1/);
  assert.match(html, /Missing cases<\/span><strong>2<\/strong>/);
  assert.match(html, /1h 0m/);
  assert.match(
    helpers.hubAccounting({
      tokens: { knownSubtotal: null, completeness: "unknown" },
      costs: [
        {
          currency: "USD",
          basis: "api-equivalent",
          value: { knownSubtotal: "0", completeness: "partial" },
        },
      ],
    }),
    /USD · API-equivalent estimate: 0 · partial/,
  );
});
test("large imported result collections render bounded pages", () => {
  const rows = Array.from({ length: 125 }, (_, n) => n);
  let count;
  const html = helpers.hubClientPage("results", rows, (items) => {
    count = items.length;
    return items.join(",");
  });
  assert.equal(count, 50);
  assert.match(html, /data-offset="50"/);
  assert.doesNotMatch(html, /,124/);
});

test("operations dashboard includes subsystem health in summary", async () => {
  const elements = Object.fromEntries(
    ["operationsSummary", "operationsList", "operationKind"].map((id) => [
      id,
      { innerHTML: "", value: "attention" },
    ]),
  );
  const context = vm.createContext({
    document: {
      addEventListener() {},
      getElementById: (id) => elements[id] ?? null,
      querySelectorAll: () => [],
    },
    loadWorkers() {},
    attemptRowMarkup() {},
    renderRunOperations() {},
    showWbTab() {},
    api: async (path: string) => {
      const url = new URL(path, "http://localhost");
      if (url.searchParams.get("kind") === "subsystems") {
        return {
          admission: {
            ready: false,
            reason: "Coordinator storage is unavailable",
          },
          subsystems: [
            {
              name: "subscription_dispatch",
              status: "ok",
              consecutiveFailures: 0,
            },
            {
              name: "env_reconcile",
              status: "degraded",
              consecutiveFailures: 3,
              latestFailure: "artifact transfer: timeout",
              lastSuccessAt: "2026-01-02T03:04:05Z",
              pendingCount: 0,
            },
          ],
        };
      }
      return {
        items: [],
        counts: { attention: 0, queue: 2, detached: 0, recovery: 0 },
        hasMore: false,
      };
    },
    replaceHTMLPreservingDetails: (el, html) => (el.innerHTML = html),
    stateClass: String,
    esc: (s) => String(s ?? ""),
    date: String,
    fmtDuration: String,
    currentRoute: () => "/operations",
  });
  vm.runInContext(`${format}\n${usage}\n${operations}\n${hub}`, context);
  await vm.runInContext("loadOpsDashboard()", context);
  const summary = elements.operationsSummary.innerHTML;
  assert.match(summary, /Background subsystems/i);
  // A degraded subsystem must appear as not-healthy.
  assert.doesNotMatch(summary, /\d+ healthy/);
  // The degraded subsystem count must be mentioned.
  assert.match(summary, /1 degraded/);
  assert.match(summary, /Coordinator storage is unavailable/);
  assert.match(summary, /artifact transfer: timeout/);
  assert.match(summary, /0 pending/);
  assert.match(summary, /Last success/);
});

test("operations dashboard shows all healthy when all subsystems ok", async () => {
  const elements = Object.fromEntries(
    ["operationsSummary", "operationsList", "operationKind"].map((id) => [
      id,
      { innerHTML: "", value: "attention" },
    ]),
  );
  const context = vm.createContext({
    document: {
      addEventListener() {},
      getElementById: (id) => elements[id] ?? null,
      querySelectorAll: () => [],
    },
    loadWorkers() {},
    attemptRowMarkup() {},
    renderRunOperations() {},
    showWbTab() {},
    api: async (path: string) => {
      const url = new URL(path, "http://localhost");
      if (url.searchParams.get("kind") === "subsystems") {
        return {
          subsystems: [
            {
              name: "subscription_dispatch",
              status: "ok",
              consecutiveFailures: 0,
            },
            { name: "env_reconcile", status: "ok", consecutiveFailures: 0 },
          ],
        };
      }
      return {
        items: [],
        counts: { attention: 0, queue: 0, detached: 0, recovery: 0 },
        hasMore: false,
      };
    },
    replaceHTMLPreservingDetails: (el, html) => (el.innerHTML = html),
    stateClass: String,
    esc: (s) => String(s ?? ""),
    date: String,
    fmtDuration: String,
    currentRoute: () => "/operations",
  });
  vm.runInContext(`${format}\n${usage}\n${operations}\n${hub}`, context);
  await vm.runInContext("loadOpsDashboard()", context);
  const summary = elements.operationsSummary.innerHTML;
  assert.match(summary, /2 healthy/);
});

test("schedule inspection summary, pinned workflow picker, exact JSON input, and preview formatting", async () => {
  const jsonJs = readFileSync(
    new URL("./.generated/json.js", import.meta.url),
    "utf8",
  );
  const componentsJs = readFileSync(
    new URL("./.generated/components.js", import.meta.url),
    "utf8",
  );
  const launchJs = readFileSync(
    new URL("./.generated/workflow-launch.js", import.meta.url),
    "utf8",
  );
  const retiredDigest = "sha256:" + "e".repeat(64);
  const activeDigest = "sha256:" + "f".repeat(64);
  const rawSchedulePayload =
    `{"id":"nightly","revision":4,"managedBy":"ops-deploy","workflowId":"nightly-flow",` +
    `"workflowDigest":"${retiredDigest}","effectivePlanDigest":"${retiredDigest}",` +
    `"workspaceId":"prod","environmentProfile":"strict-sandbox",` +
    `"input":{"bigId":9007199254740993,"nested":[10000000000000001]},` +
    `"kind":"cron","startAt":"2026-12-01T00:00:00Z","cron":"17 */4 * * 1-5",` +
    `"timezone":"America/New_York","overlap":"queue","maxCatchUp":3,"paused":false,"nextFire":"2026-12-01T04:17:00Z"}`;

  const context = vm.createContext({
    document: {
      addEventListener() {},
      getElementById: () => null,
      querySelector: () => ({
        addEventListener() {},
        querySelector: () => ({ addEventListener() {} }),
        querySelectorAll: () => [],
      }),
    },
    loadWorkers() {},
    showWbTab() {},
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
    stateClass: String,
    date: (v: unknown) => String(v),
    current: null,
    uiFetch: async () => ({
      ok: true,
      status: 200,
      text: async () => rawSchedulePayload,
    }),
    api: async () => ({}),
  });
  vm.runInContext(
    `${launchJs}\n${componentsJs}\n${jsonJs}\n${format}\n${usage}\n${operations}\n${hub}`,
    context,
  );

  const exact = await vm.runInContext(`fetchExactSchedule("nightly")`, context);
  assert.match(exact.inputText, /9007199254740993/);
  assert.match(exact.inputText, /10000000000000001/);

  const summaryHtml = vm.runInContext(
    `renderScheduleInspectionSummary(${rawSchedulePayload})`,
    context,
  );
  for (const expected of [
    "nightly",
    "r4",
    "Managed by ops-deploy",
    retiredDigest,
    "nightly-flow",
    "prod",
    "strict-sandbox",
    "America/New_York",
    "queue",
    "17 */4 * * 1-5",
  ]) {
    assert.ok(summaryHtml.includes(expected), `Summary missing ${expected}`);
  }

  const pickerHtml = vm.runInContext(
    `renderScheduleWorkflowPicker(${JSON.stringify([
      {
        digest: activeDigest,
        name: "Active flow",
        createdAt: "2026-12-01T00:00:00Z",
        workflows: [{ workflowId: "nightly-flow", current: true }],
        retired: false,
      },
    ])}, "${retiredDigest}", "nightly-flow")`,
    context,
  );
  assert.ok(
    pickerHtml.includes(retiredDigest),
    "Retired pinned digest must remain selectable",
  );

  const previewHtml = vm.runInContext(
    `renderSchedulePreviewOccurrences({ valid: true, nextOccurrences: ["2026-12-01T04:17:00Z", "2026-12-01T08:17:00Z"] })`,
    context,
  );
  assert.match(previewHtml, /Next 2 occurrences:/);
  assert.match(previewHtml, /12\/1\/2026, 4:17:00 AM/);

  const invalidPreviewHtml = vm.runInContext(
    `renderSchedulePreviewOccurrences({ valid: false, error: "invalid cron field" })`,
    context,
  );
  assert.match(invalidPreviewHtml, /invalid cron field/);
});

test("the webhook creation form discovers environment profiles and submits the selection", async () => {
  const launch = readFileSync(
    new URL("./.generated/workflow-launch.js", import.meta.url),
    "utf8",
  );
  const digest = "sha256:" + "b".repeat(64);
  const form = {
    elements: {
      id: { value: "hook" },
      workflowDigest: { value: digest },
      secret: { value: "" },
      mapping: { value: "" },
      dedup: { value: "86400" },
      workspaceId: { value: "default" },
      environmentProfile: { value: "strict-sandbox" },
      namedItem(name: string) {
        return this[name] ?? null;
      },
    },
    querySelectorAll: () => [],
    querySelector: () => null,
  };
  let markup = "";
  let submit: (value: typeof form) => Promise<void> = async () => {};
  let triggerBody: any = null;
  const context = vm.createContext({
    document: {
      addEventListener() {},
      getElementById: () => null,
      querySelector: () => ({
        addEventListener() {},
        querySelector: () => ({ addEventListener() {} }),
        querySelectorAll: () => [],
      }),
    },
    esc: String,
    date: String,
    loadWorkers() {},
    showWbTab() {},
    URLSearchParams,
    AbortSignal,
    currentRoute: () => "/automation",
    CSS: { escape: (s: string) => s },
    async uiFetch(path: string) {
      if (path.startsWith("/v1/workspaces")) {
        return {
          ok: true,
          status: 200,
          json: async () => ({
            workspaces: [{ workspaceId: "default", status: "configured" }],
            hasMore: false,
          }),
        };
      }
      throw new Error(`Unexpected uiFetch: ${path}`);
    },
    async api(path: string, init?: RequestInit) {
      if (path === "/v1/workflow-versions") {
        return {
          workflowVersions: [
            {
              digest,
              name: "Hook flow",
              createdAt: "2026-01-01T00:00:00Z",
              workflows: [{ workflowId: "hook-flow", current: true }],
              retired: false,
            },
          ],
        };
      }
      if (path === "/v1/environment-profiles") {
        return {
          profiles: [
            { name: "standard", runtime: "local" },
            { name: "strict-sandbox", runtime: "container" },
          ],
        };
      }
      assert.equal(path, "/v1/triggers");
      assert.equal(init?.method, "POST");
      triggerBody = JSON.parse(String(init?.body));
    },
    captureDialog(_title: string, fields: string, handler: typeof submit) {
      markup = fields;
      submit = handler;
      return form;
    },
  });
  vm.runInContext(
    `${launch}\n${operations}\n${hub}\nhubDialog = captureDialog;
     loadAutomation = async () => {};
     hubState.automation = "triggers";`,
    context,
  );
  await vm.runInContext("createOperationalAutomation()", context);
  assert.match(markup, /strict-sandbox/);
  assert.ok(markup.includes('name="environmentProfile"'));
  await submit(form);
  assert.equal(triggerBody.environmentProfile, "strict-sandbox");
  assert.equal(triggerBody.workflowDigest, digest);
  assert.equal(triggerBody.workspaceId, "default");
});

test("retention pins summary is spaced from the pins table", async () => {
  const elements = Object.fromEntries(
    ["retentionPins", "retentionPolicy"].map((id) => [id, { innerHTML: "" }]),
  );
  const context = vm.createContext({
    document: {
      addEventListener() {},
      getElementById: (id) => elements[id] ?? null,
      querySelectorAll: () => [],
    },
    loadWorkers() {},
    attemptRowMarkup() {},
    renderRunOperations() {},
    showWbTab() {},
    api: async (path: string) => {
      assert.match(path, /^\/v1\/retention\?offset=0&limit=50$/);
      return {
        total: 2,
        pins: [{ kind: "run", id: "run-a" }],
        hasMore: false,
        policy: {},
      };
    },
    replaceHTMLPreservingDetails: (el, html) => (el.innerHTML = html),
    stateClass: String,
    esc: String,
    date: String,
    fmtDuration: String,
  });
  vm.runInContext(hub, context);
  await vm.runInContext("loadRetention()", context);
  const html = elements.retentionPins.innerHTML;
  assert.match(
    html,
    /^<p class="subtle retention-pins-summary">/,
    "summary should be a direct child of #retentionPins so the spacing rule applies",
  );
  assert.match(html, /2 explicit pins\./);
  assert.match(html, /Kind/);
  assert.match(html, /Pinned identity/);
  assert.ok(
    html.indexOf("retention-pins-summary") < html.indexOf("tablebox"),
    "summary should precede the pins table",
  );
  const css = readFileSync(new URL("../dist/app.css", import.meta.url), "utf8");
  assert.match(
    css,
    /#retentionPins>\.retention-pins-summary\{margin:0 0 16px\}/,
    "retention summary should have bottom spacing before the table",
  );
});
