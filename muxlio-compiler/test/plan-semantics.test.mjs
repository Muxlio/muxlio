import test from 'node:test';
import assert from 'node:assert/strict';
import { defineAsyncWorkflow } from '../dist/async.js';

test('async numeric property access preserves the key for runtime object or array access', async () => {
  const { plan } = await defineAsyncWorkflow({
    name: 'numeric-key',
    run: async (ctx, input) => {
      return ctx.execute('read', { executor: 'test', inputs: { value: input.values['0'] } });
    },
  });
  const value = plan.subgraphs.root.nodes[0].inputs.value.expr;
  assert.equal(value.op, 'index');
  assert.equal(value.index, 0);
  assert.equal(value.expr.name, 'values');
});

test('async input fields can use names that resemble trace metadata', async () => {
  const { plan } = await defineAsyncWorkflow({
    name: 'metadata-fields',
    run: async (_ctx, input) => ({
      a: input.__expr,
      b: input.__isTraced,
      c: input.__binding,
    }),
  });
  assert.deepEqual(plan.subgraphs.root.output, {
    a: { expr: { op: 'field', expr: { op: 'input' }, name: '__expr' } },
    b: { expr: { op: 'field', expr: { op: 'input' }, name: '__isTraced' } },
    c: { expr: { op: 'field', expr: { op: 'input' }, name: '__binding' } },
  });
});

test('async output preserves literal objects shaped like execute results', async () => {
  const literal = { __nodeId: 'demo', outputs: { x: 1 }, other: 2 };
  const { plan: rootPlan } = await defineAsyncWorkflow({
    name: 'literal-root',
    run: async () => literal,
  });
  assert.deepEqual(rootPlan.subgraphs.root.output, {
    __nodeId: { expr: { op: 'literal', value: 'demo' } },
    outputs: { expr: { op: 'literal', value: { x: 1 } } },
    other: { expr: { op: 'literal', value: 2 } },
  });

  const { plan: arrayPlan } = await defineAsyncWorkflow({
    name: 'literal-array',
    run: async () => [literal],
  });
  assert.deepEqual(arrayPlan.subgraphs.root.output, {
    result: { expr: { op: 'literal', value: [literal] } },
  });
});

test('async awaited execute results still lower to port references', async () => {
  const params = { __isTraced: true, __binding: { value: 1 }, __expr: 'literal' };
  const { plan } = await defineAsyncWorkflow({
    name: 'awaited-ports',
    run: async ctx => {
      const source = await ctx.execute('source', {
        executor: 'test',
        outputs: { x: { mime: 'application/json' } },
      });
      return await ctx.execute('target', {
        executor: 'test',
        inputs: { direct: source.outputs.x, nested: [source] },
        outputs: { y: { mime: 'application/json' } },
        params,
      });
    },
  });
  const { nodes, output } = plan.subgraphs.root;
  assert.deepEqual(nodes[1].params, params);
  assert.deepEqual(nodes[1].inputs, {
    direct: { ref: { node: 'source', port: 'x' } },
    nested: { expr: { op: 'array', elements: [
      { op: 'object', fields: { x: { op: 'ref', node: 'source', port: 'x' } } },
    ] } },
  });
  assert.deepEqual(output, { y: { ref: { node: 'target', port: 'y' } } });
});

test('async literal params reject traced values nested in objects and arrays', async () => {
  await assert.rejects(
    defineAsyncWorkflow({
      name: 'traced-params',
      run: async (ctx, input) => {
        await ctx.execute('target', {
          executor: 'test',
          params: { items: [input.__binding] },
        });
      },
    }),
    /traced values belong in inputs, not params/,
  );
});

test('async literal params reject execute results nested in objects', async () => {
  await assert.rejects(
    defineAsyncWorkflow({
      name: 'execute-result-params',
      run: async ctx => {
        const source = await ctx.execute('source', {
          executor: 'test',
          outputs: { x: { mime: 'application/json' } },
        });
        await ctx.execute('target', { executor: 'test', params: { nested: source } });
      },
    }),
    /traced values belong in inputs, not params/,
  );
});

test('async project results returned at root lower to port references', async () => {
  const { plan } = await defineAsyncWorkflow({
    name: 'project-root',
    run: async (ctx, input) => ctx.project('p', { a: input.__nodeId, b: 5 }),
  });
  assert.deepEqual(plan.subgraphs.root.output, {
    a: { ref: { node: 'p', port: 'a' } },
    b: { ref: { node: 'p', port: 'b' } },
  });
});

test('async compilation omits empty execute collections for SDK digest parity', async () => {
  const { plan } = await defineAsyncWorkflow({
    name: 'parity',
    run: async ctx => {
      await ctx.execute('s', { executor: 'a', fallbackExecutors: [] });
      return {};
    },
  });
  const node = JSON.parse(JSON.stringify(plan.subgraphs.root.nodes[0]));
  assert.deepEqual(node, { id: 's', kind: 'execute', executor: 'a' });
});

