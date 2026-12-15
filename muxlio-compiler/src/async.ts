// Frontend A: restricted async TypeScript compiler using compile-time recording.
//
// The `run(ctx, input)` function is called once at compile time with a
// recording context. The context's methods (execute, map, branch, loop)
// return traced values. Since these are NOT thenable, `await` is a no-op
// — it returns the traced value immediately. This lets the user write
// natural `async/await` syntax while the recording happens synchronously.
// The trace of calls builds the Plan IR.
//
// The compiler validates and records the supported operations as the workflow
// function runs with a recording context.

import {
  computeDigest,
  assertNoLiteralCredentials,
  externalDependencies,
  assertValidSessionRequirements,
  assertValidPlanSessionAffinity,
} from '@muxlio/sdk';
import type {
  Binding,
  ExecutorRequirements,
  Expr,
  JSONSchema,
  Node,
  OutputDecl,
  Plan,
  PlacementPolicy,
  RetryPolicy,
  Subgraph,
} from '@muxlio/sdk';

// --- Traced values ---
//
// A Traced value wraps a Binding and supports property access that creates
// field expressions. It is deliberately NOT thenable: `await tracedValue`
// resolves to the traced value itself without any async work.

const traces = new WeakMap<object, { binding: Binding; expr: Expr }>();

function createTraced(binding: Binding): any {
  const expr = bindingToExpr(binding);
  const proxy = new Proxy({}, {
    get(_t, prop) {
      if (typeof prop === 'symbol') return undefined;
      return createTraced({ expr: accessExpr(expr, String(prop)) });
    },
  });
  traces.set(proxy, { binding, expr });
  return proxy;
}

/** Canonical non-negative integer keys index arrays; other keys read fields. */
function accessExpr(expr: Expr, name: string): Expr {
  if (/^(0|[1-9]\d*)$/.test(name) && Number.isSafeInteger(Number(name))) {
    return { op: 'index', expr, index: Number(name) };
  }
  return { op: 'field', expr, name };
}

function getTrace(value: unknown) {
  return value !== null && typeof value === 'object' ? traces.get(value) : undefined;
}

function assertLiteralParams(params: unknown): void {
  const visit = (value: unknown): void => {
    if (getTrace(value)) {
      throw new Error('muxlio: traced values belong in inputs, not params');
    }
    if (Array.isArray(value)) {
      for (const item of value) visit(item);
      return;
    }
    if (value !== null && typeof value === 'object') {
      for (const item of Object.values(value as Record<string, unknown>)) visit(item);
    }
  };
  if (params !== undefined) visit(params);
}

function bindingToExpr(b: Binding): Expr {
  if (b.expr) return b.expr;
  if (b.ref) return { op: 'ref', node: b.ref.node, port: b.ref.port } as Expr;
  throw new Error('muxlio: empty binding has no expression');
}

function isExecuteResult(value: unknown): value is { outputs: Record<string, unknown> } {
  return value !== null && typeof value === 'object' && executeResults.has(value);
}

function containsTraced(value: unknown): boolean {
  if (getTrace(value) || isExecuteResult(value)) return true;
  if (Array.isArray(value)) return value.some(containsTraced);
  if (value !== null && typeof value === 'object') return Object.values(value).some(containsTraced);
  return false;
}

function toBinding(value: unknown): Binding {
  const trace = getTrace(value);
  if (trace) return trace.binding;
  return { expr: toExpr(value) };
}

/** Output bindings for a body or run result; `undefined` values produce no port. */
function toBindings(value: unknown): Record<string, Binding> {
  if (value === undefined) return {};
  const trace = getTrace(value);
  if (trace) {
    return { result: trace.binding };
  }
  if (isExecuteResult(value)) return toBindings(value.outputs);
  if (value !== null && typeof value === 'object' && !Array.isArray(value)) {
    const result: Record<string, Binding> = {};
    for (const [key, val] of Object.entries(value as Record<string, unknown>)) {
      if (val !== undefined) result[key] = toBinding(val);
    }
    return result;
  }
  return { result: toBinding(value) };
}

