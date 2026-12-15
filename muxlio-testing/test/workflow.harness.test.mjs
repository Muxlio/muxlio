import { test } from 'node:test';
import assert from 'node:assert/strict';
import { writeFileSync, mkdtempSync } from 'node:fs';
import { join } from 'node:path';
import { tmpdir } from 'node:os';
import { computeDigest, workflow } from '@muxlio/sdk';
import { evaluateWorkflow, defineDataset, testWorkflow } from '../dist/index.js';
import { z } from 'zod';

function fakeCli(stdoutJson, exitCode) {
  const dir = mkdtempSync(join(tmpdir(), 'muxlio-cli-'));
  const cliPath = join(dir, 'muxlio');
  writeFileSync(
    cliPath,
    `#!/bin/sh\necho ${JSON.stringify(stdoutJson)}\nexit ${exitCode}\n`,
    { mode: 0o755 },
  );
  return cliPath;
}

const compiled = () => workflow('harness', { build: () => ({ answer: 0 }) });

test('nonzero CLI exit cannot report succeeded execution', async () => {
  const cliPath = fakeCli('{"runId":"run-1","state":"succeeded","output":{"answer":1}}', 1);
  await assert.rejects(
    testWorkflow(compiled(), { input: {}, cliPath }),
    (error) => typeof error === 'object' && error !== null && 'stdout' in error,
  );
});

test('nonzero CLI exit still returns structured workflow failures', async () => {
  const cliPath = fakeCli(
    JSON.stringify({ runId: 'run-2', state: 'failed', error: 'fixture failure', output: null }),
    1,
  );
  const result = await testWorkflow(compiled(), { input: {}, cliPath });
  assert.equal(result.state, 'failed');
  assert.equal(result.error, 'fixture failure');
  assert.equal(result.output, null);
});

test('preserves empty string workflow errors from structured CLI failures', async () => {
  const cliPath = fakeCli(JSON.stringify({ runId: 'run-empty', state: 'failed', error: '', output: null }), 1);
  const result = await testWorkflow(compiled(), { input: {}, cliPath });
  assert.equal(result.state, 'failed');
  assert.equal(result.error, '');
});

test('nonzero CLI exit rejects nonterminal or unknown states as harness failures', async () => {
  for (const state of ['running', 'cancelled', 'unexpected']) {
    const cliPath = fakeCli(JSON.stringify({ runId: 'run-state', state }), 1);
    await assert.rejects(testWorkflow(compiled(), { input: {}, cliPath }));
  }
});

test('malformed JSON on failed CLI exit surfaces as harness failure', async () => {
  const cliPath = fakeCli('not-json', 1);
  await assert.rejects(testWorkflow(compiled(), { input: {}, cliPath }));
});

test('preserves falsy workflow outputs from successful CLI JSON', async () => {
  const cliPath = fakeCli(
    JSON.stringify({ runId: 'run-3', state: 'succeeded', output: { answer: 0, ok: false, note: null } }),
    0,
  );
  const result = await testWorkflow(compiled(), { input: {}, cliPath });
  assert.deepEqual(result.output, { answer: 0, ok: false, note: null });
});

const missingCli = '/definitely/missing/muxlio';

function emptyPlan(extra = {}) {
  return {
    irVersion: '1.0',
    name: 'empty',
    subgraphs: { root: { nodes: [] } },
    ...extra,
  };
}

async function dryRun(plan) {
  const workflowUnderTest = { plan };
  const before = structuredClone(plan);
  const result = await testWorkflow(workflowUnderTest, {
    input: {},
    dryRun: true,
    cliPath: missingCli,
  });
  assert.deepEqual(plan, before);
  assert.equal(result.plan, plan);
  assert.equal(result.runId, 'dry-run');
  assert.deepEqual(result.events, []);
  assert.equal(result.output, null);
  return result;
}

test('dry run rejects a missing root and other missing subgraph targets', async () => {
  const missingRoot = compiled();
  missingRoot.plan.root = 'missing';
  delete missingRoot.plan.digest;
  const rootResult = await dryRun(missingRoot.plan);
  assert.equal(rootResult.state, 'failed');
  assert.equal(rootResult.validated, false);
  assert.match(rootResult.error, /MUXLIO_MISSING_ROOT_SUBGRAPH/);
  assert.doesNotMatch(rootResult.error, /MUXLIO_DIGEST_MISMATCH/);

  const cases = [
    { id: 'fanout', kind: 'map', bodyRef: 'absent' },
    { id: 'again', kind: 'loop', bodyRef: 'absent' },
    { id: 'choose', kind: 'branch', thenRef: 'absent' },
    { id: 'choose', kind: 'branch', thenRef: 'root', elseRef: 'absent' },
    { id: 'spawn', kind: 'child', childRef: 'absent' },
    { id: 'fanout', kind: 'map' },
    { id: 'choose', kind: 'branch' },
    { id: 'spawn', kind: 'child' },
  ];
  for (const node of cases) {
    const result = await dryRun(emptyPlan({
      name: 'missing-target',
      subgraphs: { root: { nodes: [node] } },
    }));
    assert.equal(result.validated, false, node.kind);
    assert.equal(result.state, 'failed');
    assert.match(result.error, /MUXLIO_BAD_SUBGRAPH_REF/);
    assert.doesNotMatch(result.error, /MUXLIO_DIGEST_MISMATCH|MUXLIO_DUPLICATE_NODE_ID|MUXLIO_BAD_NODE/);
  }
});

