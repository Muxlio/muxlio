import test from 'node:test';
import assert from 'node:assert/strict';
import { workflow, task, artifact, eq, literal, field, input as inputExpr, defineWorkflow, toExpr } from '../dist/index.js';
import { z } from 'zod';

test('expression-shaped JSON stays data while SDK helper expressions remain executable', () => {
  const data = {
    operation: { op: 'input' },
    reference: { ref: { node: 'ordinary', port: 'data' } },
    expression: { expr: { op: 'literal', value: 'ordinary data' } },
    nested: [{ op: 'input' }],
  };
  const { plan } = workflow('literal-expression-shapes', {
    build: ({ step, input }) => {
      step('read', task({ executor: 'command' }), {
        data,
        condition: eq(input.enabled, literal(true)),
        numericKey: input.values['0'],
        helperField: field(inputExpr(), 'enabled'),
        explicitLiteral: literal({ op: 'input' }),
        explicitExpression: toExpr({ op: 'input' }),
        explicitSymbolic: toExpr(input.enabled),
      });
      return data;
    },
  });
  const inputs = plan.subgraphs.root.nodes[0].inputs;
  const evaluateData = expr => {
    if (expr.op === 'literal') return expr.value;
    if (expr.op === 'array') return expr.elements.map(evaluateData);
    assert.equal(expr.op, 'object');
    return Object.fromEntries(Object.entries(expr.fields).map(([k, v]) => [k, evaluateData(v)]));
  };
  assert.deepEqual(evaluateData(inputs.data.expr), data);
  for (const [key, binding] of Object.entries(plan.subgraphs.root.output)) {
    assert.deepEqual(evaluateData(binding.expr), data[key]);
  }
  assert.equal(inputs.condition.expr.op, 'eq');
  assert.equal(inputs.condition.expr.left.op, 'field');
  assert.equal(inputs.condition.expr.right.op, 'literal');
  assert.equal(inputs.numericKey.expr.op, 'index');
  assert.equal(inputs.numericKey.expr.index, 0);
  assert.equal(inputs.helperField.expr.op, 'field');
  assert.deepEqual(inputs.explicitLiteral.expr.value, { op: 'input' });
  assert.equal(inputs.explicitExpression.expr.op, 'input');
  assert.equal(inputs.explicitSymbolic.expr.op, 'field');
  assert.equal(inputs.explicitSymbolic.expr.name, 'enabled');
  assert.doesNotMatch(JSON.stringify(plan), /muxlio.authored/);

  // Builder expression helpers use the same marker as standalone helpers.
  defineWorkflow({ name: 'builder-helpers', build: g => {
    const { plan: nested } = workflow('nested-helper', { build: ({step}) => {
      step('read', task({executor:'command'}), { value: g.add(g.literal(1), g.literal(2)) });
    }});
    assert.equal(nested.subgraphs.root.nodes[0].inputs.value.expr.op, 'add');
  }});
});

test('command tasks infer process outputs without declarations', () => {
  const { plan } = workflow('inferred-command', {
    build: ({ step }) => {
      const result = step('run', task({ executor: 'command' }), {});
      return {
        passed: result.passed, exitCode: result.exitCode, signal: result.signal,
        stdout: result.stdout, stderr: result.stderr, durationMs: result.durationMs,
      };
    },
  });
  const root = plan.subgraphs.root;
  for (const port of ['passed', 'exitCode', 'signal', 'stdout', 'stderr', 'durationMs']) {
    assert.ok(root.nodes[0].outputs[port].schema, `${port} has runtime validation`);
    assert.deepEqual(root.output[port], { ref: { node: 'run', port } });
  }
  assert.equal(root.nodes[0].outputs._result, undefined);
});

test('command tasks merge explicit outputs without mutating the definition', () => {
  const outputs = { notes: artifact.markdown('notes.md'), stdout: z.string().min(1) };
  const command = task({ executor: 'command', outputs });
  assert.deepEqual(Object.keys(outputs), ['notes', 'stdout']);
  const { plan } = workflow('custom-command', {
    build: ({ step }) => {
      const result = step('run', command, {});
      return { passed: result.passed, notes: result.notes, stdout: result.stdout };
    },
  });
  const node = plan.subgraphs.root.nodes[0];
  assert.equal(node.outputs.notes.path, 'notes.md');
  assert.deepEqual(node.outputs.stdout.schema, { type: 'string', minLength: 1 });
  assert.deepEqual(node.outputs.passed.schema, { type: 'boolean' });
});