test('async compilation sorts requiredExecutors for canonical digests', async () => {
  const { plan } = await defineAsyncWorkflow({
    name: 'exec-order',
    run: async ctx => {
      await ctx.execute('first', { executor: 'zebra' });
      await ctx.execute('second', { executor: 'alpha' });
      await ctx.execute('third', { executor: 'mango' });
      return {};
    },
  });
  assert.deepEqual(plan.requiredExecutors, ['alpha', 'mango', 'zebra']);
});

test('async compilation passes the placement policy into the plan', async () => {
  const { plan } = await defineAsyncWorkflow({
    name: 'placement-wait',
    placement: { version: '1', pollSeconds: 30 },
    run: async ctx => {
      await ctx.execute('s', { executor: 'agent/x', fallbackExecutors: ['agent/y'] });
      return {};
    },
  });
  assert.deepEqual(plan.placement, { version: '1', pollSeconds: 30 });
});

test('array holes and explicit nulls compile to identical expressions', async () => {
  const name = 'sparse-expression-arrays';
  const compile = async (buildArray) => (await defineAsyncWorkflow({
    name,
    run: async (_ctx, input) => ({ v: buildArray(input) }),
  })).plan;
  const serialized = (plan) => JSON.parse(JSON.stringify(plan.subgraphs.root.output.v.expr));
  const field = (fieldName) => ({ op: 'field', expr: { op: 'input' }, name: fieldName });
  const literalNull = { op: 'literal', value: null };

  const leading = await Promise.all([
    (input) => [, input.x],
    (input) => [undefined, input.x],
    (input) => [null, input.x],
  ].map(compile));
  const leadingExprs = leading.map(serialized);
  assert.deepEqual(leadingExprs[1], leadingExprs[0]);
  assert.deepEqual(leadingExprs[2], leadingExprs[0]);
  assert.equal(leading[1].digest, leading[0].digest);
  assert.equal(leading[2].digest, leading[0].digest);
  assert.deepEqual(leadingExprs[0].elements[0], literalNull);
  assert.deepEqual(leadingExprs[0].elements[1], field('x'));

  const nested = await Promise.all([
    (input) => [[, input.x]],
    (input) => [[undefined, input.x]],
    (input) => [[null, input.x]],
  ].map(compile));
  const nestedExprs = nested.map(serialized);
  assert.deepEqual(nestedExprs[1], nestedExprs[0]);
  assert.deepEqual(nestedExprs[2], nestedExprs[0]);
  assert.equal(nested[1].digest, nested[0].digest);
  assert.equal(nested[2].digest, nested[0].digest);
  assert.deepEqual(nestedExprs[0].elements[0].elements[0], literalNull);
  assert.deepEqual(nestedExprs[0].elements[0].elements[1], field('x'));

  const trailing = await Promise.all([
    (input) => [input.x,,],
    (input) => [input.x, undefined],
    (input) => [input.x, null],
  ].map(compile));
  const trailingExprs = trailing.map(serialized);
  assert.deepEqual(trailingExprs[1], trailingExprs[0]);
  assert.deepEqual(trailingExprs[2], trailingExprs[0]);
  assert.equal(trailing[1].digest, trailing[0].digest);
  assert.equal(trailing[2].digest, trailing[0].digest);
  assert.deepEqual(trailingExprs[0].elements[0], field('x'));
  assert.deepEqual(trailingExprs[0].elements[1], literalNull);
});

test('async array expressions use indexed values even when the array has a custom iterator', async () => {
  const { plan } = await defineAsyncWorkflow({
    name: 'indexed-array-expressions',
    run: async (_ctx, input) => {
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

test('async arrays without traces retain a plain literal expression', async () => {
  const values = [
    [[, 'value',,]],
    [[undefined, 'value', undefined]],
    [[null, 'value', null]],
  ];
  const plans = await Promise.all(values.map(async (v) => (await defineAsyncWorkflow({
    name: 'literal-sparse-arrays',
    run: async () => ({ v }),
  })).plan));

  for (const plan of plans) {
    assert.deepEqual(JSON.parse(JSON.stringify(plan.subgraphs.root.output.v.expr)), {
      op: 'literal',
      value: [[null, 'value', null]],
    });
    assert.equal(plan.digest, plans[0].digest);
  }
});

test('async compilation rejects an unsupported placement policy', async () => {
  await assert.rejects(
    defineAsyncWorkflow({
      name: 'placement-bad',
      placement: { version: '9' },
      run: async ctx => {
        await ctx.execute('s', { executor: 'agent/x' });
        return {};
      },
    }),
    /unsupported placement policy version/,
  );
});
