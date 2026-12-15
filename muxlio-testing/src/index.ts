// @muxlio/testing — fake workers, fixtures, and a test harness for validating
// workflows without real model calls.
//
// `testWorkflow` runs a compiled Plan against the Go interpreter (via the
// `muxlio` CLI) with a fake executor. The fake executor returns canned
// outputs keyed by node ID or executor name, so tests run without tokens,
// network access, or side effects.

import { writeFileSync, mkdtempSync, rmSync } from 'node:fs';
import { join } from 'node:path';
import { tmpdir } from 'node:os';
import { execFile } from 'node:child_process';
import { promisify } from 'node:util';

const execFileAsync = promisify(execFile);

export * from './evaluation.js';
import {
  assertNoLiteralCredentials,
  assertValidPlanSessionAffinity,
  computeDigest,
  type CompiledWorkflow,
  type Plan,
  type AccountingSummary,
} from '@muxlio/sdk';

// --- Offline plan validation ---
//
// Local structural checks (no CLI, no interpreter):
//   - non-empty name and dotted IR version
//   - subgraphs object, each subgraph's node array, node kind, and
//     nonempty node ids unique within that subgraph
//   - omitted or empty root resolves to "root"
//   - root, map/loop bodyRef, branch thenRef, optional branch elseRef,
//     and child childRef are own keys of subgraphs
// Reused from the SDK, still on the serialized copy: literal-credential and
// session-affinity checks. A supplied digest is compared with computeDigest.
// Bindings, executors, loop bounds, and other interpreter rules are not local.

/** Node kinds accepted by the local structural checks. */
const LOCAL_NODE_KINDS = new Set([
  'execute',
  'map',
  'branch',
  'loop',
  'join',
  'wait',
  'child',
  'project',
]);

const IR_VERSION_RE = /^[0-9]+(?:\.[0-9]+)+$/;

/** Detach a plan from the object a caller may still hold and mutate. */
function serializePlan(plan: Plan): Plan {
  return structuredClone(plan);
}

function invalidPlan(errors: string[]): Error {
  return new Error(`muxlio-testing: invalid plan:\n - ${errors.join('\n - ')}`);
}

/**
 * Validate a plan offline, before a dry run returns it.
 *
 * Checks run on a serialized copy. Throws with a `muxlio-testing:` prefixed
 * error listing every local structural failure. SDK credential and session
 * checks throw their own errors when the structure is otherwise acceptable.
 */
export function validateOfflinePlan(source: Plan): void {
  const plan = serializePlan(source);
  const errors: string[] = [];
  const report = (code: string, message: string): void => {
    errors.push(`${code}: ${message}`);
  };

  if (typeof plan?.name !== 'string' || plan.name.length === 0) {
    report('MUXLIO_INVALID_NAME', 'plan name must be a non-empty string');
  }
  if (typeof plan?.irVersion !== 'string' || !IR_VERSION_RE.test(plan.irVersion)) {
    report(
      'MUXLIO_INVALID_IR_VERSION',
      `plan IR version must be a dotted numeric version, got ${JSON.stringify(plan?.irVersion)}`,
    );
  }

  const subgraphs = plan?.subgraphs as unknown;
  if (!subgraphs || typeof subgraphs !== 'object' || Array.isArray(subgraphs)) {
    report('MUXLIO_NO_SUBGRAPHS', 'plan must contain a subgraphs object');
    throw invalidPlan(errors);
  }
  const graphs = subgraphs as Record<string, unknown>;

  const root = typeof plan.root === 'string' && plan.root.length > 0 ? plan.root : 'root';
  if (!Object.hasOwn(graphs, root)) {
    report('MUXLIO_MISSING_ROOT_SUBGRAPH', `root subgraph '${root}' not found in subgraphs`);
  }

  const requireOwnRef = (
    sgName: string,
    id: string,
    kind: string,
    field: string,
    value: unknown,
  ): void => {
    if (typeof value !== 'string' || value.length === 0 || !Object.hasOwn(graphs, value)) {
      report(
        'MUXLIO_BAD_SUBGRAPH_REF',
        `subgraph '${sgName}' ${kind} node '${id}' ${field} ${JSON.stringify(value)} is not an own subgraph key`,
      );
    }
  };

  for (const sgName of Object.keys(graphs)) {
    const sg = graphs[sgName];
    if (!sg || typeof sg !== 'object' || Array.isArray(sg)) {
      report('MUXLIO_BAD_SUBGRAPH', `subgraph '${sgName}' is not an object`);
      continue;
    }
    const nodes = (sg as { nodes?: unknown }).nodes;
    if (!Array.isArray(nodes)) {
      report('MUXLIO_NO_NODES', `subgraph '${sgName}' must contain a nodes array`);
      continue;
    }
    const seenIds = new Set<string>();
    for (const raw of nodes) {
      if (!raw || typeof raw !== 'object' || Array.isArray(raw)) {
        report('MUXLIO_BAD_NODE', `subgraph '${sgName}' has a non-object node`);
        continue;
      }
      const node = raw as Record<string, unknown>;
      const kind = node.kind;
      if (typeof kind !== 'string' || !LOCAL_NODE_KINDS.has(kind)) {
        report('MUXLIO_BAD_NODE_KIND', `subgraph '${sgName}' node has invalid kind ${JSON.stringify(kind)}`);
      }
      const id = node.id;
      if (typeof id !== 'string' || id.length === 0) {
        report('MUXLIO_EMPTY_NODE_ID', `subgraph '${sgName}' node has an empty or missing id`);
        continue;
      }
      if (seenIds.has(id)) {
        report('MUXLIO_DUPLICATE_NODE_ID', `subgraph '${sgName}' has duplicate node id '${id}'`);
      }
      seenIds.add(id);
      if (typeof kind !== 'string' || !LOCAL_NODE_KINDS.has(kind)) continue;

      if (kind === 'map' || kind === 'loop') requireOwnRef(sgName, id, kind, 'bodyRef', node.bodyRef);
      if (kind === 'branch') {
        requireOwnRef(sgName, id, kind, 'thenRef', node.thenRef);
        if (node.elseRef !== undefined && node.elseRef !== '') {
          requireOwnRef(sgName, id, kind, 'elseRef', node.elseRef);
        }
      }
      if (kind === 'child') requireOwnRef(sgName, id, kind, 'childRef', node.childRef);
    }
  }

  if (errors.length > 0) throw invalidPlan(errors);

  assertNoLiteralCredentials(plan);
  assertValidPlanSessionAffinity(plan);

  const digest = plan.digest as unknown;
  if (digest !== undefined && digest !== '') {
    const expected = computeDigest(plan);
    if (typeof digest !== 'string' || digest !== expected) {
      report(
        'MUXLIO_DIGEST_MISMATCH',
        `plan digest ${JSON.stringify(digest)} does not match computed '${expected}'`,
      );
      throw invalidPlan(errors);
    }
  }
}