test('step after adds control dependency binding', () => {
  const review = task({
    executor: 'agent/codex',
    outputs: { report: artifact.markdown('review.md') },
  });
  const verify = task({
    executor: 'agent/codex',
    outputs: { passed: z.boolean() },
  });
  const { plan } = workflow('after-order', {
    build: ({ step }) => {
      const reviewed = step('review', review, {});
      step('verify', verify, { workspace: 'unused' }, { after: reviewed });
    },
  });
  const verifyNode = plan.subgraphs.root.nodes.find((n) => n.id === 'verify');
  const afterKey = Object.keys(verifyNode.inputs).find((k) => k.startsWith('__after_'));
  assert.ok(afterKey, 'expected __after_* input');
  assert.deepEqual(verifyNode.inputs[afterKey].ref, { node: 'review', port: 'report' });
});

test('nested symbolic inputs compile to object expressions', () => {
  const echo = task({
    executor: 'fake/echo',
    outputs: { value: z.string() },
  });
  const { plan } = workflow('nested-input', {
    input: z.object({
      features: z.array(z.object({ id: z.string(), feature: z.string() })),
    }),
    build: ({ input, each, step }) => {
      each(input.features, { key: (f) => f.id }, (feature) => {
        step('run', echo, { feature: { id: feature.id, feature: feature.feature } });
      });
    },
  });
  const mapNode = plan.subgraphs.root.nodes.find((n) => n.kind === 'map');
  const body = plan.subgraphs[mapNode.bodyRef];
  const run = body.nodes.find((n) => n.id === 'run');
  assert.equal(run.inputs.feature.expr.op, 'object');
  assert.equal(run.inputs.feature.expr.fields.id.op, 'field');
  assert.equal(run.inputs.feature.expr.fields.feature.op, 'field');
});

test('repeatUntil lifts an outer after dependency onto the loop node', () => {
  const review = task({
    executor: 'agent/codex',
    outputs: { report: artifact.markdown('review.md') },
  });
  const verify = task({
    executor: 'agent/codex',
    outputs: { passed: z.boolean(), output: artifact.markdown('verification.md') },
  });
  const fix = task({
    executor: 'agent/cursor',
    outputs: { notes: artifact.markdown('fix.md') },
  });
  const { plan } = workflow('loop-after', {
    build: ({ step, repeatUntil }) => {
      const reviewed = step('review', review, {});
      repeatUntil('verification', {
        attempt: () => step('verify', verify, {}, { after: reviewed }),
        until: (r) => r.passed,
        otherwise: () => step('fix', fix, {}),
        maxAttempts: 2,
      });
    },
  });
  const loop = plan.subgraphs.root.nodes.find((n) => n.id === 'verification');
  const afterKey = Object.keys(loop.inputs).find((k) => k.startsWith('__after_'));
  assert.ok(afterKey, 'expected loop __after_* input');
  assert.deepEqual(loop.inputs[afterKey].ref, { node: 'review', port: 'report' });
});

test('workflow compiles repeatUntil with valid branch condition expr', () => {
  const verify = task({
    executor: 'agent/codex',
    outputs: { passed: z.boolean(), output: artifact.markdown('verification.md') },
  });
  const fix = task({
    executor: 'agent/cursor',
    outputs: { notes: artifact.markdown('fix.md') },
  });

  const { plan } = workflow('loop-shape', {
    input: z.object({ ok: z.boolean() }),
    build: ({ repeatUntil, step }) => {
      repeatUntil('v', {
        attempt: () => step('verify', verify, {}),
        until: r => r.passed,
        otherwise: r => step('fix', fix, { failures: r.output }),
        maxAttempts: 2,
        onExhausted: 'pause',
      });
    },
  });

  const loop = plan.subgraphs.root.nodes.find((n) => n.kind === 'loop');
  assert.ok(loop);
  assert.equal(loop.onExhausted, 'pause');
  assert.equal(loop.stateRef, undefined);

  const body = plan.subgraphs[loop.bodyRef];
  const branch = body.nodes.find((n) => n.kind === 'branch');
  assert.equal(branch.condition.op, 'and');

  const fixSG = plan.subgraphs[branch.thenRef];
  const fixNode = fixSG.nodes.find((n) => n.id === 'fix');
  assert.equal(fixNode.inputs.failures.ref.node, 'v__cap');
  assert.equal(fixNode.inputs.failures.ref.port, 'value_output');
});

