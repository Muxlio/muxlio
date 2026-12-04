import test from 'node:test';
import assert from 'node:assert/strict';
import { defineWorkflow, workflow, task } from '../dist/index.js';

test('defineWorkflow sorts requiredExecutors for parity with workflow()', () => {
  const plan = defineWorkflow({
    name: 'exec-order',
    build: (g) => {
      g.execute('first', { executor: 'zebra' });
      g.execute('second', { executor: 'alpha' });
      g.execute('third', { executor: 'mango' });
    },
  }).plan;
  assert.deepEqual(plan.requiredExecutors, ['alpha', 'mango', 'zebra']);
});

test('equivalent symbolic and builder workflows share digest when executor lists match', () => {
  const symbolic = workflow('digest-parity', {
    build: ({ step }) => {
      step('first', task({ executor: 'zebra' }), {});
      step('second', task({ executor: 'alpha' }), {});
    },
  }).plan;
  const builder = defineWorkflow({
    name: 'digest-parity',
    build: (g) => {
      g.execute('first', { executor: 'zebra' });
      g.execute('second', { executor: 'alpha' });
    },
  }).plan;
  assert.deepEqual(symbolic.requiredExecutors, builder.requiredExecutors);
  assert.equal(symbolic.digest, builder.digest);
});

test('defineWorkflow omits empty execute collections for workflow digest parity', () => {
  const taskDef = task({ executor: 'alpha', fallbackExecutors: [] });
  const symbolic = workflow('parity-empty-collections', {
    build: ({ step }) => {
      step('work', taskDef, {});
    },
  }).plan;
  const builder = defineWorkflow({
    name: 'parity-empty-collections',
    build: (g) => {
      g.execute('work', { executor: 'alpha', fallbackExecutors: [], inputs: {}, outputs: {} });
    },
  }).plan;
  assert.equal(symbolic.digest, builder.digest);
  assert.deepEqual(
    JSON.parse(JSON.stringify(builder.subgraphs.root.nodes[0])),
    JSON.parse(JSON.stringify(symbolic.subgraphs.root.nodes[0])),
  );
});

test('defineWorkflow matches workflow requiredExecutors ordering', () => {
  const opts = { executor: 'beta' };
  const symbolic = workflow('parity', {
    build: ({ step }) => {
      step('second', task({ executor: 'zebra' }), {});
      step('first', task(opts), {});
    },
  }).plan.requiredExecutors;
  const builder = defineWorkflow({
    name: 'parity',
    build: (g) => {
      g.execute('second', { executor: 'zebra' });
      g.execute('first', opts);
    },
  }).plan.requiredExecutors;
  assert.deepEqual(symbolic, builder);
});

test('executor exclusions compile identically through task and builder APIs', () => {
  const opts = { executor: 'agent/any', excludedExecutors: ['agent/excluded'] };
  const symbolic = workflow('executor-exclusions', {
    build: ({ step }) => {
      step('work', task(opts), {});
    },
  }).plan;
  const builder = defineWorkflow({
    name: 'executor-exclusions',
    build: (g) => {
      g.execute('work', opts);
    },
  }).plan;
  assert.deepEqual(symbolic.subgraphs.root.nodes[0].excludedExecutors, ['agent/excluded']);
  assert.deepEqual(symbolic.requiredExecutors, ['agent/any']);
  assert.equal(builder.digest, symbolic.digest);
});
