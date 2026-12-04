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