function toExpr(value: unknown): Expr {
  const trace = getTrace(value);
  if (trace) return trace.expr;
  if (isExecuteResult(value)) return toExpr(value.outputs);
  if (value === undefined) {
    throw new Error('muxlio: undefined is not a JSON value; omit the property or use null');
  }
  if (containsTraced(value)) {
    if (Array.isArray(value)) {
      const elements: Expr[] = [];
      const length = value.length;
      for (let index = 0; index < length; index++) {
        const element = value[index];
        elements.push(toExpr(element === undefined ? null : element));
      }
      return { op: 'array', elements };
    }
    const fields: Record<string, Expr> = {};
    for (const [key, val] of Object.entries(value as Record<string, unknown>)) {
      if (val !== undefined) fields[key] = toExpr(val);
    }
    return { op: 'object', fields };
  }
  return { op: 'literal', value };
}

// --- Execute result ---
//
// A plain object (not thenable, not a proxy). `await` returns it directly.
// `result.outputs.portName` returns a Traced value for that port.

const executeResults = new WeakSet<object>();

function createExecuteResult(nodeId: string, ports: string[]): any {
  const outputs: Record<string, any> = {};
  for (const port of ports) {
    outputs[port] = createTraced({ ref: { node: nodeId, port } });
  }
  const result = { outputs };
  executeResults.add(result);
  return result;
}

// --- Recording context ---

interface MapOpts {
  key?: (item: any) => unknown;
  concurrency?: number;
  maxItems?: number;
}

interface LoopOpts {
  initState?: unknown;
  maxIterations: number;
  stateRef?: string;
  onExhausted?: 'pause' | 'fail';
}

type ExecuteOpts = ExecutorRequirements & {
  executor: string;
  fallbackExecutors?: string[];
  workspaceMode?: 'snapshot' | 'empty' | 'read-only' | 'shared-write';
  concurrencyKeys?: string[];
  task?: string;
  params?: unknown;
  inputs?: Record<string, unknown>;
  outputs?: Record<string, OutputDecl>;
  timeoutSeconds?: number;
  queueTimeoutSeconds?: number;
  retry?: RetryPolicy;
};

class RecordingContext {
  private nodes: Node[] = [];
  private subgraphs: Record<string, Subgraph> = {};
  private requiredExecutors = new Set<string>();
  private counter: { value: number };

  constructor(counter: { value: number }) {
    this.counter = counter;
  }

  private uniqueName(base: string): string {
    return `${base}__${this.counter.value++}`;
  }

  execute(id: string, opts: ExecuteOpts): any {
    assertValidSessionRequirements(opts);
    this.requiredExecutors.add(opts.executor);
    for (const fallback of opts.fallbackExecutors ?? []) {
      this.requiredExecutors.add(fallback);
    }
    assertLiteralParams(opts.params);
    const outputDecls = { ...(opts.outputs || {}) };
    if (opts.executor === 'command') {
      for (const port of ['passed', 'exitCode', 'signal', 'stdout', 'stderr', 'durationMs']) {
        outputDecls[port] ??= { mime: 'application/json' };
      }
    }
    const inputs: Record<string, Binding> = {};
    if (opts.inputs) {
      for (const [name, val] of Object.entries(opts.inputs)) {
        if (val !== undefined) inputs[name] = toBinding(val);
      }
    }
    const node: Node = {
      id,
      kind: 'execute',
      executor: opts.executor,
      environment: opts.environment,
      executorVersion: opts.executorVersion,
      contractVersion: opts.contractVersion,
      requiredCapabilities: opts.requiredCapabilities,
      session: opts.session,
      sessionAffinity: opts.sessionAffinity,
      sessionPolicy: opts.sessionPolicy,
      remoteTask: opts.remoteTask,
      workspaceMode: opts.workspaceMode,
      concurrencyKeys: opts.concurrencyKeys,
      task: opts.task,
      params: opts.params,
      timeoutSeconds: opts.timeoutSeconds,
      queueTimeoutSeconds: opts.queueTimeoutSeconds,
      retry: opts.retry,
    };
    if (Object.keys(inputs).length > 0) node.inputs = inputs;
    if (Object.keys(outputDecls).length > 0) node.outputs = outputDecls;
    if (opts.fallbackExecutors?.length) {
      node.fallbackExecutors = opts.fallbackExecutors;
    }
    if (opts.excludedExecutors?.length) {
      node.excludedExecutors = opts.excludedExecutors;
    }
    this.nodes.push(node);
    return createExecuteResult(id, Object.keys(outputDecls));
  }

