/**
 * Browser integration tests for the complete schedule management lifecycle.
 *
 * Covers: creation with preview, inspection & editing (exact JSON numeric
 * literals, arbitrary cron expressions, pinned workflow digest, workspace,
 * environment profile), revision conflict preservation + reload, dedicated
 * pause/resume with expectedRevision and missedFirePolicy, run-now outcomes
 * (started and skipped), deployment-managed ownership (managedBy), and archive.
 */
import assert from "node:assert/strict";
import { once } from "node:events";
import { createServer } from "node:http";
import { test } from "node:test";
import { createUIServer } from "../../src/server.ts";
import { port } from "../helpers.ts";

test("complete schedule management lifecycle in the browser", async (t) => {
  const { chromium } = await import(
    process.env.MUXLIO_BROWSER_MODULE || "playwright"
  );
  const browser = await chromium.launch({
    channel: process.env.MUXLIO_BROWSER_CHANNEL || undefined,
  });
  t.after(() => browser.close());

  const fixtureToken = "schedule-lifecycle-fixture";
  process.env.MUXLIO_TOKEN = fixtureToken;

  const activeDigest = "sha256:" + "a".repeat(64);
  const retiredDigest = "sha256:" + "b".repeat(64);
  const versions = [
    {
      digest: activeDigest,
      name: "Scheduled flow",
      irVersion: "1.0",
      createdAt: "2026-01-01T00:00:00Z",
      workflows: [{ workflowId: "scheduled-flow", current: true }],
      retired: false,
    },
    {
      digest: retiredDigest,
      name: "Legacy flow",
      irVersion: "1.0",
      createdAt: "2025-12-01T00:00:00Z",
      workflows: [{ workflowId: "legacy-flow", current: false }],
      retired: true,
    },
  ];

  // Store raw JSON strings for schedules so large numeric literals survive round-trips.
  const scheduleRecords = new Map<string, string>();
  const recordedCalls: { method: string; path: string; body: string }[] = [];
  let forceNextPatchConflict = false;
  let nextRunNowOutcome: "started" | "skipped" = "started";

  scheduleRecords.set(
    "managed-sched",
    JSON.stringify({
      id: "managed-sched",
      revision: 3,
      managedBy: "prod-deployment",
      workflowId: "legacy-flow",
      workflowDigest: retiredDigest,
      effectivePlanDigest: retiredDigest,
      workspaceId: "prod",
      environmentProfile: "strict-sandbox",
      input: { threshold: 10 },
      kind: "cron",
      startAt: "2026-12-01T00:00:00Z",
      cron: "23 */6 * * 1-5",
      timezone: "America/New_York",
      overlap: "skip",
      maxCatchUp: 2,
      paused: false,
      archived: false,
      nextFire: "2026-12-01T06:23:00Z",
    }),
  );

  const coordinator = createServer(async (req, res) => {
    let raw = "";
    for await (const chunk of req) raw += chunk;
    const url = new URL(req.url!, "http://localhost");
    const path = url.pathname;
    const send = (data: unknown, status = 200) => {
      res.writeHead(status, { "content-type": "application/json" });
      res.end(JSON.stringify(data));
    };
    const sendRaw = (jsonText: string, status = 200) => {
      res.writeHead(status, { "content-type": "application/json" });
      res.end(jsonText);
    };
    if (req.headers.authorization !== `Bearer ${fixtureToken}`) {
      return send({}, 401);
    }

    if (path === "/v1/workflow-versions") return send({ workflowVersions: versions });
    if (path === "/v1/workspaces") {
      return send({
        workspaces: [
          { workspaceId: "default", status: "configured" },
          { workspaceId: "prod", status: "configured" },
        ],
        hasMore: false,
      });
    }
    if (path === "/v1/environment-profiles") {
      return send({
        profiles: [
          { name: "standard", runtime: "local" },
          { name: "strict-sandbox", runtime: "container" },
        ],
      });
    }

    if (path === "/v1/schedules" && req.method === "GET") {
      const list = [...scheduleRecords.values()].map((s) => JSON.parse(s));
      return send({ schedules: list });
    }
    if (path === "/v1/schedules/preview" && req.method === "POST") {
      recordedCalls.push({ method: req.method, path, body: raw });
      return send({
        valid: true,
        nextOccurrences: [
          "2026-12-01T04:17:00Z",
          "2026-12-01T08:17:00Z",
        ],
      });
    }
    if (path === "/v1/schedules" && req.method === "POST") {
      recordedCalls.push({ method: req.method, path, body: raw });
      const parsed = JSON.parse(raw);
      const createdRaw = raw.replace(
        /^\{"input":/,
        `{"revision":1,"paused":false,"archived":false,"nextFire":"2026-12-01T04:17:00Z","input":`,
      );
      scheduleRecords.set(parsed.id, createdRaw);
      return sendRaw(createdRaw, 201);
    }

    const match = path.match(/^\/v1\/schedules\/([^/]+)(?:\/([^/]+))?$/);
    if (match) {
      const id = decodeURIComponent(match[1]);
      const action = match[2];
      const existingRaw = scheduleRecords.get(id);
      if (!existingRaw) return send({ message: "schedule not found", code: "not_found" }, 404);
      const existing = JSON.parse(existingRaw);

      if (!action && req.method === "GET") {
        return sendRaw(existingRaw, 200);
      }
      if (!action && req.method === "PATCH") {
        recordedCalls.push({ method: req.method, path, body: raw });
        if (forceNextPatchConflict) {
          forceNextPatchConflict = false;
          existing.revision += 1;
          scheduleRecords.set(id, JSON.stringify(existing));
          return send(
            {
              code: "automation_revision_conflict",
              message: "schedule revision conflict",
            },
            409,
          );
        }
        const patch = JSON.parse(raw);
        assert.equal(patch.expectedRevision, existing.revision);
        // Preserve raw input substring from patch if present.
        const inputMatch = raw.match(/"input":(\{[^}]*\}|\[[^\]]*\]|[^,}]+)/);
        const merged = {
          ...existing,
          ...patch,
          revision: existing.revision + 1,
        };
        delete merged.expectedRevision;
        delete merged.missedFirePolicy;
        let mergedRaw = JSON.stringify(merged);
        if (inputMatch) {
          mergedRaw = mergedRaw.replace(
            /"input":(\{[^}]*\}|\[[^\]]*\]|[^,}]+)/,
            `"input":${inputMatch[1]}`,
          );
        }
        scheduleRecords.set(id, mergedRaw);
        return sendRaw(mergedRaw, 200);
      }
      if (action === "test" && req.method === "POST") {
        recordedCalls.push({ method: req.method, path, body: raw });
        return send({
          valid: true,
          revision: existing.revision,
          nextOccurrences: ["2026-12-02T04:17:00Z"],
        });
      }
      if (action === "pause" && req.method === "POST") {
        recordedCalls.push({ method: req.method, path, body: raw });
        existing.paused = true;
        existing.revision += 1;
        scheduleRecords.set(id, JSON.stringify(existing));
        return send(existing, 200);
      }
      if (action === "resume" && req.method === "POST") {
        recordedCalls.push({ method: req.method, path, body: raw });
        existing.paused = false;
        existing.revision += 1;
        scheduleRecords.set(id, JSON.stringify(existing));
        return send(existing, 200);
      }
      if (action === "run-now" && req.method === "POST") {
        recordedCalls.push({ method: req.method, path, body: raw });
        if (nextRunNowOutcome === "skipped") {
          // NOTE: The real coordinator returns HTTP 409 (MUXLIO_RUN_CONTROL_REJECTED) for
          // overlapping conflicts rather than a soft-skipped Fire with 201. This fixture
          // models a potential future server shape where run-now returns state:"skipped"
          // instead of an error. The UI handles both paths: a 409 is caught and shown as
          // an error message, while a soft-skipped 201 displays the outcome inline.
          return send(
            {
              scheduleId: id,
              revision: existing.revision,
              triggerKind: "manual",
              dueAt: "2026-12-01T01:00:00Z",
              state: "skipped",
              reason: "active overlapping run",
            },
            201,
          );
        }
        return send(
          {
            scheduleId: id,
            revision: existing.revision,
            triggerKind: "manual",
            dueAt: "2026-12-01T01:00:00Z",
            state: "started",
            runId: "run-manual-1",
          },
          201,
        );
      }
      if (action === "archive" && req.method === "POST") {
        recordedCalls.push({ method: req.method, path, body: raw });
        existing.archived = true;
        existing.paused = true;
        existing.nextFire = null;
        existing.revision += 1;
        scheduleRecords.set(id, JSON.stringify(existing));
        return send(existing, 200);
      }
    }

    if (path === "/v1/automation/history") return send({ records: [], hasMore: false });
    return send({}, 200);
  });

  coordinator.listen(0, "127.0.0.1");
  await once(coordinator, "listening");
  t.after(() => coordinator.close());

  const uiServer = createUIServer({
    coordinatorURL: new URL(`http://127.0.0.1:${port(coordinator)}`),
  });
  uiServer.listen(0, "127.0.0.1");
  await once(uiServer, "listening");
  t.after(() => uiServer.close());

  const page = await browser.newPage();
  const baseUrl = `http://127.0.0.1:${port(uiServer)}`;

  // 1. Navigate to /automation and create a schedule with large integer JSON + custom cron + preview.
  await page.goto(`${baseUrl}/#/automation`);
  await page.waitForSelector("#createAutomation");
  await page.click("#createAutomation");

  const dialog = page.locator("dialog[open]");
  await dialog.waitFor();
  await dialog.locator('input[name="id"]').fill("cron-job");
  await dialog.locator('textarea[name="input"]').fill('{"bigId": 9007199254740993}');
  await dialog.locator('select[name="kind"]').selectOption("cron");
  await dialog.locator('input[name="cron"]').fill("17 */4 * * 1-5");
  await dialog.locator('input[name="timezone"]').fill("UTC");
  await dialog.locator('select[name="workspaceId"]').selectOption("prod");
  await dialog.locator('select[name="environmentProfile"]').selectOption("strict-sandbox");

  // Preview unsaved definition via backend endpoint.
  await dialog.locator("[data-schedule-preview-btn]").click();
  await dialog.locator("[data-schedule-preview] ul li").first().waitFor();
  const previewText = await dialog.locator("[data-schedule-preview]").innerText();
  assert.match(previewText, /Next 2 occurrences:/);

  // Submit creation.
  await dialog.locator('button[type="submit"]').click();
  await dialog.waitFor({ state: "detached" });

  const createCall = recordedCalls.find((c) => c.method === "POST" && c.path === "/v1/schedules");
  assert.ok(createCall, "Expected POST /v1/schedules");
  assert.ok(createCall.body.includes("9007199254740993"), "Large integer must be preserved on create");

  // 2. Inspect & edit the created schedule; test revision conflict preservation + reload.
  await page.locator('[data-ops-action="edit-schedule"][data-id="cron-job"]').click();
  await dialog.waitFor();
  const summaryText = await dialog.locator("details.execution-contract").innerText();
  assert.match(summaryText, /cron-job/);
  assert.match(summaryText, /strict-sandbox/);
  assert.match(summaryText, /Unmanaged/);

  const loadedInput = await dialog.locator('textarea[name="input"]').inputValue();
  assert.ok(loadedInput.includes("9007199254740993"), "Large integer must be preserved on inspect/edit");
  assert.equal(await dialog.locator('select[name="kind"]').inputValue(), "cron");
  assert.equal(await dialog.locator('input[name="cron"]').inputValue(), "17 */4 * * 1-5");

  // Edit cron and trigger 409 conflict.
  await dialog.locator('input[name="cron"]').fill("45 */2 * * *");
  forceNextPatchConflict = true;
  await dialog.locator('button[type="submit"]').click();

  try {
    await dialog.locator("[data-schedule-reload-btn]").waitFor({ state: "visible", timeout: 5000 });
  } catch (err) {
    const st = await dialog.locator('[role="status"]').last().innerText().catch((e) => String(e));
    const hiddenAttr = await dialog.locator("[data-schedule-reload-btn]").getAttribute("hidden").catch((e) => String(e));
    throw new Error(`Reload btn not visible; status=${JSON.stringify(st)}; hiddenAttr=${JSON.stringify(hiddenAttr)}; orig=${err}`);
  }
  const conflictStatus = await dialog.locator('[role="status"]').innerText();
  assert.match(conflictStatus, /Revision conflict/);
  // User edits must still be intact!
  assert.equal(await dialog.locator('input[name="cron"]').inputValue(), "45 */2 * * *");

  // Reload latest revision and save again.
  await dialog.locator("[data-schedule-reload-btn]").click();
  await dialog.locator("[data-schedule-reload-btn]").waitFor({ state: "hidden" });
  assert.equal(await dialog.locator('input[name="cron"]').inputValue(), "45 */2 * * *");
  await dialog.locator('button[type="submit"]').click();
  await dialog.waitFor({ state: "detached" });

  // 3. Preview persisted schedule occurrences via /test.
  await page.locator('[data-ops-action="preview-schedule"][data-id="cron-job"]').click();
  await dialog.waitFor();
  assert.match(await dialog.innerText(), /Next 1 occurrence:/);
  await dialog.locator('button[type="submit"]').click();
  await dialog.waitFor({ state: "detached" });

  // 4. Pause & Resume using dedicated endpoints with expectedRevision + missedFirePolicy.
  await page.locator('[data-ops-action="schedule-pause"][data-id="cron-job"]').click();
  await dialog.waitFor();
  await dialog.locator('button[type="submit"]').click();
  await dialog.waitFor({ state: "detached" });
  assert.ok(recordedCalls.some((c) => c.path === "/v1/schedules/cron-job/pause"));

  await page.locator('[data-ops-action="schedule-resume"][data-id="cron-job"]').click();
  await dialog.waitFor();
  await dialog.locator('select[name="missedFirePolicy"]').selectOption("skip");
  await dialog.locator('button[type="submit"]').click();
  await dialog.waitFor({ state: "detached" });
  const resumeCall = recordedCalls.find((c) => c.path === "/v1/schedules/cron-job/resume");
  assert.ok(resumeCall && JSON.parse(resumeCall.body).missedFirePolicy === "skip");

  // 5. Run-now: test both started and skipped outcomes.
  nextRunNowOutcome = "started";
  await page.locator('[data-ops-action="run-schedule-now"][data-id="cron-job"]').click();
  await dialog.waitFor();
  await dialog.locator('button[type="submit"]').click();
  await dialog.waitFor({ state: "detached" });
  assert.match(await page.locator("#message").innerText(), /started/);
  assert.match(await page.locator("#message").innerText(), /run-manual-1/);

  nextRunNowOutcome = "skipped";
  await page.locator('[data-ops-action="run-schedule-now"][data-id="cron-job"]').click();
  await dialog.waitFor();
  await dialog.locator('button[type="submit"]').click();
  await dialog.waitFor({ state: "detached" });
  assert.match(await page.locator("#message").innerText(), /skipped/);
  assert.match(await page.locator("#message").innerText(), /active overlapping run/);

  // 6. Deployment-managed schedule: locked by default, retired workflow digest stays pinned, managedBy preserved on override.
  await page.locator('[data-ops-action="edit-schedule"][data-id="managed-sched"]').click();
  await dialog.waitFor();
  assert.match(await dialog.innerText(), /Managed by deployment "prod-deployment"/);
  assert.equal(await dialog.locator('select[name="workflowDigest"]').inputValue(), retiredDigest);
  assert.equal(await dialog.locator('input[name="cron"]').isDisabled(), true);
  assert.equal(await dialog.locator('button[type="submit"]').isDisabled(), true);

  await dialog.locator('input[name="overrideManaged"]').check();
  assert.equal(await dialog.locator('button[type="submit"]').isDisabled(), false);
  await dialog.locator('button[type="submit"]').click();
  await dialog.waitFor({ state: "detached" });
  const managedPatch = recordedCalls.find((c) => c.method === "PATCH" && c.path === "/v1/schedules/managed-sched");
  assert.ok(managedPatch);
  assert.equal(JSON.parse(managedPatch.body).managedBy, "prod-deployment");
  assert.equal(JSON.parse(managedPatch.body).workflowDigest, retiredDigest);

  // 7. Archive schedule and verify it remains inspectable read-only.
  await page.locator('[data-ops-action="archive-schedule"][data-id="cron-job"]').click();
  await dialog.waitFor();
  await dialog.locator('input[name="confirmArchive"]').check();
  await dialog.locator('button[type="submit"]').click();
  await dialog.waitFor({ state: "detached" });
  assert.ok(recordedCalls.some((c) => c.path === "/v1/schedules/cron-job/archive"));

  await page.locator('[data-ops-action="edit-schedule"][data-id="cron-job"]').click();
  await dialog.waitFor();
  assert.match(await dialog.innerText(), /archived/i);
  assert.equal(await dialog.locator('button[type="submit"]').isDisabled(), true);
});