test('identical workflow source yields identical digests', () => {
  const def = {
    name: 'digest-stable',
    input: z.object({ id: z.string() }),
    build: ({ input, step }) => {
      const echo = task({
        executor: 'fake/echo',
        outputs: { value: z.string() },
      });
      step('run', echo, { id: input.id });
    },
  };
  const a = workflow(def.name, def).plan.digest;
  const b = workflow(def.name, def).plan.digest;
  assert.equal(a, b);
});

test('requiresPassed handles keep ordering edges and loop values', () => {
  const check = task({ executor: 'command', outputs: { passed: z.boolean() } });
  const stage = task({ executor: 'command' });
  const save = task({ executor: 'command' });
  const { plan } = workflow('ordered-guards', {
    build: ({ step, repeatUntil }) => {
      const verification = repeatUntil('verification', {
        attempt: () => step('verify', check, {}),
        until: (result) => result.passed,
        otherwise: () => {},
      });
      const staged = step('stage', stage, { report: verification.value }, { requiresPassed: verification });
      step('save', save, {}, { after: staged, requiresPassed: verification });
    },
  });
  const branches = plan.subgraphs.root.nodes.filter((node) => node.kind === 'branch');
  const saveBranch = branches.find((node) => node.thenRef.includes('save'));
  assert.ok(saveBranch.inputs, 'commit branch is missing its ordering input');
  const edge = Object.values(saveBranch.inputs)[0];
  assert.equal(edge.ref.port, 'result');
  assert.match(edge.ref.node, /stage/);
  const stageGraph = plan.subgraphs[branches.find((node) => node.thenRef.includes('stage')).thenRef];
  const stageNode = stageGraph.nodes.find((node) => node.id === 'stage');
  assert.equal(stageNode.inputs.report.expr.op, 'object');
  assert.equal(stageNode.inputs.report.expr.fields.passed.expr.node, 'verification');
});

test('unknown step output port fails at compile time', () => {
  const echo = task({ executor: 'fake/echo', outputs: { value: z.string() } });
  assert.throws(() => {
    workflow('bad-port', {
      build: ({ step }) => {
        const s = step('run', echo, {});
        void s.notARealPort;
      },
    }).plan;
  }, /not declared on step/);
});

test('sessionAffinity and sessionPolicy compile to IR 1.0 and reject conflicts or ambiguous order', () => {
  const implement = task({
    executor: 'agent/any',
    sessionAffinity: 'implementer',
    outputs: { notes: z.string() },
  });
  const fix = task({
    executor: 'agent/any',
    sessionAffinity: 'implementer',
    sessionPolicy: 'required',
    outputs: { notes: z.string() },
  });
  const review = task({
    executor: 'agent/any',
    sessionPolicy: 'fresh',
    outputs: { ok: z.boolean() },
  });

  const { plan } = workflow('session-affinity-ordered', {
    build: ({ step }) => {
      const impl = step('implement', implement, {});
      const rev = step('review', review, { notes: impl.notes });
      step('fix', fix, { notes: impl.notes }, { after: rev });
    },
  });
  assert.equal(plan.irVersion, '1.0');
  const nodes = plan.subgraphs.root.nodes;
  assert.equal(nodes[0].sessionAffinity, 'implementer');
  assert.equal(nodes[1].sessionPolicy, 'fresh');
  assert.equal(nodes[2].sessionAffinity, 'implementer');
  assert.equal(nodes[2].sessionPolicy, 'required');

  // Ambiguous unordered sibling steps sharing sessionAffinity must be rejected.
  assert.throws(() => {
    workflow('unordered-affinity', {
      build: ({ step }) => {
        step('first', implement, {});
        step('second', fix, {});
      },
    }).plan;
  }, /ambiguous execution order/);

  // Explicit session and automatic sessionAffinity cannot be combined.
  assert.throws(() => {
    task({
      executor: 'agent/codex',
      sessionAffinity: 'implementer',
      session: { mode: 'create' },
    });
  }, /cannot be combined/);

  for (const options of [{ sessionId: 'bare-id' }, { params: { sessionId: 'bare-id' } }]) {
    assert.throws(() => task({ executor: 'agent/example', ...options }), /sessionId is unsupported/);
  }

  // sessionAffinity + fresh is contradictory.
  assert.throws(() => {
    task({
      executor: 'agent/codex',
      sessionAffinity: 'implementer',
      sessionPolicy: 'fresh',
    });
  }, /cannot be combined with sessionPolicy "fresh"/);
});

