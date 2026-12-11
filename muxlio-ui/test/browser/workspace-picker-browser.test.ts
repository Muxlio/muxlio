/**
 * Browser integration tests for consistent workspace selection.
 *
 * Covers: multiple workspaces, aliases, default selection, permission
 * failures, pagination, and correct workspace submission from every
 * supported form (workflow launch, schedule creation, webhook creation).
 */
import assert from "node:assert/strict";
import { once } from "node:events";
import { createServer } from "node:http";
import { test } from "node:test";
import { createUIServer } from "../../src/server.ts";
import { port } from "../helpers.ts";

test("workspace selection is consistent across workflow launch, schedule creation, and webhook creation", async (t) => {
  const { chromium } = await import(
    process.env.MUXLIO_BROWSER_MODULE || "playwright"
  );
  const browser = await chromium.launch({
    channel: process.env.MUXLIO_BROWSER_CHANNEL || undefined,
  });
  t.after(() => browser.close());

  const fixtureToken = "workspace-picker-fixture";
  process.env.MUXLIO_TOKEN = fixtureToken;

  const digest = "sha256:" + "a".repeat(64);
  const versions = [
    {
      digest,
      name: "Picker fixture",
      irVersion: "1.0",
      createdAt: "2026-01-01T00:00:00Z",
      workflows: [{ workflowId: "picker-fixture", current: true }],
    },
  ];

  // Catalog scenarios keyed by test phase.
  type CatalogMode =
    | "multiple"       // two pages: default + staging + prod (page 2)
    | "denied"         // 403
    | "empty"          // no workspaces
    | "single"         // exactly one, not named "default"
    | "with-aliases";  // workspace with aliases and ownerWorker
  let catalog: CatalogMode = "multiple";

  const submittedBodies: string[] = [];

  const coordinator = createServer(async (req, res) => {
    let raw = "";
    for await (const chunk of req) raw += chunk;
    const url = new URL(req.url!, "http://localhost");
    const path = url.pathname;
    const send = (data: unknown, status = 200) => {
      res.writeHead(status, { "content-type": "application/json" });
      res.end(JSON.stringify(data));
    };
    if (req.headers.authorization !== `Bearer ${fixtureToken}`)
      return send({}, 401);

    if (path === "/v1/workflow-versions") return send({ workflowVersions: versions });
    if (path.startsWith("/v1/workflow-versions/"))
      return send(versions.find((v) => path.endsWith(encodeURIComponent(v.digest))) ?? {}, 200);

    if (path === "/v1/workspaces") {
      if (catalog === "denied") return send({ message: "Not authorized to list workspaces" }, 403);
      if (catalog === "empty") return send({ workspaces: [], hasMore: false });
      if (catalog === "single")
        return send({ workspaces: [{ workspaceId: "prod", status: "configured" }], hasMore: false });
      if (catalog === "with-aliases")
        return send({
          workspaces: [
            {
              workspaceId: "ws-canonical",
              status: "configured",
              aliases: ["my-alias", "secondary-alias"],
              ownerWorker: "worker-7",
            },
          ],
          hasMore: false,
        });
      // multiple — paginated
      if (url.searchParams.get("offset") === "0")
        return send({
          workspaces: [
            { workspaceId: "default", status: "configured" },
            { workspaceId: "staging", status: "owner_offline" },
          ],
          hasMore: true,
          nextOffset: 2,
        });
      return send({
        workspaces: [{ workspaceId: "prod", status: "advertised" }],
        hasMore: false,
      });
    }

    if (path === "/v1/schedules" && req.method === "POST") {
      submittedBodies.push(raw);
      return send({ id: "new-schedule" }, 201);
    }
    if (path === "/v1/schedules/sched-deleted" && req.method === "GET") {
      return send({
        id: "sched-deleted",
        revision: 2,
        workflowDigest: digest,
        workspaceId: "deleted-ws",
        input: { key: "val" },
        kind: "once",
        startAt: "2026-06-01T12:00:00Z",
        overlap: "skip",
        maxCatchUp: 1,
        paused: false,
      });
    }
    if (path === "/v1/schedules/sched-omitted" && req.method === "GET") {
      return send({
        id: "sched-omitted",
        revision: 1,
        workflowDigest: digest,
        input: {},
        kind: "once",
        startAt: "2026-06-01T12:00:00Z",
        overlap: "skip",
        maxCatchUp: 1,
        paused: false,
      });
    }
    if (path.startsWith("/v1/schedules/") && req.method === "PATCH") {
      submittedBodies.push(raw);
      return send({ id: path.split("/").pop(), revision: 3 }, 200);
    }
    if (path === "/v1/schedules")
      return send({
        schedules: [
          {
            id: "sched-deleted",
            revision: 2,
            workflowDigest: digest,
            workspaceId: "deleted-ws",
            kind: "once",
            startAt: "2026-06-01T12:00:00Z",
            overlap: "skip",
            maxCatchUp: 1,
            paused: false,
          },
          {
            id: "sched-omitted",
            revision: 1,
            workflowDigest: digest,
            kind: "once",
            startAt: "2026-06-01T12:00:00Z",
            overlap: "skip",
            maxCatchUp: 1,
            paused: false,
          },
        ],
      });
    if (path === "/v1/triggers" && req.method === "POST") {
      submittedBodies.push(raw);
      return send({ id: "new-trigger" }, 201);
    }
    if (path === "/v1/triggers") return send({ triggers: [] });
    if (path === "/v1/subscriptions") return send({ subscriptions: [] });
    if (path === "/v1/automation/history")
      return send({ records: [], hasMore: false });

    if (path === "/v1/runs" && req.method === "GET")
      return send({ runs: [], total: 0, states: {} });
    if (path === "/v1/runs/preflight" && req.method === "POST")
      return send({ feasible: true, workersChecked: 1, verified: [] });
    if (path === "/v1/runs" && req.method === "POST") {
      submittedBodies.push(raw);
      return send({ runId: "new-run" }, 201);
    }

    if (path === "/v1/runs/new-run")
      return send({
        id: "new-run",
        workflowName: "Picker fixture",
        state: "succeeded",
        planDigest: digest,
        overview: { activations: 0, attempts: 0, completed: 0, latestEventSeq: 0 },
      });
    if (path.endsWith("/events")) return send({ events: [], hasMore: false });
    if (path.endsWith("/outputs")) return send({ outputs: [], hasMore: false });
    if (path.endsWith("/attempts")) return send({ attempts: [], hasMore: false });
    if (path.endsWith("/graph")) return send({ activations: [], scopes: [] });
    if (path.endsWith("/sessions")) return send({ attributions: [] });

    return send({});
  });

  coordinator.listen(0, "127.0.0.1");
  await once(coordinator, "listening");
  t.after(() => coordinator.close());

  const ui = createUIServer({
    coordinatorURL: new URL(`http://127.0.0.1:${port(coordinator)}`),
  });
  ui.listen(0, "127.0.0.1");
  await once(ui, "listening");
  t.after(() => ui.close());

  const page = await browser.newPage();
  page.setDefaultTimeout(5000);
  const errors: string[] = [];
  page.on("pageerror", (error) => errors.push(error.message));
  const base = `http://127.0.0.1:${port(ui)}`;

  // ── Workflow launch: multiple workspaces with pagination ──────────────
  catalog = "multiple";
  await page.goto(base + "/workflows");
  const dialog = page.getByRole("dialog", { name: "Run workflow" });
  await page.getByRole("button", { name: "Run workflow" }).click();

  const catalogSelect = dialog.getByLabel("Authorized workspace");
  // Wait for pagination to complete: prod is on page 2.
  await catalogSelect.locator('option[value="prod"]').waitFor({ state: "attached" });
  // All three workspaces plus the default option.
  assert.equal(await catalogSelect.locator("option").count(), 4);
  // "default" should be pre-selected.
  assert.equal(await catalogSelect.inputValue(), "default");
  // staging shows the status.
  assert.match(
    await catalogSelect.locator('option[value="staging"]').textContent(),
    /owner offline/,
  );
  // prod is on the second page.
  assert.match(
    await catalogSelect.locator('option[value="prod"]').textContent(),
    /advertised/,
  );
  // Manual entry input is not visible when catalog is available.
  await expect_hidden(dialog.getByLabel("Workspace ID (optional)"));

  // Start a run with the selected workspace.
  await catalogSelect.selectOption("staging");
  await dialog.getByRole("button", { name: "Start run" }).waitFor({ state: "visible" });
  await dialog.locator("#runWorkflowSubmitBtn:enabled").waitFor();
  await dialog.locator("#runWorkflowSubmitBtn").click();
  await page.waitForURL("**/runs/new-run");
  const launchBody = JSON.parse(submittedBodies.at(-1)!);
  assert.equal(launchBody.workspaceId, "staging");

  // ── Workflow launch: workspace filter pre-selects matching workspace ─
  catalog = "multiple";
  await page.goto(base + "/runs?workspaceId=staging");
  await page.locator("#workspaceFilter").waitFor();
  assert.equal(await page.locator("#workspaceFilter").inputValue(), "staging");
  await page.getByRole("link", { name: "Workflows" }).click();
  await page.getByRole("button", { name: "Run workflow" }).click();
  await dialog.waitFor();
  await catalogSelect.locator('option[value="prod"]').waitFor({ state: "attached" });
  assert.equal(await catalogSelect.inputValue(), "staging");
  await page.keyboard.press("Escape");

  // ── Workflow launch: sole workspace is NOT auto-selected ─────────────
  catalog = "single";
  await page.goto(base + "/workflows");
  await page.getByRole("button", { name: "Run workflow" }).click();
  await dialog.waitFor();
  await catalogSelect.locator('option[value="prod"]').waitFor({ state: "attached" });
  // Single workspace "prod" should NOT be auto-selected; default option stays.
  assert.equal(await catalogSelect.inputValue(), "");
  await page.keyboard.press("Escape");

  // ── Workflow launch: denied catalog shows manual entry ───────────────
  catalog = "denied";
  await page.goto(base + "/workflows");
  await page.getByRole("button", { name: "Run workflow" }).click();
  await dialog.waitFor();
  const manualInput = dialog.getByLabel("Workspace ID (optional)");
  await manualInput.waitFor();
  assert.equal(await catalogSelect.isVisible(), false);
  // Error message does not leak authorization failure details to the DOM.
  assert.doesNotMatch(await dialog.innerText(), /Not authorized to list/);
  // Manual entry with explicit workspace is submitted correctly.
  await manualInput.fill("my-workspace");
  await dialog.locator("#runWorkflowSubmitBtn:enabled").waitFor();
  await dialog.locator("#runWorkflowSubmitBtn").click();
  await page.waitForURL("**/runs/new-run");
  const deniedBody = JSON.parse(submittedBodies.at(-1)!);
  assert.equal(deniedBody.workspaceId, "my-workspace");
  await page.goBack();

  // ── Workflow launch: empty catalog shows only default option + notice ─
  catalog = "empty";
  await page.goto(base + "/workflows");
  await page.getByRole("button", { name: "Run workflow" }).click();
  await dialog.waitFor();
  await catalogSelect.getByText("Use workflow or server default").waitFor({ state: "attached" });
  assert.equal(await catalogSelect.locator("option").count(), 1);
  assert.equal(await catalogSelect.inputValue(), "");
  await dialog.getByText("No workspaces are configured in the catalog").waitFor();
  await page.keyboard.press("Escape");

  // ── Workflow launch: aliases, ownerWorker, and search by alias ───────
  catalog = "with-aliases";
  await page.goto(base + "/workflows");
  await page.getByRole("button", { name: "Run workflow" }).click();
  await dialog.waitFor();
  await catalogSelect.locator('option[value="ws-canonical"]').waitFor({ state: "attached" });
  const aliasText = await catalogSelect.locator('option[value="ws-canonical"]').textContent();
  assert.match(aliasText!, /my-alias/);
  assert.match(aliasText!, /secondary-alias/);
  assert.match(aliasText!, /worker: worker-7/);
  const searchInput = dialog.getByLabel("Search workspaces by ID or alias");
  await searchInput.fill("no-such-alias");
  await dialog.getByText("No workspaces match the search.").waitFor();
  await searchInput.fill("my-alias");
  assert.equal(await catalogSelect.locator('option[value="ws-canonical"]').count(), 1);
  await page.keyboard.press("Escape");

  // ── Schedule creation: workspace included in submission ──────────────
  catalog = "multiple";
  await page.goto(base + "/automation");
  await page.locator("#createAutomation").click();
  const scheduleDialog = page.getByRole("dialog", { name: "Create schedule" });
  await scheduleDialog.waitFor();
  const scheduleWorkspace = scheduleDialog.getByLabel("Authorized workspace");
  await scheduleWorkspace.locator('option[value="prod"]').waitFor({ state: "attached" });
  assert.equal(await scheduleWorkspace.inputValue(), "default");
  await scheduleWorkspace.selectOption("staging");
  await scheduleDialog.getByLabel("Name").fill("test-schedule");
  await scheduleDialog.getByRole("button", { name: "Create", exact: true }).click();
  await scheduleDialog.waitFor({ state: "detached" });
  const scheduleBody = JSON.parse(submittedBodies.at(-1)!);
  assert.equal(scheduleBody.workspaceId, "staging");

  // ── Webhook creation: workspace included in submission ───────────────
  catalog = "multiple";
  await page.getByRole("button", { name: "Webhooks", exact: true }).click();
  await page.locator("#createAutomation").click();
  const triggerDialog = page.getByRole("dialog", { name: "Create webhook" });
  await triggerDialog.waitFor();
  const triggerWorkspace = triggerDialog.getByLabel("Authorized workspace");
  await triggerWorkspace.locator('option[value="prod"]').waitFor({ state: "attached" });
  assert.equal(await triggerWorkspace.inputValue(), "default");
  await triggerWorkspace.selectOption("prod");
  await triggerDialog.getByLabel("Name").fill("test-webhook");
  await triggerDialog.locator('[name="secret"]').fill("secret-value-at-least-16");
  await triggerDialog.getByRole("button", { name: "Create", exact: true }).click();
  await triggerDialog.waitFor({ state: "detached" });
  const triggerBody = JSON.parse(submittedBodies.at(-1)!);
  assert.equal(triggerBody.workspaceId, "prod");

  // ── Schedule creation: denied catalog falls back to manual entry ─────
  catalog = "denied";
  await page.getByRole("button", { name: "Schedules", exact: true }).click();
  await page.locator("#createAutomation").click();
  const deniedScheduleDialog = page.getByRole("dialog", { name: "Create schedule" });
  await deniedScheduleDialog.waitFor();
  const scheduleManual = deniedScheduleDialog.getByLabel("Workspace ID (optional)");
  await scheduleManual.waitFor();
  await expect_hidden(deniedScheduleDialog.getByLabel("Authorized workspace"));
  await scheduleManual.fill("manual-ws");
  await deniedScheduleDialog.getByLabel("Name").fill("manual-schedule");
  await deniedScheduleDialog.getByRole("button", { name: "Create", exact: true }).click();
  await deniedScheduleDialog.waitFor({ state: "detached" });
  const manualScheduleBody = JSON.parse(submittedBodies.at(-1)!);
  assert.equal(manualScheduleBody.workspaceId, "manual-ws");

  // ── Webhook creation: omitting workspace sends empty string ──────────
  catalog = "empty";
  await page.getByRole("button", { name: "Webhooks", exact: true }).click();
  await page.locator("#createAutomation").click();
  const emptyTriggerDialog = page.getByRole("dialog", { name: "Create webhook" });
  await emptyTriggerDialog.waitFor();
  await emptyTriggerDialog.getByLabel("Authorized workspace")
    .getByText("Use workflow or server default")
    .waitFor({ state: "attached" });
  await emptyTriggerDialog.getByLabel("Name").fill("empty-catalog-webhook");
  await emptyTriggerDialog.locator('[name="secret"]').fill("another-secret-at-least-16");
  await emptyTriggerDialog.getByRole("button", { name: "Create", exact: true }).click();
  await emptyTriggerDialog.waitFor({ state: "detached" });
  // With empty catalog and no selection, workspaceId should be omitted (not sent).
  const emptyCatalogBody = JSON.parse(submittedBodies.at(-1)!);
  assert.ok(!Object.hasOwn(emptyCatalogBody, "workspaceId") || emptyCatalogBody.workspaceId === "");

  // ── Schedule editing: preserves deleted workspace and omitted default ─
  catalog = "multiple";
  await page.getByRole("button", { name: "Schedules", exact: true }).click();
  await page.locator('[data-ops-action="edit-schedule"][data-id="sched-deleted"]').click();
  const editDeletedDialog = page.getByRole("dialog", { name: "Edit schedule · sched-deleted" });
  await editDeletedDialog.waitFor();
  const editDeletedWorkspace = editDeletedDialog.getByLabel("Authorized workspace");
  assert.equal(await editDeletedWorkspace.inputValue(), "deleted-ws");
  await editDeletedWorkspace.selectOption("staging");
  await editDeletedDialog.getByRole("button", { name: "Save", exact: true }).click();
  await editDeletedDialog.waitFor({ state: "detached" });
  const editDeletedBody = JSON.parse(submittedBodies.at(-1)!);
  assert.equal(editDeletedBody.workspaceId, "staging");

  // Schedule with omitted workspaceId preserves "" (does not override with "default").
  await page.locator('[data-ops-action="edit-schedule"][data-id="sched-omitted"]').click();
  const editOmittedDialog = page.getByRole("dialog", { name: "Edit schedule · sched-omitted" });
  await editOmittedDialog.waitFor();
  const editOmittedWorkspace = editOmittedDialog.getByLabel("Authorized workspace");
  assert.equal(await editOmittedWorkspace.inputValue(), "");
  await editOmittedDialog.getByRole("button", { name: "Save", exact: true }).click();
  await editOmittedDialog.waitFor({ state: "detached" });
  const editOmittedBody = JSON.parse(submittedBodies.at(-1)!);
  assert.equal(editOmittedBody.workspaceId, "");

  // ── Runs workspace filter: datalist populated from catalog ───────────
  catalog = "with-aliases";
  await page.goto(base + "/runs");
  await page.locator('#workspaceFilterOptions option[value="ws-canonical"]').waitFor({ state: "attached" });
  const filterOptionText = await page
    .locator('#workspaceFilterOptions option[value="ws-canonical"]')
    .textContent();
  assert.match(filterOptionText!, /my-alias/);

  assert.deepEqual(errors, []);
});

async function expect_hidden(locator: ReturnType<import("playwright").Page["getByLabel"]>) {
  const hidden = await locator.isHidden();
  assert.ok(hidden, `Expected element to be hidden`);
}