// --- Fake executor configuration ---

export interface FakeExecutorResult {
  outputs: Record<string, unknown>;
  error?: string;
}

export interface FakeExecutorConfig {
  byNode?: Record<string, FakeExecutorResult>;
  byExecutor?: Record<string, FakeExecutorResult>;
}

export const fakeExecutor = {
  /** Create a fake executor config keyed by node ID. */
  byNode(config: Record<string, FakeExecutorResult>): FakeExecutorConfig {
    return { byNode: config };
  },
  /** Create a fake executor config keyed by executor capability. */
  byExecutor(config: Record<string, FakeExecutorResult>): FakeExecutorConfig {
    return { byExecutor: config };
  },
};

// --- Test harness ---

export interface TestWorkflowOptions {
  input: unknown;
  executors?: FakeExecutorConfig;
  /** Path to the muxlio CLI binary. Defaults to looking in PATH. */
  cliPath?: string;
  /** Skip running against the Go CLI; just validate and return the plan. */
  dryRun?: boolean;
}

export interface TestResult {
  runId: string;
  state: string;
  output: unknown;
  events: unknown[];
  plan: Plan;
  durationMs: number;
  /** True when a dry run validated the plan; false when validation failed. */
  validated?: boolean;
  error?: string;
  /** Canonical executor accounting; absent means unavailable. */
  accounting?: AccountingSummary;
}

export type { AccountingSummary } from '@muxlio/sdk';

/**
 * Test a compiled workflow against the Go interpreter with fake executors.
 *
 * This writes the plan and input to temporary files, invokes the `muxlio`
 * CLI, and parses the JSON output. The Go binary must be built and available
 * (either in PATH or via `cliPath`).
 *
 * If `dryRun` is true, the plan is validated and returned without running.
 */
export async function testWorkflow(
  workflow: CompiledWorkflow,
  opts: TestWorkflowOptions,
): Promise<TestResult> {
  const plan = workflow.plan;
  const start = Date.now();

  if (opts.dryRun) {
    try {
      validateOfflinePlan(plan);
      return {
        runId: 'dry-run',
        state: 'validated',
        validated: true,
        output: null,
        events: [],
        plan,
        durationMs: Date.now() - start,
      };
    } catch (error) {
      const message = error instanceof Error ? error.message : String(error);
      return {
        runId: 'dry-run',
        state: 'failed',
        validated: false,
        output: null,
        events: [],
        plan,
        durationMs: Date.now() - start,
        error: message,
      };
    }
  }

  const cliPath = opts.cliPath || 'muxlio';
  const dir = mkdtempSync(join(tmpdir(), 'muxlio-test-'));
  try {
    const planPath = join(dir, 'plan.json');
    const inputPath = join(dir, 'input.json');
    writeFileSync(planPath, JSON.stringify(plan, null, 2));
    writeFileSync(inputPath, JSON.stringify(opts.input, null, 2));

    const fakeConfigPath = join(dir, 'fake.json');
    const fakeConfig: Record<string, unknown> = {};
    if (opts.executors?.byNode) fakeConfig.byNode = opts.executors.byNode;
    if (opts.executors?.byExecutor) fakeConfig.byExecutor = opts.executors.byExecutor;
    writeFileSync(fakeConfigPath, JSON.stringify(fakeConfig, null, 2));

    let stdout: string;
    try {
      ({ stdout } = await execFileAsync(cliPath, [
        'run', planPath, inputPath, '--json', '--fake-config', fakeConfigPath,
        '--data-dir', join(dir, 'state'),
      ], { encoding: 'utf-8', maxBuffer: 10 * 1024 * 1024 }));
    } catch (error) {
      // Failed workflows still emit a structured result. Launch failures and
      // malformed output remain harness errors rather than execution states.
      const failed = error as { stdout?: string };
      if (!failed.stdout) throw error;
      let result: unknown;
      try {
        result = JSON.parse(failed.stdout);
      } catch {
        throw error;
      }
      if (!result || typeof result !== 'object') throw error;
      const record = result as Record<string, unknown>;
      if (typeof record.runId !== 'string' || record.state !== 'failed') throw error;
      stdout = failed.stdout;
    }
    const result = JSON.parse(stdout);

    return {
      error: typeof result.error === 'string' ? result.error : undefined,
      accounting: result.accounting,
      runId: result.runId,
      state: result.state,
      output: result.output,
      events: result.events || [],
      plan,
      durationMs: Date.now() - start,
    };
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
}