  async map(
    id: string,
    items: unknown,
    body: (item: any, ctx: RecordingContext) => unknown | Promise<unknown>,
    opts?: MapOpts,
  ): Promise<any> {
    const itemsExpr = toExpr(items);

    let keyExpr: Expr | undefined;
    if (opts?.key) {
      const itemProxy = createTraced({ expr: { op: 'item' } });
      const keyResult = opts.key(itemProxy);
      keyExpr = toExpr(keyResult);
    }

    const bodyName = this.uniqueName(`${id}_body`);
    const bodyCtx = new RecordingContext(this.counter);
    const itemProxy = createTraced({ expr: { op: 'item' } });
    const bodyResult = await body(itemProxy, bodyCtx);
    const bodyOutput = toBindings(bodyResult);
    const collected = bodyCtx.collect();
    this.subgraphs[bodyName] = { nodes: collected.nodes, output: bodyOutput };
    this.mergeSubgraphs(collected);
    this.mergeExecutors(collected);

    this.nodes.push({
      id,
      kind: 'map',
      items: itemsExpr,
      key: keyExpr,
      concurrency: opts?.concurrency,
      maxItems: opts?.maxItems,
      bodyRef: bodyName,
      ...this.liftedInputs(id, [bodyName]),
    });

    return createTraced({ ref: { node: id, port: 'items' } });
  }

  async branch(
    id: string,
    condition: unknown,
    thenFn: (ctx: RecordingContext) => unknown | Promise<unknown>,
    elseFn?: (ctx: RecordingContext) => unknown | Promise<unknown>,
  ): Promise<any> {
    const condExpr = toExpr(condition);

    const thenName = this.uniqueName(`${id}_then`);
    const thenCtx = new RecordingContext(this.counter);
    const thenResult = await thenFn(thenCtx);
    const thenOutput = toBindings(thenResult);
    const thenCollected = thenCtx.collect();
    this.subgraphs[thenName] = { nodes: thenCollected.nodes, output: thenOutput };
    this.mergeSubgraphs(thenCollected);
    this.mergeExecutors(thenCollected);

    // An omitted else still needs a subgraph so the branch emits `result`.
    const elseName = this.uniqueName(`${id}_else`);
    const elseCtx = new RecordingContext(this.counter);
    const elseOutput = elseFn ? toBindings(await elseFn(elseCtx)) : {};
    const elseCollected = elseCtx.collect();
    this.subgraphs[elseName] = { nodes: elseCollected.nodes, output: elseOutput };
    this.mergeSubgraphs(elseCollected);
    this.mergeExecutors(elseCollected);

    this.nodes.push({
      id,
      kind: 'branch',
      condition: condExpr,
      thenRef: thenName,
      elseRef: elseName,
      ...this.liftedInputs(id, [thenName, elseName]),
    });

    return createTraced({ ref: { node: id, port: 'result' } });
  }

  async loop(
    id: string,
    whileCond: unknown,
    body: (state: any, ctx: RecordingContext) => unknown | Promise<unknown>,
    opts: LoopOpts,
  ): Promise<any> {
    const whileExpr = toExpr(whileCond);
    const initStateExpr = opts.initState !== undefined ? toExpr(opts.initState) : undefined;

    const bodyName = this.uniqueName(`${id}_body`);
    const bodyCtx = new RecordingContext(this.counter);
    const stateProxy = createTraced({ expr: { op: 'state' } });
    const bodyResult = await body(stateProxy, bodyCtx);
    const bodyOutput = toBindings(bodyResult);
    const collected = bodyCtx.collect();
    this.subgraphs[bodyName] = { nodes: collected.nodes, output: bodyOutput };
    this.mergeSubgraphs(collected);
    this.mergeExecutors(collected);

    this.nodes.push({
      id,
      kind: 'loop',
      while: whileExpr,
      initState: initStateExpr,
      maxIterations: opts.maxIterations,
      stateRef: opts.stateRef,
      onExhausted: opts.onExhausted,
      bodyRef: bodyName,
      ...this.liftedInputs(id, [bodyName]),
    });

    return createTraced({ ref: { node: id, port: 'result' } });
  }

