import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import vm from "node:vm";
import test from "node:test";

test("session observability distinguishes resume, unsupported, invalidated, uncertain and unavailable cache", () => {
  const components = readFileSync(
    new URL("./.generated/components.js", import.meta.url),
    "utf8",
  );
  const format = readFileSync(
    new URL("./.generated/format.js", import.meta.url),
    "utf8",
  );
  const json = readFileSync(
    new URL("./.generated/json.js", import.meta.url),
    "utf8",
  );
  const inspector = readFileSync(
    new URL("./.generated/inspector.js", import.meta.url),
    "utf8",
  );
  const operations = readFileSync(
    new URL("./.generated/operations.js", import.meta.url),
    "utf8",
  );

  const payload = {
    runId: "run-sess-ui",
    bindings: [],
    receipts: [],
    attributions: [
      {
        logicalKey: "lk-impl",
        affinityId: "explicit:implementer",
        policy: "reuse",
        generation: 1,
        state: "invalidated",
        reason: "session_expired",
        selectedExecutor: "agent/codex",
        ownerWorker: "w-1",
        providerSessionRef: "sessref:a1b2c3d4e5f6",
        modelsObserved: ["gpt-5.3-codex", "gpt-5.4"],
        turnCount: 2,
        replayedReceipts: 1,
        cacheCoverage: {
          compatibleTurns: 1,
          totalTurns: 2,
          unavailableTurns: 1,
          compatibleInputTokens: "1000",
          compatibleCacheReadTokens: "800",
          uncachedInputSubtotal: "100",
          hitRate: "0.8",
        },
        turns: [
          {
            turnNumber: 1,
            attemptId: "att-1",
            activationId: "act-1",
            mode: "create",
            executor: "agent/codex",
            workerId: "w-1",
            providerCompleted: true,
            outputValidated: true,
            servedModel: "gpt-5.3-codex",
            inputTokens: "1000",
            uncachedInputTokens: "100",
            cacheReadTokens: "800",
            cacheWriteTokens: "100",
            outputTokens: "200",
            queueDurationMs: 12,
            timeToFirstOutputMs: 150,
            executionDurationMs: 600,
            wallDurationMs: 612,
          },
          {
            turnNumber: 2,
            attemptId: "att-2",
            activationId: "act-1",
            mode: "resume",
            executor: "agent/codex",
            workerId: "w-1",
            providerCompleted: true,
            outputValidated: false,
            servedModel: "gpt-5.4",
            inputTokens: "500",
            uncachedInputTokens: null,
            cacheReadTokens: null,
            cacheWriteTokens: null,
            outputTokens: "90",
            queueDurationMs: 5,
            timeToFirstOutputMs: null,
            executionDurationMs: 300,
            wallDurationMs: 305,
          },
        ],
      },
      {
        logicalKey: "lk-rev",
        affinityId: "explicit:reviewer",
        policy: "reuse",
        generation: 2,
        state: "uncertain",
        reason: "worker connection dropped",
        selectedExecutor: "agent/claude",
        ownerWorker: "w-2",
        providerSessionRef: "sessref:ff0011223344",
        modelsObserved: [],
        turnCount: 1,
        replayedReceipts: 0,
        cacheCoverage: {
          compatibleTurns: 0,
          totalTurns: 1,
          unavailableTurns: 1,
          compatibleInputTokens: null,
          compatibleCacheReadTokens: null,
          uncachedInputSubtotal: null,
          hitRate: null,
        },
        turns: [
          {
            turnNumber: 1,
            attemptId: "att-rev-1",
            activationId: "act-rev",
            mode: "create",
            executor: "agent/claude",
            workerId: "w-2",
            providerCompleted: false,
            outputValidated: false,
            inputTokens: null,
            uncachedInputTokens: null,
            cacheReadTokens: null,
            cacheWriteTokens: null,
            outputTokens: null,
            queueDurationMs: null,
            timeToFirstOutputMs: null,
            executionDurationMs: null,
            wallDurationMs: null,
          },
        ],
      },
    ],
  };

  const ctx: Record<string, unknown> = {
    document: { getElementById: () => null, addEventListener() {} },
    $: () => null,
    current: "run-sess-ui",
    runAttempts: [{ id: "att-1", activationId: "act-1" }, { id: "att-2", activationId: "act-1" }],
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
          })[c] || c,
      ),
    stateClass: (s: string) => s || "",
  };
  vm.createContext(ctx);
  vm.runInContext(
    `${components}\n${format}\n${json};const MuxlioJson=globalThis.MuxlioJson;\n${inspector}\n${operations}\ninspectorRunSessions=${JSON.stringify(payload)};`,
    ctx,
  );

  const inspHtml = vm.runInContext(
    `buildInspectorSessionMarkup({ id: "act-1" })`,
    ctx,
  ) as string;
  assert.match(inspHtml, /implementer/);
  assert.match(inspHtml, /generation 1 · resume/);
  assert.match(inspHtml, /invalidated/);
  assert.match(inspHtml, /session_expired/);
  assert.match(inspHtml, /80% hit rate · 1\/2 compatible turns/);
  assert.match(inspHtml, /gpt-5\.3-codex, gpt-5\.4/);
  assert.match(inspHtml, /completed · output invalid/);

  const uncertainHtml = vm.runInContext(
    `buildInspectorSessionMarkup({ id: "act-rev" })`,
    ctx,
  ) as string;
  assert.match(uncertainHtml, /uncertain/);
  assert.doesNotMatch(uncertainHtml, /Reset session generation|data-session-reset/);
  assert.match(uncertainHtml, /Unavailable \(1 of 1 turns unverified\)/);

  const opsHtml = vm.runInContext(
    `buildOperationsSessionsMarkup(${JSON.stringify(payload)})`,
    ctx,
  ) as string;
  assert.match(opsHtml, /2 session generations/);
  assert.match(opsHtml, /Models unavailable/);
  assert.doesNotMatch(opsHtml, /secret-provider-thread/);
});
