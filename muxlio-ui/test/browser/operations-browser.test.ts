import { port } from "../helpers.ts";
// Optional real-browser regression test. Uses only local mock APIs and never
// connects to the user's coordinator or sends subscriptions to external hosts.
import assert from "node:assert/strict";
import { createServer } from "node:http";
import { once } from "node:events";
import { createUIServer } from "../../src/server.ts";
process.env.MUXLIO_TOKEN = "browser-fixture-token";
const { chromium } = await import(
  process.env.MUXLIO_BROWSER_MODULE || "playwright"
);
const digest = "sha256:" + "a".repeat(64),
  requests = [],
  errors = [];
const previousWorkflowDigest = "sha256:" + "b".repeat(64);
const usage = {
  tokens: { observed: 0, estimated: null, unknown: 1 },
  costUsd: { observed: null, estimated: null, unknown: 1 },
};
const base: Record<string, any> = {
  id: "run-a",
  workflowName: "Operational fixture",
  state: "succeeded",
  createdAt: "2026-01-01T00:00:00Z",
  updatedAt: "2026-01-01T01:00:00Z",
  input: { count: 0 },
  planDigest: digest,
  limits: { maxAttempts: 10, maxTokens: 1000 },
  overview: {
    activations: 1,
    completed: 1,
    attempts: 1,
    latestEventSeq: 3,
    usage,
    attemptStates: { awaiting_reconciliation: 1 },
    heldAttempts: 1,
  },
};
const runs = new Map<string, Record<string, any>>([
  ["run-a", { ...base }],
  ["run-b", { ...base, id: "run-b", input: { count: 1 } }],
]);
const node = {
  id: "node-a",
  runId: "run-a",
  nodeId: "echo",
  scopePath: [],
  occurrence: 0,
  state: "succeeded",
  outputs: { report: { data: "recorded output", mime: "text/plain" } },
};
let held = true,
  pins = [],
  reports = [],
  schedules = [],
  triggers = [],
  subscriptions = [],
  deadletters = [
    {
      id: "delivery",
      subscriptionId: "notify",
      runId: "run-a",
      attempts: 2,
      maxRetries: 1,
      lastError: "Temporary receiver outage",
    },
  ];
