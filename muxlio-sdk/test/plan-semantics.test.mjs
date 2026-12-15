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

test('array holes and explicit nulls compile to identical expressions', () => {
  const name = 'sparse-expression-arrays';
  const compile = (buildArray) => workflow(name, {
    build: ({ input }) => ({ v: buildArray(input) }),
  }).plan;
  const serialized = (plan) => JSON.parse(JSON.stringify(plan.subgraphs.root.output.v.expr));
  const field = (fieldName) => ({ op: 'field', expr: { op: 'input' }, name: fieldName });
  const literalNull = { op: 'literal', value: null };

  const leading = [
    (input) => [, input.x],
    (input) => [undefined, input.x],
    (input) => [null, input.x],
  ].map(compile);
  const leadingExprs = leading.map(serialized);
  assert.deepEqual(leadingExprs[1], leadingExprs[0]);
  assert.deepEqual(leadingExprs[2], leadingExprs[0]);
  assert.equal(leading[1].digest, leading[0].digest);
  assert.equal(leading[2].digest, leading[0].digest);
  assert.deepEqual(leadingExprs[0].elements[0], literalNull);
  assert.deepEqual(leadingExprs[0].elements[1], field('x'));

  const nested = [
    (input) => [[, input.x]],
    (input) => [[undefined, input.x]],
    (input) => [[null, input.x]],
  ].map(compile);
  const nestedExprs = nested.map(serialized);
  assert.deepEqual(nestedExprs[1], nestedExprs[0]);
  assert.deepEqual(nestedExprs[2], nestedExprs[0]);
  assert.equal(nested[1].digest, nested[0].digest);
  assert.equal(nested[2].digest, nested[0].digest);
  assert.deepEqual(nestedExprs[0].elements[0].elements[0], literalNull);
  assert.deepEqual(nestedExprs[0].elements[0].elements[1], field('x'));

  const trailing = [
    (input) => [input.x,,],
    (input) => [input.x, undefined],
    (input) => [input.x, null],
  ].map(compile);
  const trailingExprs = trailing.map(serialized);
  assert.deepEqual(trailingExprs[1], trailingExprs[0]);
  assert.deepEqual(trailingExprs[2], trailingExprs[0]);
  assert.equal(trailing[1].digest, trailing[0].digest);
  assert.equal(trailing[2].digest, trailing[0].digest);
  assert.deepEqual(trailingExprs[0].elements[0], field('x'));
  assert.deepEqual(trailingExprs[0].elements[1], literalNull);
});

test('array expressions use indexed values even when the array has a custom iterator', () => {
  const { plan } = workflow('indexed-array-expressions', {
    build: ({ input }) => {
      const values = [, input.x];
      values[Symbol.iterator] = function* () { yield 'iterator value'; };
      return { v: values };
    },
  });
  assert.deepEqual(plan.subgraphs.root.output.v.expr, {
    op: 'array',
    elements: [
      { op: 'literal', value: null },
      { op: 'field', expr: { op: 'input' }, name: 'x' },
    ],
  });
});