test('dry run rejects duplicate node ids within one subgraph', async () => {
  const result = await dryRun(emptyPlan({
    name: 'duplicates',
    subgraphs: {
      root: { nodes: [
        { id: 'step', kind: 'execute' },
        { id: 'step', kind: 'wait' },
      ] },
      other: { nodes: [{ id: 'step', kind: 'project' }] },
    },
  }));
  assert.equal(result.state, 'failed');
  assert.equal(result.validated, false);
  assert.match(result.error, /MUXLIO_DUPLICATE_NODE_ID/);
  assert.match(result.error, /subgraph 'root'/);
  assert.doesNotMatch(result.error, /subgraph 'other'|MUXLIO_DIGEST_MISMATCH|MUXLIO_BAD_NODE/);
});

test('dry run rejects malformed nodes', async () => {
  const cases = [
    null,
    [],
    { kind: 'execute' },
    { id: '', kind: 'execute' },
    { id: 'step', kind: 'nope' },
    { id: 'step' },
  ];
  for (const node of cases) {
    const result = await dryRun(emptyPlan({
      name: 'malformed',
      subgraphs: { root: { nodes: [node] } },
    }));
    assert.equal(result.validated, false);
    assert.equal(result.state, 'failed');
    assert.match(result.error, /MUXLIO_BAD_NODE|MUXLIO_BAD_NODE_KIND|MUXLIO_EMPTY_NODE_ID/);
    assert.doesNotMatch(result.error, /MUXLIO_DIGEST_MISMATCH|MUXLIO_DUPLICATE_NODE_ID|MUXLIO_MISSING_ROOT_SUBGRAPH/);
  }
});

test('dry run rejects a stale digest without treating the plan as structurally invalid', async () => {
  const plan = emptyPlan({ name: 'stale' });
  plan.digest = 'sha256:' + 'ab'.repeat(32);
  assert.notEqual(plan.digest, computeDigest(plan));
  const result = await dryRun(plan);
  assert.equal(result.state, 'failed');
  assert.equal(result.validated, false);
  assert.match(result.error, /MUXLIO_DIGEST_MISMATCH/);
  assert.doesNotMatch(result.error, /MUXLIO_BAD_NODE|MUXLIO_DUPLICATE_NODE_ID|MUXLIO_MISSING_ROOT_SUBGRAPH|MUXLIO_BAD_SUBGRAPH_REF/);
});

test('dry run accepts an empty root graph and valid plans with or without a digest', async () => {
  const omittedRoot = await dryRun(emptyPlan());
  assert.equal(omittedRoot.state, 'validated');
  assert.equal(omittedRoot.validated, true);
  assert.equal(omittedRoot.error, undefined);

  const emptyRoot = await dryRun(emptyPlan({ root: '' }));
  assert.equal(emptyRoot.validated, true);

  const compiledPlan = compiled().plan;
  const withDigest = await dryRun(compiledPlan);
  assert.equal(withDigest.validated, true);
  assert.equal(compiledPlan.digest, computeDigest(compiledPlan));

  const undigested = compiled().plan;
  delete undigested.digest;
  const withoutDigest = await dryRun(undigested);
  assert.equal(withoutDigest.validated, true);

  const linked = emptyPlan({
    name: 'linked',
    root: '',
    subgraphs: {
      root: { nodes: [
        { id: 'fanout', kind: 'map', bodyRef: 'body' },
        { id: 'again', kind: 'loop', bodyRef: 'body' },
        { id: 'choose', kind: 'branch', thenRef: 'then' },
        { id: 'otherwise', kind: 'branch', thenRef: 'then', elseRef: 'else' },
        { id: 'spawn', kind: 'child', childRef: 'kid' },
      ] },
      body: { nodes: [] },
      then: { nodes: [{ id: 'step', kind: 'execute' }] },
      else: { nodes: [{ id: 'step', kind: 'project' }] },
      kid: { nodes: [{ id: 'hold', kind: 'wait' }, { id: 'join', kind: 'join' }] },
    },
  });
  const linkedResult = await dryRun(linked);
  assert.equal(linkedResult.validated, true);

  linked.digest = computeDigest(linked);
  const linkedDigest = await dryRun(linked);
  assert.equal(linkedDigest.validated, true);
});

test('ordinary runs still execute through the CLI', async () => {
  const wf = compiled();
  const before = structuredClone(wf.plan);
  const cliPath = fakeCli(
    JSON.stringify({ runId: 'run-ordinary', state: 'succeeded', output: { answer: 0 } }),
    0,
  );
  const result = await testWorkflow(wf, { input: {}, cliPath });
  assert.equal(result.runId, 'run-ordinary');
  assert.equal(result.state, 'succeeded');
  assert.equal(result.validated, undefined);
  assert.deepEqual(result.output, { answer: 0 });
  assert.deepEqual(wf.plan, before);
});

test('evaluation harness scores numeric zero outputs from runners', async () => {
  const dataset = defineDataset({
    id: 'zero/v1',
    input: z.object({}),
    output: z.number(),
    cases: [{ id: 'a', input: {} }],
  });
  const { results } = await evaluateWorkflow({
    dataset,
    versions: [{ id: 'v1', workflow: compiled() }],
    runner: {
      id: 'fixture/zero/v1',
      async run() {
        return { state: 'succeeded', output: 0 };
      },
    },
    scorers: [{ id: 'value/v1', score: ({ output }) => output }],
  });
  assert.equal(results[0].execution.success, true);
  assert.equal(results[0].outputError, undefined);
  assert.equal(results[0].scores['value/v1'].value, 0);
});