const revisions = [
  {
    seq: 5,
    runId: "run-a",
    subjectId: "attempt-a",
    timestamp: "2026-01-01T00:00:00Z",
    payload: {
      activationId: "node-a",
      snapshot: { name: "report", digest, mime: "text/plain" },
    },
  },
];
const coordinator = createServer(async (req, res) => {
  let raw = "";
  for await (const chunk of req) raw += chunk;
  const url = new URL(req.url, "http://localhost"),
    path = url.pathname,
    body = raw ? JSON.parse(raw) : null;
  requests.push({ method: req.method, path, body, raw });
  const send = (value, status = 200) => {
    res.writeHead(status, { "content-type": "application/json" });
    res.end(JSON.stringify(value));
  };
  try {
    if (path === "/healthz") return send({ status: "ok" });
    if (path === "/v1/analytics")
      return send({
        runs: [],
        totalRuns: 0,
        attemptsByRun: {},
        hasMore: false,
      });
    if (path === "/v1/outputs") return send({ outputs: [], hasMore: false });
    if (path === "/v1/runs")
      return send({
        runs: [...runs.values()],
        total: runs.size,
        states: { succeeded: 2 },
      });
    if (path === "/v1/operations") {
      const kind = url.searchParams.get("kind");
      if (kind === "subsystems")
        return send({
          subsystems: [
            {
              name: "subscription_dispatch",
              status: "ok",
              consecutiveFailures: 0,
              updatedAt: base.createdAt,
            },
            {
              name: "env_reconcile",
              status: "degraded",
              consecutiveFailures: 2,
              latestFailure: "artifact transfer: network timeout",
              updatedAt: base.createdAt,
            },
          ],
        });
      return send({
        items: held
          ? [
              {
                kind: "attention",
                runId: "run-a",
                activationId: "node-a",
                attemptId: "attempt-a",
                state: "awaiting_reconciliation",
                reason: "Verify remote outcome",
              },
            ]
          : [],
        counts: { attention: Number(held), queue: 0, detached: 1, recovery: 2 },
        hasMore: false,
      });
    }
    if (path === "/v1/workers")
      return send({
        serverTime: "2026-01-01T00:00:00Z",
        heartbeatWindowSeconds: 90,
        receiptOutboxes: {
          "generic-worker": {
            status: "degraded",
            latestFailure: "Receipt filesystem unavailable",
            consecutiveFailures: 2,
            pendingCount: 0,
            lastSuccessAt: "2025-12-31T23:59:00Z",
          },
        },
        workers: [],
        registeredWorkers: [
          {
            workerId: "generic-worker",
            capacity: 2,
            lastSeen: "2025-12-31T23:59:55Z",
            capabilities: [
              {
                name: "generic/echo",
                readiness: {
                  ready: false,
                  checks: [
                    {
                      name: "binary",
                      passed: false,
                      message: "Executable unavailable",
                    },
                  ],
                },
                contract: {
                  contractVersion: "1",
                  capabilities: { session: true },
                  environment: { digest: "env-digest" },
                },
              },
            ],
          },
          {
            workerId: "stale-worker",
            capacity: 1,
            lastSeen: "2025-12-01T00:00:00Z",
            capabilities: [],
          },
        ],
      });
    if (path === "/v1/workflows")
      return send({ workflows: [], hasMore: false });
    if (path === "/v1/workflow-versions")
      return send({
        workflowVersions: [
          { digest, name: "Echo workflow", createdAt: "2026-01-02T00:00:00Z" },
          {
            digest: previousWorkflowDigest,
            name: "Echo workflow",
            createdAt: "2026-01-01T00:00:00Z",
          },
        ],
      });
    const scheduleAction = path.match(/^\/v1\/schedules\/([^/]+)\/(pause|resume)$/);
    if (scheduleAction) {
      const item = schedules.find((r) => r.id === decodeURIComponent(scheduleAction[1]));
      if (item) {
        item.paused = scheduleAction[2] === "pause";
        item.revision = (item.revision || 1) + 1;
        return send(item);
      }
      return send({}, 404);
    }
    if (path === "/v1/automation") {
      const rows = { schedules, triggers, subscriptions }[body.kind],
        item = rows.find((r) => r.id === body.id);
      if (item) {
        if (body.kind === "schedules") item.paused = !body.enabled;
        else item.enabled = body.enabled;
      }
      return send({ updated: true });
    }
    if (path === "/v1/automation/history")
      return send({
        records:
          url.searchParams.get("kind") === "deadletters"
            ? deadletters
            : [{ state: "started", runId: "run-a", dueAt: base.createdAt }],
        hasMore: false,
      });
    if (path === "/v1/subscriptions/deadletters")
      return send({ deliveries: deadletters });
    if (path.endsWith("/requeue")) {
      deadletters = [];
      return send({ requeued: true });
    }
    for (const [kind, rows] of Object.entries({
      schedules,
      triggers,
      subscriptions,
    })) {
      if (path === `/v1/${kind}`) {
        if (req.method === "POST") {
          const { secret, ...safe } = body;
          rows.push({ ...safe, nextFire: body.startAt, paused: false });
          return send(safe, 201);
        }
        return send({ [kind]: rows });
      }
      if (path.startsWith(`/v1/${kind}/`))
        return send(
          kind === "schedules"
            ? {
                fires: [
                  { state: "started", runId: "run-a", dueAt: base.createdAt },
                ],
              }
            : {
                deliveries: [
                  {
                    state: "delivered",
                    runId: "run-a",
                    timestamp: base.createdAt,
                    attempts: 1,
                  },
                ],
              },
        );
    }
    if (path === "/v1/retention") {
      if (req.method === "POST") {
        if (body.pinned === true) pins.push({ kind: body.kind, id: body.id });
        if (body.pinned === false)
          pins = pins.filter((p) => p.kind !== body.kind || p.id !== body.id);
        if (body.kind === "run" && runs.has(body.id)) {
          runs.get(body.id).pinned = pins.some(
            (p) => p.kind === "run" && p.id === body.id,
          );
          if ("retainedUntil" in body)
            runs.get(body.id).retainedUntil = body.retainedUntil;
        }
        return send({ updated: true });
      }
      return send({
        pins,
        total: pins.length,
        hasMore: false,
        policy: {
          eventHistory: 604800e9,
          stdoutStderr: 259200e9,
          artifacts: 2592000e9,
          caches: 1209600e9,
        },
      });
    }
    if (path === "/v1/reports") {
      if (req.method === "POST") {
        const report = {
          ...body,
          id: `report-${reports.length}`,
          importedAt: base.createdAt,
        };
        reports.push(report);
        return send({ ...report, document: undefined }, 201);
      }
      return send({
        reports: reports.map(({ document, ...r }) => r),
        hasMore: false,
      });
    }
    if (path.startsWith("/v1/reports/"))
      return send(reports.find((r) => r.id === path.split("/").at(-1)));
    if (path === "/v1/revisions")
      return send({ revisions, nextBefore: 5, hasMore: false });
    if (path.startsWith("/v1/artifacts/")) {
      res.writeHead(200, { "content-type": "text/plain" });
      return res.end(req.method === "HEAD" ? undefined : "Snapshot content");
    }
    if (path.startsWith("/v1/runs/")) {
      const [, , , id, part, ...rest] = path.split("/"),
        run = runs.get(id) || base;
      if (!part)
        return send({
          ...run,
          pinned: pins.some((p) => p.kind === "run" && p.id === id),
        });
      if (part === "logs") return send({ logs: [], hasMore: false });
      if (part === "graph")
        return send({ activations: [{ ...node, runId: id }], scopes: [] });
      if (part === "outputs")
        return send({
          outputs: [
            { activationId: node.id, nodeId: node.nodeId, name: "report" },
          ],
          hasMore: false,
        });
      if (part === "input-requests") return send({ requests: [] });
      if (part === "events") {
        if (rest[0] === "stream") return send({}, 404);
        return send({
          events: [3, 2, 1].map((seq) => ({
            seq,
            type: "activation.succeeded",
            timestamp: base.createdAt,
            subjectId: node.id,
          })),
          nextBefore: 1,
          hasMore: false,
        });
      }
      if (part === "attempts") {
        if (rest.at(-1) === "resolve") {
          held = false;
          return send({ resolved: true });
        }
        const a = {
          id: "attempt-a",
          runId: id,
          activationId: node.id,
          executor: "generic/echo",
          state: held ? "awaiting_reconciliation" : "succeeded",
          awaitReconciliationReason: held ? "Verify remote outcome" : "",
          startedAt: base.createdAt,
          executionDurationMs: 0,
          usage: { input: 0, output: 0, cached: 0 },
        };
        return send(rest.length ? a : { attempts: [a], hasMore: false });
      }
      if (part === "activations")
        return send({ ...node, runId: id, attempts: [] });
      if (part === "fork") {
        const created = {
          ...base,
          id: "run-fork",
          state: "created",
          fork: { sourceRunId: id },
        };
        runs.set(created.id, created);
        return send({ runId: created.id, started: body.start }, 201);
      }
      if (part === "compare")
        return send({
          before: runs.get(id),
          after: runs.get(url.searchParams.get("other")),
          beforePlan: { digest },
          afterPlan: { digest },
          inputsChanged: true,
          planChanged: false,
          resultsChanged: true,
          beforeUsage: usage,
          afterUsage: usage,
          reusedOutputs: [],
          activations: [
            {
              nodeId: "echo",
              scopePath: [],
              before: node,
              after: { ...node, outputs: { report: "changed" } },
              changed: true,
            },
          ],
        });
    }
    return send({ message: `Unmocked endpoint ${req.method} ${path}` }, 404);
  } catch (err) {
    send({ message: err.message }, 500);
  }
});
coordinator.listen(0, "127.0.0.1");
await once(coordinator, "listening");
const ui = createUIServer({
  coordinatorURL: new URL(`http://127.0.0.1:${port(coordinator)}`),
});
ui.listen(0, "127.0.0.1");
await once(ui, "listening");
const browser = await chromium.launch({
  headless: true,
  channel: process.env.MUXLIO_BROWSER_CHANNEL || "chrome",
});
const page = await browser.newPage({
  viewport: { width: 1440, height: 1000 },
  timezoneId: "Europe/Dublin",
});
page.on("pageerror", (error) => errors.push(error.message));
const goto = async (hash) => {
  await page.goto(`http://127.0.0.1:${port(ui)}${hash}`);
  await page.waitForTimeout(100);
};
const waitText = async (selector, text) => {
  await page.locator(selector).filter({ hasText: text }).first().waitFor();
};
try {
  await goto("/operations");
  assert.equal(await page.locator("script[src]").count(), 1);
  assert.equal(await page.locator("script[defer]").count(), 1);
  assert.equal(await page.locator("main").count(), 1);
  assert.equal(await page.locator("main .modal").count(), 0);
  assert.equal(await page.locator("[style]").count(), 0);
  const duplicateIds = await page.evaluate(() => {
    const ids = [...document.querySelectorAll("[id]")].map(
      (element) => element.id,
    );
    return ids.filter((id, index) => ids.indexOf(id) !== index);
  });
  assert.deepEqual(duplicateIds, []);
  await page.screenshot({
    path: `${process.env.MUXLIO_BROWSER_ARTIFACT_DIR || "/private/tmp/muxlio-ui-browser-check"}/operations-desktop.png`,
    fullPage: true,
  });
  await waitText("#operationsSummary", "artifact transfer: network timeout");
  await waitText("#operationsList", "Verify remote outcome");
  await page.locator('#operationsList [data-ops-action="resolve"]').click();
  await page
    .locator('dialog textarea[name="reason"]')
    .fill("Confirmed old operation cannot commit");
  await page.locator('dialog input[name="verified"]').check();
  await page.locator('dialog button[type="submit"]').click();
  await page
    .locator("dialog.ops-dialog[aria-label]")
    .waitFor({ state: "detached" });
  assert.ok(
    requests.some(
      (r) => r.path.endsWith("/resolve") && r.body.outcome === "not-applied",
    ),
  );
  await goto("/workers");
  await waitText("#workerRoster", "stale-worker");
  assert.doesNotMatch(
    await page.locator("#workerRoster").innerText(),
    /Receipt outbox|Receipt filesystem unavailable|Last success|0 pending/,
  );
  await page.locator("#workerRoster .worker-capability-chip").first().click();
  await waitText("#workerCapabilityContent", "Executable unavailable");
  assert.match(page.url(), /\/worker-capabilities\//);
  assert.equal(await page.locator("dialog[open]").count(), 0);
  await page.reload();
  await waitText("#workerCapabilityContent", "Executable unavailable");
  await page.locator('#workerCapabilityView a[href="/workers"]').click();
  await goto("/automation");
  await page.locator("#createAutomation").click();
  const workflowPicker = page.getByLabel("Pinned workflow version");
  assert.equal(await workflowPicker.inputValue(), digest);
  const scheduleOptions = await workflowPicker
    .locator("option")
    .allTextContents();
  await page.locator('dialog [name="id"]').fill("daily");
  await page.locator('dialog [name="kind"]').selectOption("interval");
  await page.locator('dialog [name="interval"]').fill("2");
  await page.locator('dialog [name="unit"]').selectOption("hours");
  await page.locator('dialog button[type="submit"]').click();
  await waitText("#automationList", "daily");
  assert.equal(
    requests.find((r) => r.path === "/v1/schedules" && r.method === "POST").body
      .intervalSeconds,
    7200,
  );
  await page
    .locator('#automationList [data-ops-action="schedule-pause"]')
    .click();
  await page.locator("dialog button[type=submit]").click();
  await waitText("#automationList", "paused");
  await page
    .locator('#automationList [data-ops-action="automation-history"]')
    .click();
  await waitText("#automationHistory", "started");
  await page.clock.setFixedTime(new Date("2026-10-25T01:14:00Z"));
  await page.locator("#createAutomation").click();
  const dstForm = page.getByRole("dialog", { name: "Create schedule" });
  await dstForm.getByLabel("Name").fill("clock-change");
  const startAt = dstForm.locator('[name="startAt"]');
  assert.equal(await startAt.inputValue(), "2026-10-25T01:15");
  await startAt.fill("2026-03-29T01:30");
  const create = dstForm.getByRole("button", { name: "Create", exact: true });
  await create.click();
  await dstForm.getByText("Choose a valid start time in your local timezone.").waitFor();
  await startAt.fill("2026-10-25T01:15");
  const exactInput = '{"value":9007199254740993,"ratio":0.1234567890123456789}';
  await dstForm.locator('[name="input"]').fill(exactInput);
  await create.click();
  await waitText("#automationList", "clock-change");
  const dstRequest = requests.find(
    (r) => r.method === "POST" && r.path === "/v1/schedules" && r.body.id === "clock-change",
  );
  assert.equal(dstRequest.body.startAt, "2026-10-25T01:15:00.000Z");
  assert.ok(dstRequest.raw.includes(`"input":${exactInput}`));
  await page.clock.setFixedTime(new Date());

  for (const [id, mode, expression, summary] of [
    [
      "weekly-days",
      "weekly",
      "15 9 * * 2,4",
      "Every Tuesday and Thursday at 09:15 (Europe/Dublin)",
    ],
    [
      "first-friday",
      "monthly-weekday",
      "15 9 * * 5#1",
      "First Friday of each month at 09:15 (Europe/Dublin)",
    ],
    [
      "last-friday",
      "monthly-weekday",
      "15 9 * * 5L",
      "Last Friday of each month at 09:15 (Europe/Dublin)",
    ],
    [
      "first-and-last-friday",
      "monthly-weekday",
      "15 9 * * 5#1,5L",
      "First and last Friday of each month at 09:15 (Europe/Dublin)",
    ],
    [
      "every-third-day",
      "monthly-step",
      "15 9 3/3 * *",
      "Every 3 days from day 3 of each month at 09:15 (Europe/Dublin)",
    ],
    [
      "month-date",
      "monthly-date",
      "15 9 31 * *",
      "Day 31 of each month at 09:15 (Europe/Dublin)",
    ],
    [
      "last-calendar-day",
      "monthly-end",
      "15 9 L * *",
      "Last day of each month at 09:15 (Europe/Dublin)",
    ],
  ]) {
    await page.locator("#createAutomation").click();
    const form = page.getByRole("dialog", { name: "Create schedule" });
    await form.getByLabel("Name").fill(id);
    await form.locator('select[name="kind"]').selectOption(mode);
    await form.getByLabel("Time of day").fill("09:15");
    await form.getByLabel("Timezone").fill("Europe/Dublin");
    if (mode === "weekly") {
      await form.getByRole("button", { name: "Create", exact: true }).click();
      await form.getByText("Choose at least one weekday.").waitFor();
      await form.getByRole("checkbox", { name: "Tuesday" }).check();
      await form.getByRole("checkbox", { name: "Thursday" }).check();
    } else if (mode === "monthly-weekday") {
      if (id !== "last-friday") {
        await form.getByRole("checkbox", { name: "First", exact: true }).check();
      }
      if (id !== "first-friday") {
        await form.getByRole("checkbox", { name: "Last", exact: true }).check();
      }
      await form
        .locator('select[name="monthWeekday"]')
        .selectOption({ label: "Friday" });
    } else if (mode === "monthly-date") {
      await form.getByLabel("Day of the month", { exact: true }).fill("31");
    } else if (mode === "monthly-step") {
      await form.getByLabel("Repeat every (days)").fill("3");
      await form.getByLabel("First day of the month to run").fill("3");
    }
    await form.getByRole("button", { name: "Create", exact: true }).click();
    await waitText("#automationList", summary);
    const { body } = requests.find(
      (r) =>
        r.method === "POST" && r.path === "/v1/schedules" && r.body.id === id,
    );
    assert.equal(body.kind, "cron");
    assert.equal(body.cron, expression);
    assert.equal(body.timezone, "Europe/Dublin");
  }
  await page.getByRole("button", { name: "Webhooks", exact: true }).click();
  await page.locator("#createAutomation").click();
  assert.equal(await workflowPicker.inputValue(), digest);
  assert.deepEqual(
    await workflowPicker.locator("option").allTextContents(),
    scheduleOptions,
  );
  await workflowPicker.selectOption(previousWorkflowDigest);
  await page.locator('dialog [name="id"]').fill("inbound");
  await page.locator('dialog [name="secret"]').fill("test-secret-only-123");
  await page.locator('dialog button[type="submit"]').click();
  await waitText("#automationList", "inbound");
  assert.equal(
    requests.find((r) => r.path === "/v1/triggers" && r.method === "POST").body
      .workflowDigest,
    previousWorkflowDigest,
  );
  assert.doesNotMatch(
    await page.locator("#automationList").innerText(),
    /test-secret-only/,
  );
  await page
    .getByRole("button", { name: "Subscriptions", exact: true })
    .click();
  await page.locator("#createAutomation").click();
  await page.locator('dialog [name="id"]').fill("outbound");
  await page
    .locator('dialog [name="target"]')
    .fill("https://example.invalid/events");
  await page.locator('dialog [name="secret"]').fill("test-secret-only-123");
  await page.locator('dialog button[type="submit"]').click();
  await waitText("#automationList", "outbound");
  const automationLayout = () =>
    page.evaluate(() =>
      ["#automationTitle", "#automationList"].map((selector) => {
        const { x, y } = document
          .querySelector(selector)!
          .getBoundingClientRect();
        return { x, y };
      }),
    );
  const subscriptionLayout = await automationLayout();
  await page.getByRole("button", { name: "Dead letters", exact: true }).click();
  assert.equal(await page.locator("#createAutomation").isVisible(), false);
  assert.deepEqual(await automationLayout(), subscriptionLayout);
  await page.getByRole("button", { name: "Review redelivery" }).click();
  await page.locator('dialog input[type="checkbox"]').check();
  await page.locator('dialog button[type="submit"]').click();
  await waitText("#automationList", "No dead letters");
  await goto("/runs/run-a");
  await page.locator("#forkRunBtn").click();
  await page.locator('dialog button[type="submit"]').click();
  await waitText("#wbTitle", "Operational fixture");
  assert.equal(
    requests.find((r) => r.path.endsWith("/fork")).body.start,
    false,
  );
  await page.getByRole("tab", { name: "Operations & usage" }).click();
  await waitText("#runAttemptsPanel", "generic/echo");
  await page.locator("#runAttemptsPanel [data-attempt-details]").click();
  await waitText("#outputModalBody", "executionDurationMs");
  await page.locator("#closeOutputModal").click();
  await page.getByRole("tab", { name: "Artifacts", exact: true }).focus();
  await page.keyboard.press("ArrowRight");
  assert.equal(
    await page
      .getByRole("tab", { name: "Operations & usage" })
      .getAttribute("aria-selected"),
    "true",
  );
  await page.getByRole("tab", { name: "Artifacts", exact: true }).click();
  await waitText("#runRevisionsPanel", "report");
  await page
    .locator('#runRevisionsPanel [data-ops-action="check-artifact"]')
    .click();
  await waitText("#runRevisionsPanel", "Available");
  await page
    .locator('#runRevisionsPanel [data-ops-action="view-revision"]')
    .click();
  await waitText("#outputModalBody", "Snapshot content");
  await page.locator("#closeOutputModal").click();
  await goto("/retention");
  await page.getByRole("button", { name: "Pin data", exact: true }).click();
  await page.locator('dialog [name="id"]').fill("run-a");
  await page.locator('dialog button[type="submit"]').click();
  await waitText("#retentionPins", "run-a");
  await page.getByRole("button", { name: "Review unpin" }).click();
  await page.locator('dialog button[type="submit"]').click();
  await waitText("#retentionPins", "No explicit pins");
  await page
    .getByRole("button", { name: "Set run retention deadline", exact: true })
    .click();
  await page.locator('dialog [name="id"]').fill("run-a");
  await page.locator('dialog [name="until"]').fill("2030-01-02T12:00");
  await page.locator('dialog button[type="submit"]').click();
  await page
    .locator("dialog.ops-dialog[aria-label]")
    .waitFor({ state: "detached" });
  assert.ok(
    requests.some((r) => r.path === "/v1/retention" && r.body?.retainedUntil),
  );
  await page.setViewportSize({ width: 390, height: 844 });
  await goto("/operations");
  await waitText("#operationsView", "Operations");
  assert.ok(await page.locator("#operationsView").isVisible());
  await page.locator("#menuToggle").click();
  assert.equal(
    await page.locator("#menuToggle").getAttribute("aria-expanded"),
    "true",
  );
  assert.ok(
    await page.getByRole("navigation", { name: "Main navigation" }).isVisible(),
  );
  await page.keyboard.press("Escape");
  assert.equal(
    await page.locator("#menuToggle").getAttribute("aria-expanded"),
    "false",
  );
  assert.ok(
    await page.evaluate(
      () => document.documentElement.scrollWidth <= window.innerWidth + 1,
    ),
  );
  await page.screenshot({
    path: `${process.env.MUXLIO_BROWSER_ARTIFACT_DIR || "/private/tmp/muxlio-ui-browser-check"}/operations-mobile.png`,
    fullPage: true,
  });
  assert.equal(
    requests.filter((r) => r.method === "POST" && r.path.endsWith("/start"))
      .length,
    0,
    "reviewing operations and importing evidence never starts work",
  );
  // Exercise every routed view at desktop and phone widths using only fixtures.
  for (const width of [1440, 390]) {
    await page.setViewportSize({ width, height: 1000 });
    for (const path of [
      "/",
      "/runs",
      "/live",
      "/operations",
      "/automation",
      "/retention",
      "/workers",
      "/workflows",
      "/artifacts",
      "/analytics",
      "/runs/run-a",
      "/transcripts/run-a/node-a",
    ]) {
      await goto(path);
      assert.equal(
        await page.locator("main h1:visible").count(),
        1,
        `${path}: one visible page heading`,
      );
      assert.ok(
        await page.evaluate(
          () => document.documentElement.scrollWidth <= innerWidth + 1,
        ),
        `${path}: no horizontal page overflow at ${width}px`,
      );
      assert.equal(
        await page.locator("main [role=alert]:visible").count(),
        0,
        `${path}: no error state`,
      );
      if (path === "/analytics") {
        const more = page.getByRole("button", { name: "More filters" });
        await more.click();
        assert.equal(await more.getAttribute("aria-expanded"), "true");
        await page.getByRole("checkbox", { name: "failed" }).check();
        await page.getByRole("checkbox", { name: "waiting" }).check();
        await page
          .getByRole("combobox", { name: "Time range preset" })
          .selectOption("custom");
        await page.getByLabel("From", { exact: true }).fill("2026-01-01T10:00");
        await page.getByLabel("To", { exact: true }).fill("2026-01-02T10:00");
        await page.getByRole("textbox", { name: "Workflow" }).fill("fixture");
        assert.ok(
          await page
            .locator("#analyticsFiltersForm")
            .evaluate((form) => form.scrollWidth <= form.clientWidth + 1),
        );
        await page.getByRole("button", { name: "Apply filters" }).click();
        await page.waitForURL(/\/analytics\?.*state=waiting%2Cfailed/);
        await page.getByRole("button", { name: "More filters (1)" }).click();
        assert.equal(
          await page.getByRole("checkbox", { name: "failed" }).isChecked(),
          true,
        );
        await page.getByRole("button", { name: "Reset", exact: true }).click();
        await page.waitForURL(/\/analytics$/);
      }
    }
  }
  assert.deepEqual(errors, []);
  console.log(
    "Operational browser flows passed: reconciliation, worker health, automation, fork, revisions, and retention.",
  );
} finally {
  await browser.close();
  ui.closeAllConnections();
  coordinator.closeAllConnections();
  await Promise.all([
    new Promise((r) => ui.close(r)),
    new Promise((r) => coordinator.close(r)),
  ]);
}
