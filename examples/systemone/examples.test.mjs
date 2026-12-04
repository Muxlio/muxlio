import test from 'node:test';
import assert from 'node:assert/strict';
import tev1Mod from './tev1-trio.workflow.ts';
import batchMod from './classify-batch.workflow.ts';
import routeMod from './semantic-route.workflow.ts';

const tev1 = tev1Mod.default ?? tev1Mod;
const batch = batchMod.default ?? batchMod;
const route = routeMod.default ?? routeMod;

test('tev1-trio compiles command, decision-systemone, and agent/codex', () => {
  const plan = tev1.plan;
  assert.equal(plan.name, 'systemone-tev1-trio');
  assert.deepEqual(plan.requiredExecutors?.sort(), ['agent/codex', 'command', 'decision-systemone'].sort());
  const assess = plan.subgraphs.root.nodes.find((n) => n.id === 'assess');
  assert.equal(assess?.workspaceMode, 'empty');
  assert.equal(assess?.retry?.maxAttempts, 2);
  assert.ok(assess?.outputs?.decision?.schema);
});

test('classify-batch uses concurrent map with decision steps', () => {
  const plan = batch.plan;
  const mapNode = plan.subgraphs.root.nodes.find((n) => n.kind === 'map');
  assert.ok(mapNode);
  assert.equal(mapNode.concurrency, 4);
  const body = plan.subgraphs[mapNode.bodyRef];
  const label = body.nodes.find((n) => n.id === 'label');
  assert.equal(label?.executor, 'decision-systemone');
});

test('semantic-route compiles branch on refusal or low noul', () => {
  const plan = route.plan;
  const branch = plan.subgraphs.root.nodes.find((n) => n.kind === 'branch');
  assert.ok(branch);
  assert.equal(branch.condition.op, 'or');
  const verify = plan.subgraphs.root.nodes.find((n) => n.id === 'verify-route');
  assert.equal(verify?.executor, 'command');
});