  project(id: string, inputs: Record<string, unknown>): any {
    const bindings: Record<string, Binding> = {};
    for (const [name, val] of Object.entries(inputs)) {
      if (val !== undefined) bindings[name] = toBinding(val);
    }
    this.nodes.push({ id, kind: 'project', inputs: bindings });
    return createExecuteResult(id, Object.keys(bindings));
  }

  collect(): {
    nodes: Node[];
    subgraphs: Record<string, Subgraph>;
    requiredExecutors: Set<string>;
  } {
    return {
      nodes: this.nodes,
      subgraphs: this.subgraphs,
      requiredExecutors: this.requiredExecutors,
    };
  }

  private liftedInputs(id: string, bodyNames: string[]): { inputs?: Record<string, Binding> } {
    const inputs = externalDependencies(id, bodyNames, this.subgraphs);
    return Object.keys(inputs).length > 0 ? { inputs } : {};
  }

  private mergeSubgraphs(collected: { subgraphs: Record<string, Subgraph> }) {
    for (const name in collected.subgraphs) {
      this.subgraphs[name] = collected.subgraphs[name];
    }
  }

  private mergeExecutors(collected: { requiredExecutors: Set<string> }) {
    for (const exec of collected.requiredExecutors) {
      this.requiredExecutors.add(exec);
    }
  }
}

// --- defineAsyncWorkflow ---

export interface AsyncWorkflowDefinition {
  name: string;
  workspaceId?: string;
  workspaceDigest?: string;
  input?: JSONSchema;
  output?: JSONSchema;
  /** Opt-in, versioned placement policy; see PlacementPolicy. */
  placement?: PlacementPolicy;
  run: (ctx: RecordingContext, input: any) => unknown | Promise<unknown>;
}

export interface CompiledWorkflow {
  plan: Plan;
}

/**
 * Define a workflow using the restricted async TypeScript frontend.
 * The `run` function is called once at compile time with a recording
 * context; calls to `ctx.execute`, `ctx.map`, etc. are traced to build
 * the Plan IR. Since traced values are not thenable, `await` is a no-op
 * and the recording happens synchronously.
 */
export async function defineAsyncWorkflow(
  def: AsyncWorkflowDefinition,
): Promise<CompiledWorkflow> {
  const counter = { value: 0 };
  const ctx = new RecordingContext(counter);
  const inputProxy = createTraced({ expr: { op: 'input' } });

  const result = await def.run(ctx, inputProxy);
  const output = toBindings(result);
  const collected = ctx.collect();

  const plan: Plan = {
    irVersion: '1.0',
    name: def.name,
    workspaceId: def.workspaceId,
    workspaceDigest: def.workspaceDigest,
    placement: def.placement,
    root: 'root',
    inputSchema: def.input,
    outputSchema: def.output,
    subgraphs: {
      root: { nodes: collected.nodes, output },
      ...collected.subgraphs,
    },
    requiredExecutors: [...collected.requiredExecutors].sort(),
  };

  assertNoLiteralCredentials(plan);
  assertValidPlanSessionAffinity(plan);
  assertValidPlacementPolicy(plan);
  plan.digest = computeDigest(plan);
  return { plan };
}

function assertValidPlacementPolicy(plan: Plan): void {
  const p = plan.placement;
  if (!p) return;
  if (p.version !== '1' && p.version !== '1.0') {
    throw new Error(`unsupported placement policy version ${p.version}`);
  }
  if (p.mode !== undefined && p.mode !== '' && p.mode !== 'wait') {
    throw new Error(`unsupported placement policy mode ${p.mode}`);
  }
  if (p.pollSeconds !== undefined && (!Number.isFinite(p.pollSeconds) || p.pollSeconds <= 0)) {
    throw new Error('placement pollSeconds must be a positive finite number');
  }
}
