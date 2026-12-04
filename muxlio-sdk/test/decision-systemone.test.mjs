import test from 'node:test';
import assert from 'node:assert/strict';
import { z } from 'zod';
import { defineWorkflow, workflow, task } from '../dist/index.js';

const decisionTask = task({
  executor: 'decision-systemone',
  task: 'Classify the request.',
  params: {
    provider: 'typesafe',
    questions: { gate: { type: 'noul', instructions: 'Is the input acceptable?' } },
  },
  outputs: {
    decision: z.object({
      answers: z.record(z.any()),
    }),
  },
});

test('workflow compiles decision-systemone with Zod output', () => {
  const { plan } = workflow('decision-step', {
    build: ({ step }) => {
      step('decide', decisionTask, { state: { value: 1 } });
    },
  });
  assert.deepEqual(plan.requiredExecutors, ['decision-systemone']);
  const node = plan.subgraphs.root.nodes.find((n) => n.id === 'decide');
  assert.equal(node.executor, 'decision-systemone');
  assert.ok(node.outputs.decision.schema);
});

test('PlanBuilder compiles decision-systemone with conditional branch', () => {
  const plan = defineWorkflow({
    name: 'decision-branch',
    build: (g) => {
      const decide = g.execute('decide', {
        executor: 'decision-systemone',
        task: 'Classify the request.',
        params: {
          provider: 'typesafe',
          questions: { gate: { type: 'noul', instructions: 'Is the input acceptable?' } },
        },
        inputs: { state: { value: 1 } },
        outputs: { decision: { mime: 'application/json' } },
      });
      const score = g.field(g.field(g.field(decide.output('decision'), 'answers'), 'gate'), 'noul');
      g.branch('route', {
        condition: g.gt(score, g.literal(0.5)),
        then: (b) => {
          b.execute('accept', {
            executor: 'command',
            params: { program: '/bin/true', onNonZero: 'return' },
          });
          return {};
        },
        else: (b) => {
          b.execute('reject', {
            executor: 'command',
            params: { program: '/bin/false', onNonZero: 'return' },
          });
          return {};
        },
      });
    },
  }).plan;
  assert.deepEqual(plan.requiredExecutors, ['command', 'decision-systemone']);
  const branch = plan.subgraphs.root.nodes.find((node) => node.kind === 'branch');
  assert.ok(branch);
  assert.equal(branch.condition.op, 'gt');
});